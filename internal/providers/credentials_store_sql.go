package providers

import (
	"context"
	"errors"
	"fmt"

	"github.com/enterpilot/gomodel/internal/storage/sqlutil"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
)

// SQLCredentialStore stores admin-managed provider credentials in a SQL
// database.
type SQLCredentialStore struct {
	db sqlx.DB
}

var credentialSQLSchema = []string{
	`CREATE TABLE IF NOT EXISTS provider_credentials (
		name TEXT PRIMARY KEY,
		type TEXT NOT NULL,
		api_keys TEXT NOT NULL DEFAULT '[]',
		session_sticky_keys ` + sqlx.TypeBool + ` NOT NULL DEFAULT TRUE,
		billable ` + sqlx.TypeBool + ` NOT NULL DEFAULT TRUE,
		circuit_breaker_enabled TEXT NOT NULL DEFAULT '',
		base_url TEXT NOT NULL DEFAULT '',
		api_version TEXT NOT NULL DEFAULT '',
		backend TEXT NOT NULL DEFAULT '',
		auth_type TEXT NOT NULL DEFAULT '',
		api_mode TEXT NOT NULL DEFAULT '',
		vertex_project TEXT NOT NULL DEFAULT '',
		vertex_location TEXT NOT NULL DEFAULT '',
		service_account_file TEXT NOT NULL DEFAULT '',
		service_account_json TEXT NOT NULL DEFAULT '',
		service_account_json_base64 TEXT NOT NULL DEFAULT '',
		gcp_scope TEXT NOT NULL DEFAULT '',
		proxy_url TEXT NOT NULL DEFAULT '',
		api_key_proxy_urls TEXT NOT NULL DEFAULT '[]',
		models TEXT NOT NULL DEFAULT '[]',
		models_mode TEXT NOT NULL DEFAULT '',
		enabled ` + sqlx.TypeBool + ` NOT NULL DEFAULT TRUE,
		created_at ` + sqlx.TypeInt64 + ` NOT NULL,
		updated_at ` + sqlx.TypeInt64 + ` NOT NULL,
		row_version ` + sqlx.TypeInt64 + ` NOT NULL DEFAULT 0
	)`,
	`CREATE INDEX IF NOT EXISTS idx_provider_credentials_enabled ON provider_credentials(enabled)`,
}

const selectCredentialColumns = `name, type, api_keys, base_url, api_version, backend, auth_type, api_mode, ` +
	`vertex_project, vertex_location, service_account_file, service_account_json, ` +
	`service_account_json_base64, gcp_scope, proxy_url, api_key_proxy_urls, models, models_mode, session_sticky_keys, billable, circuit_breaker_enabled, enabled, created_at, updated_at, row_version`

// NewSQLCredentialStore creates the provider_credentials table and indexes if
// needed.
func NewSQLCredentialStore(ctx context.Context, db sqlx.DB) (*SQLCredentialStore, error) {
	if db == nil {
		return nil, fmt.Errorf("database connection is required")
	}
	if err := db.Schema(ctx, credentialSQLSchema...); err != nil {
		return nil, fmt.Errorf("failed to create provider_credentials table: %w", err)
	}
	if err := sqlx.AddColumns(ctx, db,
		`ALTER TABLE provider_credentials ADD COLUMN session_sticky_keys `+sqlx.TypeBool+` NOT NULL DEFAULT TRUE`,
		`ALTER TABLE provider_credentials ADD COLUMN proxy_url TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE provider_credentials ADD COLUMN billable `+sqlx.TypeBool+` NOT NULL DEFAULT TRUE`,
		`ALTER TABLE provider_credentials ADD COLUMN circuit_breaker_enabled TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE provider_credentials ADD COLUMN models_mode TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE provider_credentials ADD COLUMN api_key_proxy_urls TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE provider_credentials ADD COLUMN row_version `+sqlx.TypeInt64+` NOT NULL DEFAULT 0`,
	); err != nil {
		return nil, fmt.Errorf("migrate provider_credentials: %w", err)
	}
	return &SQLCredentialStore{db: db}, nil
}

func (s *SQLCredentialStore) List(ctx context.Context) ([]ManagedProviderCredential, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+selectCredentialColumns+` FROM provider_credentials ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("list provider credentials: %w", err)
	}
	defer rows.Close()
	return collectManagedProviderCredentials(func() (ManagedProviderCredential, bool, error) {
		if !rows.Next() {
			return ManagedProviderCredential{}, false, nil
		}
		cred, err := scanSQLCredential(rows)
		return cred, true, err
	}, rows.Err)
}

func (s *SQLCredentialStore) Get(ctx context.Context, name string) (*ManagedProviderCredential, error) {
	row := s.db.QueryRow(ctx,
		`SELECT `+selectCredentialColumns+` FROM provider_credentials WHERE name = ?`,
		normalizeCredentialName(name))
	cred, err := scanSQLCredential(row)
	if err != nil {
		if errors.Is(err, sqlx.ErrNoRows) {
			return nil, ErrCredentialNotFound
		}
		return nil, err
	}
	return &cred, nil
}

func (s *SQLCredentialStore) Upsert(ctx context.Context, cred ManagedProviderCredential) error {
	stampCredentialUpsert(&cred)
	keysJSON := sqlutil.JSONStrings(cred.APIKeys)
	keyProxiesJSON := sqlutil.JSONStrings(cred.APIKeyProxyURLs)
	modelsJSON := sqlutil.JSONStrings(cred.Models)
	_, err := s.db.Exec(ctx, `
		INSERT INTO provider_credentials (
			name, type, api_keys, base_url, api_version, backend, auth_type, api_mode,
			vertex_project, vertex_location, service_account_file, service_account_json,
			service_account_json_base64, gcp_scope, proxy_url, api_key_proxy_urls, models, models_mode,
			session_sticky_keys, billable, circuit_breaker_enabled, enabled, created_at, updated_at, row_version
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
		ON CONFLICT(name) DO UPDATE SET
			type = excluded.type,
			api_keys = excluded.api_keys,
			base_url = excluded.base_url,
			api_version = excluded.api_version,
			backend = excluded.backend,
			auth_type = excluded.auth_type,
			api_mode = excluded.api_mode,
			vertex_project = excluded.vertex_project,
			vertex_location = excluded.vertex_location,
			service_account_file = excluded.service_account_file,
			service_account_json = excluded.service_account_json,
			service_account_json_base64 = excluded.service_account_json_base64,
			gcp_scope = excluded.gcp_scope,
			proxy_url = excluded.proxy_url,
			api_key_proxy_urls = excluded.api_key_proxy_urls,
			models = excluded.models,
			models_mode = excluded.models_mode,
			session_sticky_keys = excluded.session_sticky_keys,
			billable = excluded.billable,
			circuit_breaker_enabled = excluded.circuit_breaker_enabled,
			enabled = excluded.enabled,
			row_version = provider_credentials.row_version + 1,
			updated_at = excluded.updated_at
	`,
		normalizeCredentialName(cred.Name),
		cred.Type,
		keysJSON,
		cred.BaseURL,
		cred.APIVersion,
		cred.Backend,
		cred.AuthType,
		cred.APIMode,
		cred.VertexProject,
		cred.VertexLocation,
		cred.ServiceAccountFile,
		cred.ServiceAccountJSON,
		cred.ServiceAccountJSONBase64,
		cred.GCPScope,
		cred.ProxyURL,
		keyProxiesJSON,
		modelsJSON,
		cred.ModelsMode,
		sessionStickyKeysEnabled(cred.SessionStickyKeys),
		enabledByDefault(cred.Billable),
		encodeTriStateBool(cred.CircuitBreakerEnabled),
		cred.Enabled,
		cred.CreatedAt.Unix(),
		cred.UpdatedAt.Unix(),
	)
	if err != nil {
		return fmt.Errorf("upsert provider credential: %w", err)
	}
	return nil
}

func (s *SQLCredentialStore) UpsertCAS(ctx context.Context, cred ManagedProviderCredential, expected *ManagedProviderCredential) error {
	stampCredentialUpsert(&cred)
	keysJSON := sqlutil.JSONStrings(cred.APIKeys)
	keyProxiesJSON := sqlutil.JSONStrings(cred.APIKeyProxyURLs)
	modelsJSON := sqlutil.JSONStrings(cred.Models)
	values := []any{
		normalizeCredentialName(cred.Name),
		cred.Type,
		keysJSON,
		cred.BaseURL,
		cred.APIVersion,
		cred.Backend,
		cred.AuthType,
		cred.APIMode,
		cred.VertexProject,
		cred.VertexLocation,
		cred.ServiceAccountFile,
		cred.ServiceAccountJSON,
		cred.ServiceAccountJSONBase64,
		cred.GCPScope,
		cred.ProxyURL,
		keyProxiesJSON,
		modelsJSON,
		cred.ModelsMode,
		sessionStickyKeysEnabled(cred.SessionStickyKeys),
		enabledByDefault(cred.Billable),
		encodeTriStateBool(cred.CircuitBreakerEnabled),
		cred.Enabled,
		cred.CreatedAt.Unix(),
		cred.UpdatedAt.Unix(),
	}
	if expected == nil {
		values = append(values, normalizeCredentialName(cred.Name))
		affected, err := s.db.Exec(ctx, `
			INSERT INTO provider_credentials (
				name, type, api_keys, base_url, api_version, backend, auth_type, api_mode,
				vertex_project, vertex_location, service_account_file, service_account_json,
				service_account_json_base64, gcp_scope, proxy_url, api_key_proxy_urls, models, models_mode,
				session_sticky_keys, billable, circuit_breaker_enabled, enabled, created_at, updated_at, row_version
			)
			SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1
			WHERE NOT EXISTS (SELECT 1 FROM provider_credentials WHERE name = ?)
		`, values...)
		if err != nil {
			return fmt.Errorf("insert provider credential: %w", err)
		}
		if affected == 0 {
			return ErrCredentialConflict
		}
		return nil
	}

	values = append(append([]any{}, values[1:]...), cred.rowVersion+1, normalizeCredentialName(cred.Name), expected.rowVersion)
	affected, err := s.db.Exec(ctx, `
		UPDATE provider_credentials SET
			type = ?, api_keys = ?, base_url = ?, api_version = ?, backend = ?, auth_type = ?,
			api_mode = ?, vertex_project = ?, vertex_location = ?, service_account_file = ?,
			service_account_json = ?, service_account_json_base64 = ?, gcp_scope = ?,
			proxy_url = ?, api_key_proxy_urls = ?, models = ?, models_mode = ?,
			session_sticky_keys = ?, billable = ?, circuit_breaker_enabled = ?, enabled = ?,
			created_at = ?, updated_at = ?, row_version = ?
		WHERE name = ? AND row_version = ?
	`, values...)
	if err != nil {
		return fmt.Errorf("update provider credential: %w", err)
	}
	if affected == 0 {
		return ErrCredentialConflict
	}
	return nil
}

func (s *SQLCredentialStore) Delete(ctx context.Context, name string) error {
	affected, err := s.db.Exec(ctx,
		`DELETE FROM provider_credentials WHERE name = ?`, normalizeCredentialName(name))
	if err != nil {
		return fmt.Errorf("delete provider credential: %w", err)
	}
	if affected == 0 {
		return ErrCredentialNotFound
	}
	return nil
}

// swapSecrets replaces a credential's secret columns only while they still
// hold the values in current, and reports whether it did. Other columns are
// left alone, so a concurrent edit to them is never lost either.
func (s *SQLCredentialStore) swapSecrets(ctx context.Context, current, next ManagedProviderCredential) (bool, error) {
	currentKeys := sqlutil.JSONStrings(current.APIKeys)
	nextKeys := sqlutil.JSONStrings(next.APIKeys)
	currentKeyProxies := sqlutil.JSONStrings(current.APIKeyProxyURLs)
	nextKeyProxies := sqlutil.JSONStrings(next.APIKeyProxyURLs)
	affected, err := s.db.Exec(ctx, `
		UPDATE provider_credentials
		SET api_keys = ?, service_account_json = ?, service_account_json_base64 = ?, proxy_url = ?, api_key_proxy_urls = ?
		WHERE name = ? AND api_keys = ? AND service_account_json = ? AND service_account_json_base64 = ? AND proxy_url = ? AND api_key_proxy_urls = ?
	`,
		nextKeys, next.ServiceAccountJSON, next.ServiceAccountJSONBase64, next.ProxyURL, nextKeyProxies,
		normalizeCredentialName(current.Name), currentKeys, current.ServiceAccountJSON, current.ServiceAccountJSONBase64, current.ProxyURL, currentKeyProxies,
	)
	if err != nil {
		return false, fmt.Errorf("swap provider credential secrets: %w", err)
	}
	return affected > 0, nil
}

func (s *SQLCredentialStore) Close() error {
	return nil
}

func scanSQLCredential(scanner sqlx.Row) (ManagedProviderCredential, error) {
	var cred ManagedProviderCredential
	var apiKeys, keyProxies, models []byte
	var sessionStickyKeys, billable bool
	var circuitBreakerEnabled string
	var createdAt, updatedAt, rowVersion int64
	if err := scanner.Scan(
		&cred.Name,
		&cred.Type,
		&apiKeys,
		&cred.BaseURL,
		&cred.APIVersion,
		&cred.Backend,
		&cred.AuthType,
		&cred.APIMode,
		&cred.VertexProject,
		&cred.VertexLocation,
		&cred.ServiceAccountFile,
		&cred.ServiceAccountJSON,
		&cred.ServiceAccountJSONBase64,
		&cred.GCPScope,
		&cred.ProxyURL,
		&keyProxies,
		&models,
		&cred.ModelsMode,
		&sessionStickyKeys,
		&billable,
		&circuitBreakerEnabled,
		&cred.Enabled,
		&createdAt,
		&updatedAt,
		&rowVersion,
	); err != nil {
		return ManagedProviderCredential{}, err
	}
	cred.SessionStickyKeys = &sessionStickyKeys
	cred.Billable = &billable
	cred.CircuitBreakerEnabled = decodeTriStateBool(circuitBreakerEnabled)
	var err error
	if cred.APIKeys, err = sqlutil.DecodeJSONStrings(apiKeys); err != nil {
		return ManagedProviderCredential{}, err
	}
	if cred.APIKeyProxyURLs, err = sqlutil.DecodeJSONStrings(keyProxies); err != nil {
		return ManagedProviderCredential{}, err
	}
	if cred.Models, err = sqlutil.DecodeJSONStrings(models); err != nil {
		return ManagedProviderCredential{}, err
	}
	cred.CreatedAt = sqlutil.TimeFromUnix(createdAt)
	cred.UpdatedAt = sqlutil.TimeFromUnix(updatedAt)
	cred.rowVersion = rowVersion
	return cred, nil
}

// encodeTriStateBool stores a *bool as "", "true", or "false" so an unset
// override survives a round trip on both SQL engines.
func encodeTriStateBool(value *bool) string {
	if value == nil {
		return ""
	}
	if *value {
		return "true"
	}
	return "false"
}

func decodeTriStateBool(value string) *bool {
	switch value {
	case "true":
		result := true
		return &result
	case "false":
		result := false
		return &result
	default:
		return nil
	}
}
