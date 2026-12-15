package authkeys

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/enterpilot/gomodel/internal/apiaccess"
)

type mongoAuthKeyDocument struct {
	ID              string   `bson:"_id"`
	Name            string   `bson:"name"`
	Description     string   `bson:"description,omitempty"`
	UserPath        string   `bson:"user_path,omitempty"`
	Labels          []string `bson:"labels,omitempty"`
	AllowedModels   []string `bson:"allowed_models,omitempty"`
	DashboardAccess bool     `bson:"dashboard_access,omitempty"`
	// Not omitempty: a missing field marks a key issued before the flag
	// existed, which NewMongoDBStore backfills to true.
	PassthroughAccess bool `bson:"passthrough_access"`
	// A missing field marks a key stored before the list existed.
	APIAccess     []string   `bson:"api_access,omitempty"`
	RedactedValue string     `bson:"redacted_value"`
	SecretHash       string     `bson:"secret_hash"`
	ImportedFrom     string     `bson:"imported_from,omitempty"`
	OwnerPrincipalID string     `bson:"owner_principal_id,omitempty"`
	Enabled          bool       `bson:"enabled"`
	ExpiresAt     *time.Time `bson:"expires_at,omitempty"`
	DeactivatedAt *time.Time `bson:"deactivated_at,omitempty"`
	CreatedAt     time.Time  `bson:"created_at"`
	UpdatedAt     time.Time  `bson:"updated_at"`
}

type mongoAuthKeyIDFilter struct {
	ID string `bson:"_id"`
}

// MongoDBStore stores auth keys in MongoDB.
type MongoDBStore struct {
	collection *mongo.Collection
	ownerLocks *mongo.Collection
}

const (
	mongoOwnerLeaseTTL   = 15 * time.Second
	mongoOwnerLeaseRetry = 10 * time.Millisecond
)

// NewMongoDBStore creates collection indexes if needed.
func NewMongoDBStore(database *mongo.Database) (*MongoDBStore, error) {
	if database == nil {
		return nil, fmt.Errorf("database is required")
	}
	coll := database.Collection("auth_keys")
	ownerLocks := database.Collection("auth_key_owner_locks")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	indexes := []mongo.IndexModel{
		{Keys: bson.D{{Key: "secret_hash", Value: 1}}, Options: options.Index().SetUnique(true)},
		{Keys: bson.D{{Key: "enabled", Value: 1}}},
		{Keys: bson.D{{Key: "created_at", Value: -1}}},
		{Keys: bson.D{{Key: "owner_principal_id", Value: 1}}},
	}
	if _, err := coll.Indexes().CreateMany(ctx, indexes); err != nil {
		return nil, fmt.Errorf("create auth_keys indexes: %w", err)
	}
	if _, err := ownerLocks.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "expires_at", Value: 1}},
		Options: options.Index().SetExpireAfterSeconds(0),
	}); err != nil {
		return nil, fmt.Errorf("create auth_key_owner_locks indexes: %w", err)
	}
	// Keys issued before passthrough_access existed keep passthrough, as the
	// SQL column default does for SQL stores.
	if _, err := coll.UpdateMany(ctx,
		bson.D{{Key: "passthrough_access", Value: bson.D{{Key: "$exists", Value: false}}}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "passthrough_access", Value: true}}}},
	); err != nil {
		return nil, fmt.Errorf("backfill auth_keys passthrough_access: %w", err)
	}
	return &MongoDBStore{collection: coll, ownerLocks: ownerLocks}, nil
}

func (s *MongoDBStore) List(ctx context.Context) ([]AuthKey, error) {
	cursor, err := s.collection.Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("list auth keys: %w", err)
	}
	defer cursor.Close(ctx)

	result := make([]AuthKey, 0)
	for cursor.Next(ctx) {
		var doc mongoAuthKeyDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("decode auth key: %w", err)
		}
		result = append(result, authKeyFromMongo(doc))
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("iterate auth keys: %w", err)
	}
	return result, nil
}

func (s *MongoDBStore) Create(ctx context.Context, key AuthKey) error {
	_, err := s.collection.InsertOne(ctx, mongoAuthKeyDocument{
		ID:                key.ID,
		Name:              key.Name,
		Description:       key.Description,
		UserPath:          key.UserPath,
		Labels:            key.Labels,
		AllowedModels:     key.AllowedModels,
		DashboardAccess:   key.DashboardAccess,
		PassthroughAccess: key.PassthroughAccess,
		APIAccess:         key.APIAccess,
		RedactedValue:     key.RedactedValue,
		SecretHash:        key.SecretHash,
		ImportedFrom:      key.ImportedFrom,
		OwnerPrincipalID:  key.OwnerPrincipalID,
		Enabled:           key.Enabled,
		ExpiresAt:         key.ExpiresAt,
		DeactivatedAt:     key.DeactivatedAt,
		CreatedAt:         key.CreatedAt.UTC(),
		UpdatedAt:         key.UpdatedAt.UTC(),
	})
	if mongo.IsDuplicateKeyError(err) {
		return ErrSecretHashExists
	}
	if err != nil {
		return fmt.Errorf("create auth key: %w", err)
	}
	return nil
}

// CreateForOwner evaluates build against the owner's stored keys outside any
// lock, then acquires a short per-owner lease document in auth_key_owner_locks
// to verify the snapshot has not changed before inserting the approved key.
// Using single-document atomic leases enforces active-key caps across gateway
// replicas on standalone MongoDB and replica sets alike.
func (s *MongoDBStore) CreateForOwner(ctx context.Context, ownerPrincipalID string, build func(owned []AuthKey) (AuthKey, error)) (AuthKey, error) {
	if ownerPrincipalID == "" {
		key, err := build(nil)
		if err != nil {
			return AuthKey{}, err
		}
		if err := s.Create(ctx, key); err != nil {
			return AuthKey{}, err
		}
		return key, nil
	}

	for range maxOwnerCreateRetries {
		owned, err := s.listByOwner(ctx, ownerPrincipalID)
		if err != nil {
			return AuthKey{}, err
		}
		key, err := build(owned)
		if err != nil {
			return AuthKey{}, err
		}

		release, err := s.acquireOwnerLease(ctx, ownerPrincipalID)
		if err != nil {
			return AuthKey{}, err
		}
		current, listErr := s.listByOwner(ctx, ownerPrincipalID)
		if listErr != nil {
			release()
			return AuthKey{}, listErr
		}
		if !ownedSnapshotMatches(owned, current) {
			release()
			continue
		}
		createErr := s.Create(ctx, key)
		release()
		if createErr != nil {
			return AuthKey{}, createErr
		}
		return key, nil
	}
	return AuthKey{}, fmt.Errorf("create auth key: concurrent modifications for owner %q exceeded retry budget", ownerPrincipalID)
}

func (s *MongoDBStore) listByOwner(ctx context.Context, ownerPrincipalID string) ([]AuthKey, error) {
	cursor, err := s.collection.Find(ctx,
		bson.D{{Key: "owner_principal_id", Value: ownerPrincipalID}},
		options.Find().SetSort(bson.D{{Key: "created_at", Value: -1}, {Key: "_id", Value: 1}}),
	)
	if err != nil {
		return nil, fmt.Errorf("list owned auth keys: %w", err)
	}
	defer cursor.Close(ctx)

	result := make([]AuthKey, 0)
	for cursor.Next(ctx) {
		var doc mongoAuthKeyDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("decode auth key: %w", err)
		}
		result = append(result, authKeyFromMongo(doc))
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("iterate owned auth keys: %w", err)
	}
	return result, nil
}

func (s *MongoDBStore) acquireOwnerLease(ctx context.Context, ownerPrincipalID string) (func(), error) {
	token := uuid.NewString()
	timer := time.NewTimer(mongoOwnerLeaseRetry)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	for {
		now := time.Now().UTC()
		_, err := s.ownerLocks.UpdateOne(ctx,
			bson.D{
				{Key: "_id", Value: ownerPrincipalID},
				{Key: "expires_at", Value: bson.D{{Key: "$lte", Value: now}}},
			},
			bson.D{{Key: "$set", Value: bson.D{
				{Key: "token", Value: token},
				{Key: "expires_at", Value: now.Add(mongoOwnerLeaseTTL)},
			}}},
			options.UpdateOne().SetUpsert(true),
		)
		if err == nil {
			return func() {
				_, _ = s.ownerLocks.DeleteOne(context.WithoutCancel(ctx), bson.D{
					{Key: "_id", Value: ownerPrincipalID},
					{Key: "token", Value: token},
				})
			}, nil
		}
		if !mongo.IsDuplicateKeyError(err) {
			return nil, fmt.Errorf("lock auth key owner: %w", err)
		}
		timer.Reset(mongoOwnerLeaseRetry)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *MongoDBStore) UpdateImported(ctx context.Context, key AuthKey) error {
	set := bson.D{
		{Key: "name", Value: key.Name},
		{Key: "redacted_value", Value: key.RedactedValue},
		{Key: "updated_at", Value: key.UpdatedAt.UTC()},
	}
	var unset bson.D
	optional := func(field string, value any, empty bool) {
		if empty {
			unset = append(unset, bson.E{Key: field, Value: ""})
			return
		}
		set = append(set, bson.E{Key: field, Value: value})
	}
	// Empty values are removed, matching the insert path's omitempty fields.
	optional("description", key.Description, key.Description == "")
	optional("user_path", key.UserPath, key.UserPath == "")
	optional("labels", key.Labels, len(key.Labels) == 0)
	optional("allowed_models", key.AllowedModels, len(key.AllowedModels) == 0)
	optional("expires_at", timePtrUTC(key.ExpiresAt), key.ExpiresAt == nil)
	update := bson.D{{Key: "$set", Value: set}}
	if len(unset) > 0 {
		update = append(update, bson.E{Key: "$unset", Value: unset})
	}
	filter := append(bson.D{{Key: "_id", Value: normalizeID(key.ID)}}, storedAccessFilter(key)...)
	result, err := s.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("update imported auth key: %w", err)
	}
	if result.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *MongoDBStore) UpdateName(ctx context.Context, id, name string, now time.Time) error {
	update := bson.D{{Key: "$set", Value: bson.D{
		{Key: "name", Value: name},
		{Key: "updated_at", Value: now.UTC()},
	}}}
	result, err := s.collection.UpdateOne(ctx, mongoAuthKeyIDFilter{ID: normalizeID(id)}, update)
	if err != nil {
		return fmt.Errorf("update auth key name: %w", err)
	}
	if result.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *MongoDBStore) UpdateLabels(ctx context.Context, id string, labels []string, now time.Time) error {
	if err := s.updateStringList(ctx, id, "labels", labels, now); err != nil {
		return fmt.Errorf("update auth key labels: %w", err)
	}
	return nil
}

func (s *MongoDBStore) UpdateAllowedModels(ctx context.Context, id string, allowedModels []string, now time.Time) error {
	if err := s.updateStringList(ctx, id, "allowed_models", allowedModels, now); err != nil {
		return fmt.Errorf("update auth key allowed models: %w", err)
	}
	return nil
}

// updateStringList replaces one list field. Clearing removes the field
// entirely, matching the insert path's omitempty behavior, instead of storing
// null.
func (s *MongoDBStore) updateStringList(ctx context.Context, id, field string, values []string, now time.Time) error {
	set := bson.D{{Key: "updated_at", Value: now.UTC()}}
	if len(values) > 0 {
		set = append(set, bson.E{Key: field, Value: values})
	}
	update := bson.D{{Key: "$set", Value: set}}
	if len(values) == 0 {
		update = append(update, bson.E{Key: "$unset", Value: bson.D{{Key: field, Value: ""}}})
	}
	result, err := s.collection.UpdateOne(ctx, mongoAuthKeyIDFilter{ID: normalizeID(id)}, update)
	if err != nil {
		return err
	}
	if result.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *MongoDBStore) UpdateAPIAccess(ctx context.Context, seen AuthKey, apiAccess []string, now time.Time) error {
	dashboard, passthrough := apiaccess.Flags(apiAccess)
	update := bson.D{{Key: "$set", Value: bson.D{
		{Key: "api_access", Value: apiAccess},
		{Key: "dashboard_access", Value: dashboard},
		{Key: "passthrough_access", Value: passthrough},
		{Key: "updated_at", Value: now.UTC()},
	}}}
	// A key without a user path stores none, or an empty one.
	var path any = seen.UserPath
	if seen.UserPath == "" {
		path = bson.D{{Key: "$in", Value: bson.A{nil, ""}}}
	}
	filter := append(bson.D{{Key: "_id", Value: normalizeID(seen.ID)}, {Key: "user_path", Value: path}}, storedAccessFilter(seen)...)
	result, err := s.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("update auth key api access: %w", err)
	}
	if result.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

// storedAccessFilter matches a document whose list and flags are still those
// of key.
func storedAccessFilter(key AuthKey) bson.D {
	// A false flag may be stored as false or left out of the document.
	flag := func(value bool) any {
		if value {
			return true
		}
		return bson.D{{Key: "$ne", Value: true}}
	}
	// A key without a list stores none; one with a list stores exactly it.
	var access any = bson.D{{Key: "$in", Value: bson.A{nil, bson.A{}}}}
	if len(key.APIAccess) > 0 {
		access = bson.D{{Key: "$eq", Value: key.APIAccess}}
	}
	return bson.D{
		{Key: "dashboard_access", Value: flag(key.DashboardAccess)},
		{Key: "passthrough_access", Value: flag(key.PassthroughAccess)},
		{Key: "api_access", Value: access},
	}
}

func (s *MongoDBStore) Deactivate(ctx context.Context, id string, now time.Time) error {
	now = now.UTC()
	result, err := s.collection.UpdateOne(ctx, mongoAuthKeyIDFilter{ID: normalizeID(id)}, mongo.Pipeline{
		{{
			Key: "$set",
			Value: bson.D{
				{Key: "enabled", Value: false},
				{Key: "updated_at", Value: now},
				{Key: "deactivated_at", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$deactivated_at", now}}}},
			},
		}},
	})
	if err != nil {
		return fmt.Errorf("deactivate auth key: %w", err)
	}
	if result.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *MongoDBStore) Delete(ctx context.Context, id string) error {
	result, err := s.collection.DeleteOne(ctx, mongoAuthKeyIDFilter{ID: normalizeID(id)})
	if err != nil {
		return fmt.Errorf("delete auth key: %w", err)
	}
	if result.DeletedCount == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *MongoDBStore) Close() error {
	return nil
}

func authKeyFromMongo(doc mongoAuthKeyDocument) AuthKey {
	return AuthKey{
		ID:                doc.ID,
		Name:              doc.Name,
		Description:       doc.Description,
		UserPath:          doc.UserPath,
		Labels:            doc.Labels,
		AllowedModels:     doc.AllowedModels,
		DashboardAccess:   doc.DashboardAccess,
		PassthroughAccess: doc.PassthroughAccess,
		APIAccess:         doc.APIAccess,
		RedactedValue:     doc.RedactedValue,
		SecretHash:        doc.SecretHash,
		ImportedFrom:      doc.ImportedFrom,
		OwnerPrincipalID:  doc.OwnerPrincipalID,
		Enabled:           doc.Enabled,
		ExpiresAt:         timePtrUTC(doc.ExpiresAt),
		DeactivatedAt:     timePtrUTC(doc.DeactivatedAt),
		CreatedAt:         doc.CreatedAt.UTC(),
		UpdatedAt:         doc.UpdatedAt.UTC(),
	}
}

func timePtrUTC(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	t := value.UTC()
	return &t
}
