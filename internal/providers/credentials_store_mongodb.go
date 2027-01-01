package providers

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type mongoCredentialDocument struct {
	ID                       string    `bson:"_id"`
	Type                     string    `bson:"type"`
	APIKeys                  []string  `bson:"api_keys,omitempty"`
	BaseURL                  string    `bson:"base_url,omitempty"`
	APIVersion               string    `bson:"api_version,omitempty"`
	Backend                  string    `bson:"backend,omitempty"`
	AuthType                 string    `bson:"auth_type,omitempty"`
	APIMode                  string    `bson:"api_mode,omitempty"`
	VertexProject            string    `bson:"vertex_project,omitempty"`
	VertexLocation           string    `bson:"vertex_location,omitempty"`
	ServiceAccountFile       string    `bson:"service_account_file,omitempty"`
	ServiceAccountJSON       string    `bson:"service_account_json,omitempty"`
	ServiceAccountJSONBase64 string    `bson:"service_account_json_base64,omitempty"`
	GCPScope                 string    `bson:"gcp_scope,omitempty"`
	ProxyURL                 string    `bson:"proxy_url,omitempty"`
	APIKeyProxyURLs          []string  `bson:"api_key_proxy_urls,omitempty"`
	Models                   []string  `bson:"models,omitempty"`
	ModelsMode               string    `bson:"models_mode,omitempty"`
	SessionStickyKeys        *bool     `bson:"session_sticky_keys,omitempty"`
	Billable                 *bool     `bson:"billable,omitempty"`
	CircuitBreakerEnabled    *bool     `bson:"circuit_breaker_enabled,omitempty"`
	Enabled                  bool      `bson:"enabled"`
	CreatedAt                time.Time `bson:"created_at"`
	UpdatedAt                time.Time `bson:"updated_at"`
	RowVersion               int64     `bson:"row_version,omitempty"`
}

type mongoCredentialIDFilter struct {
	ID string `bson:"_id"`
}

// MongoDBCredentialStore stores admin-managed provider credentials in
// MongoDB.
type MongoDBCredentialStore struct {
	collection *mongo.Collection
}

// NewMongoDBCredentialStore creates collection indexes if needed.
func NewMongoDBCredentialStore(database *mongo.Database) (*MongoDBCredentialStore, error) {
	if database == nil {
		return nil, fmt.Errorf("database is required")
	}
	coll := database.Collection("provider_credentials")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	indexes := []mongo.IndexModel{
		{Keys: bson.D{{Key: "enabled", Value: 1}}},
		{Keys: bson.D{{Key: "updated_at", Value: -1}}},
	}
	if _, err := coll.Indexes().CreateMany(ctx, indexes); err != nil {
		return nil, fmt.Errorf("create provider_credentials indexes: %w", err)
	}
	return &MongoDBCredentialStore{collection: coll}, nil
}

func (s *MongoDBCredentialStore) List(ctx context.Context) ([]ManagedProviderCredential, error) {
	cursor, err := s.collection.Find(ctx, bson.M{}, options.Find().SetSort(bson.D{{Key: "_id", Value: 1}}))
	if err != nil {
		return nil, fmt.Errorf("list provider credentials: %w", err)
	}
	defer cursor.Close(ctx)

	result := make([]ManagedProviderCredential, 0)
	for cursor.Next(ctx) {
		var doc mongoCredentialDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("decode provider credential: %w", err)
		}
		result = append(result, credentialFromMongo(doc))
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("iterate provider credentials: %w", err)
	}
	return result, nil
}

func (s *MongoDBCredentialStore) Get(ctx context.Context, name string) (*ManagedProviderCredential, error) {
	var doc mongoCredentialDocument
	err := s.collection.FindOne(ctx, mongoCredentialIDFilter{ID: normalizeCredentialName(name)}).Decode(&doc)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, ErrCredentialNotFound
		}
		return nil, fmt.Errorf("get provider credential: %w", err)
	}
	cred := credentialFromMongo(doc)
	return &cred, nil
}

func (s *MongoDBCredentialStore) Upsert(ctx context.Context, cred ManagedProviderCredential) error {
	stampCredentialUpsert(&cred)
	update := mongoCredentialUpdate(cred)
	update["$inc"] = bson.M{"row_version": 1}
	_, err := s.collection.UpdateOne(ctx, mongoCredentialIDFilter{ID: normalizeCredentialName(cred.Name)}, update, options.UpdateOne().SetUpsert(true))
	if err != nil {
		return fmt.Errorf("upsert provider credential: %w", err)
	}
	return nil
}

func (s *MongoDBCredentialStore) UpsertCAS(ctx context.Context, cred ManagedProviderCredential, expected *ManagedProviderCredential) error {
	stampCredentialUpsert(&cred)
	if expected == nil {
		doc := mongoCredentialDocumentFrom(cred)
		doc.ID = normalizeCredentialName(cred.Name)
		doc.RowVersion = 1
		if _, err := s.collection.InsertOne(ctx, doc); err != nil {
			if mongo.IsDuplicateKeyError(err) {
				return ErrCredentialConflict
			}
			return fmt.Errorf("insert provider credential: %w", err)
		}
		return nil
	}

	filter := bson.M{
		"_id":         normalizeCredentialName(cred.Name),
		"row_version": expected.rowVersion,
	}
	update := mongoCredentialUpdate(cred)
	update["$inc"] = bson.M{"row_version": 1}
	result, err := s.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		return fmt.Errorf("update provider credential: %w", err)
	}
	if result.MatchedCount == 0 {
		return ErrCredentialConflict
	}
	return nil
}

func (s *MongoDBCredentialStore) Delete(ctx context.Context, name string) error {
	result, err := s.collection.DeleteOne(ctx, mongoCredentialIDFilter{ID: normalizeCredentialName(name)})
	if err != nil {
		return fmt.Errorf("delete provider credential: %w", err)
	}
	if result.DeletedCount == 0 {
		return ErrCredentialNotFound
	}
	return nil
}

// swapSecrets replaces a credential's secret fields only while they still
// hold the values in current, and reports whether it did. Other fields are
// left alone, so a concurrent edit to them is never lost either.
func (s *MongoDBCredentialStore) swapSecrets(ctx context.Context, current, next ManagedProviderCredential) (bool, error) {
	filter := bson.M{
		"_id":                         normalizeCredentialName(current.Name),
		"api_keys":                    mongoListMatch(current.APIKeys),
		"service_account_json":        mongoStringMatch(current.ServiceAccountJSON),
		"service_account_json_base64": mongoStringMatch(current.ServiceAccountJSONBase64),
		"proxy_url":                   mongoStringMatch(current.ProxyURL),
		"api_key_proxy_urls":          mongoListMatch(current.APIKeyProxyURLs),
	}
	update := bson.M{"$set": bson.M{
		"api_keys":                    next.APIKeys,
		"service_account_json":        next.ServiceAccountJSON,
		"service_account_json_base64": next.ServiceAccountJSONBase64,
		"proxy_url":                   next.ProxyURL,
		"api_key_proxy_urls":          next.APIKeyProxyURLs,
	}}
	result, err := s.collection.UpdateOne(ctx, filter, update)
	if err != nil {
		return false, fmt.Errorf("swap provider credential secrets: %w", err)
	}
	return result.MatchedCount > 0, nil
}

// mongoStringMatch matches a stored string; an empty one may also be stored
// as a missing field.
func mongoStringMatch(value string) any {
	if value == "" {
		return bson.M{"$in": bson.A{nil, ""}}
	}
	return value
}

// mongoListMatch matches a stored list exactly; an empty one may be stored as
// null, a missing field, or an empty array.
func mongoListMatch(values []string) any {
	if len(values) == 0 {
		return bson.M{"$in": bson.A{nil, bson.A{}}}
	}
	return values
}

func (s *MongoDBCredentialStore) Close() error {
	return nil
}

func credentialFromMongo(doc mongoCredentialDocument) ManagedProviderCredential {
	cred := ManagedProviderCredential{
		Name:                     doc.ID,
		Type:                     doc.Type,
		BaseURL:                  doc.BaseURL,
		APIVersion:               doc.APIVersion,
		Backend:                  doc.Backend,
		AuthType:                 doc.AuthType,
		APIMode:                  doc.APIMode,
		VertexProject:            doc.VertexProject,
		VertexLocation:           doc.VertexLocation,
		ServiceAccountFile:       doc.ServiceAccountFile,
		ServiceAccountJSON:       doc.ServiceAccountJSON,
		ServiceAccountJSONBase64: doc.ServiceAccountJSONBase64,
		GCPScope:                 doc.GCPScope,
		ProxyURL:                 doc.ProxyURL,
		ModelsMode:               doc.ModelsMode,
		SessionStickyKeys:        doc.SessionStickyKeys,
		Billable:                 doc.Billable,
		CircuitBreakerEnabled:    doc.CircuitBreakerEnabled,
		Enabled:                  doc.Enabled,
		CreatedAt:                doc.CreatedAt.UTC(),
		UpdatedAt:                doc.UpdatedAt.UTC(),
		rowVersion:               doc.RowVersion,
	}
	if len(doc.APIKeys) > 0 {
		cred.APIKeys = append([]string(nil), doc.APIKeys...)
	}
	if len(doc.APIKeyProxyURLs) > 0 {
		cred.APIKeyProxyURLs = append([]string(nil), doc.APIKeyProxyURLs...)
	}
	if len(doc.Models) > 0 {
		cred.Models = append([]string(nil), doc.Models...)
	}
	return cred
}

func mongoCredentialUpdate(cred ManagedProviderCredential) bson.M {
	return bson.M{"$set": bson.M{
		"type":                        cred.Type,
		"api_keys":                    cred.APIKeys,
		"base_url":                    cred.BaseURL,
		"api_version":                 cred.APIVersion,
		"backend":                     cred.Backend,
		"auth_type":                   cred.AuthType,
		"api_mode":                    cred.APIMode,
		"vertex_project":              cred.VertexProject,
		"vertex_location":             cred.VertexLocation,
		"service_account_file":        cred.ServiceAccountFile,
		"service_account_json":        cred.ServiceAccountJSON,
		"service_account_json_base64": cred.ServiceAccountJSONBase64,
		"gcp_scope":                   cred.GCPScope,
		"proxy_url":                   cred.ProxyURL,
		"api_key_proxy_urls":          cred.APIKeyProxyURLs,
		"models":                      cred.Models,
		"models_mode":                 cred.ModelsMode,
		"session_sticky_keys":         sessionStickyKeysEnabled(cred.SessionStickyKeys),
		"billable":                    enabledByDefault(cred.Billable),
		"circuit_breaker_enabled":     cred.CircuitBreakerEnabled,
		"enabled":                     cred.Enabled,
		"updated_at":                  cred.UpdatedAt,
	}, "$setOnInsert": bson.M{
		"created_at": cred.CreatedAt,
	}}
}

func mongoCredentialDocumentFrom(cred ManagedProviderCredential) mongoCredentialDocument {
	return mongoCredentialDocument{
		ID:                       normalizeCredentialName(cred.Name),
		Type:                     cred.Type,
		APIKeys:                  cred.APIKeys,
		BaseURL:                  cred.BaseURL,
		APIVersion:               cred.APIVersion,
		Backend:                  cred.Backend,
		AuthType:                 cred.AuthType,
		APIMode:                  cred.APIMode,
		VertexProject:            cred.VertexProject,
		VertexLocation:           cred.VertexLocation,
		ServiceAccountFile:       cred.ServiceAccountFile,
		ServiceAccountJSON:       cred.ServiceAccountJSON,
		ServiceAccountJSONBase64: cred.ServiceAccountJSONBase64,
		GCPScope:                 cred.GCPScope,
		ProxyURL:                 cred.ProxyURL,
		APIKeyProxyURLs:          cred.APIKeyProxyURLs,
		Models:                   cred.Models,
		ModelsMode:               cred.ModelsMode,
		SessionStickyKeys:        cred.SessionStickyKeys,
		Billable:                 cred.Billable,
		CircuitBreakerEnabled:    cred.CircuitBreakerEnabled,
		Enabled:                  cred.Enabled,
		CreatedAt:                cred.CreatedAt,
		UpdatedAt:                cred.UpdatedAt,
	}
}
