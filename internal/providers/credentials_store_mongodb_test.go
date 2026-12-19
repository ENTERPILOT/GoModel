package providers

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/enterpilot/gomodel/internal/storage/mongotest"
)

func TestNewMongoDBCredentialStoreRejectsNilDatabase(t *testing.T) {
	_, err := NewMongoDBCredentialStore(nil)
	require.ErrorContains(t, err, "database is required")
}

func TestMongoDBCredentialStoreOperationErrors(t *testing.T) {
	ctx := context.Background()
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://127.0.0.1:1/?serverSelectionTimeoutMS=250&connectTimeoutMS=250"))
	require.NoError(t, err)
	t.Cleanup(func() {
		disconnectCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = client.Disconnect(disconnectCtx)
	})
	store := &MongoDBCredentialStore{collection: client.Database("test").Collection("provider_credentials")}

	_, err = store.List(ctx)
	require.ErrorContains(t, err, "list provider credentials")
	_, err = store.Get(ctx, "missing")
	require.ErrorContains(t, err, "get provider credential")
	err = store.Upsert(ctx, ManagedProviderCredential{Name: "router", Type: "openai"})
	require.ErrorContains(t, err, "upsert provider credential")
	err = store.Delete(ctx, "router")
	require.ErrorContains(t, err, "delete provider credential")
	_, err = store.swapSecrets(ctx, ManagedProviderCredential{Name: "router"}, ManagedProviderCredential{Name: "router"})
	require.ErrorContains(t, err, "swap provider credential secrets")
}

func TestMongoDBCredentialStoreIndexCreationError(t *testing.T) {
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		ctx := context.Background()
		_, err := db.Collection("provider_credentials").Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: "conflict", Value: 1}},
			Options: options.Index().SetName("enabled_1"),
		})
		require.NoError(t, err)

		_, err = NewMongoDBCredentialStore(db)
		require.ErrorContains(t, err, "create provider_credentials indexes")
	})
}

func TestMongoDBCredentialStoreListDecodeError(t *testing.T) {
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		ctx := context.Background()
		store, err := NewMongoDBCredentialStore(db)
		require.NoError(t, err)
		_, err = store.collection.InsertOne(ctx, bson.M{"_id": "bad", "type": "openai", "enabled": "not-a-bool"})
		require.NoError(t, err)

		rows, err := store.List(ctx)
		require.ErrorContains(t, err, "decode provider credential")
		assert.Nil(t, rows)
	})
}

func TestMongoDBCredentialStoreListCursorError(t *testing.T) {
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		ctx := context.Background()
		store, err := NewMongoDBCredentialStore(db)
		require.NoError(t, err)

		documents := make([]any, 120)
		for index := range documents {
			documents[index] = bson.M{"_id": fmt.Sprintf("provider-%03d", index), "type": "openai", "enabled": true}
		}
		_, err = store.collection.InsertMany(ctx, documents)
		require.NoError(t, err)

		admin := db.Client().Database("admin")
		err = admin.RunCommand(ctx, bson.D{
			{Key: "configureFailPoint", Value: "failCommand"},
			{Key: "mode", Value: bson.D{{Key: "times", Value: 1}}},
			{Key: "data", Value: bson.D{
				{Key: "failCommands", Value: bson.A{"getMore"}},
				{Key: "errorCode", Value: 11600},
			}},
		}).Err()
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = admin.RunCommand(context.Background(), bson.D{
				{Key: "configureFailPoint", Value: "failCommand"},
				{Key: "mode", Value: "off"},
			}).Err()
		})

		rows, err := store.List(ctx)
		require.ErrorContains(t, err, "iterate provider credentials")
		assert.Nil(t, rows)
	})
}
