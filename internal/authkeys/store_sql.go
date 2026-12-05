package authkeys

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/enterpilot/gomodel/internal/storage/sqlutil"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
)

// SQLStore stores auth keys in a SQL database.
type SQLStore struct {
	db sqlx.DB
}

// Boolean defaults are spelled TRUE/FALSE rather than 1/0: PostgreSQL rejects
// an integer default on a BOOLEAN column, and SQLite accepts the keywords and
// stores them as 1/0 in its INTEGER column.
var sqlTable = `CREATE TABLE IF NOT EXISTS auth_keys (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		user_path TEXT,
		labels ` + sqlx.TypeJSON + `,
		allowed_models ` + sqlx.TypeJSON + `,
		dashboard_access ` + sqlx.TypeBool + ` NOT NULL DEFAULT FALSE,
		passthrough_access ` + sqlx.TypeBool + ` NOT NULL DEFAULT TRUE,
		redacted_value TEXT NOT NULL,
		secret_hash TEXT NOT NULL UNIQUE,
		imported_from TEXT,
		enabled ` + sqlx.TypeBool + ` NOT NULL DEFAULT TRUE,
		expires_at ` + sqlx.TypeInt64 + `,
		deactivated_at ` + sqlx.TypeInt64 + `,
		hidden_at ` + sqlx.TypeInt64 + `,
		created_at ` + sqlx.TypeInt64 + ` NOT NULL,
		updated_at ` + sqlx.TypeInt64 + ` NOT NULL
	)`

var sqlIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_auth_keys_enabled ON auth_keys(enabled)`,
	`CREATE INDEX IF NOT EXISTS idx_auth_keys_created_at ON auth_keys(created_at DESC)`,
}

// sqlMigrations backfill columns added after the table's first release.
// passthrough_access defaults to TRUE so keys issued before the column
// existed keep passthrough; Create always writes the column explicitly.
var sqlMigrations = []string{
	`ALTER TABLE auth_keys ADD COLUMN user_path TEXT`,
	`ALTER TABLE auth_keys ADD COLUMN labels ` + sqlx.TypeJSON,
	`ALTER TABLE auth_keys ADD COLUMN dashboard_access ` + sqlx.TypeBool + ` NOT NULL DEFAULT FALSE`,
	`ALTER TABLE auth_keys ADD COLUMN allowed_models ` + sqlx.TypeJSON,
	`ALTER TABLE auth_keys ADD COLUMN imported_from TEXT`,
	`ALTER TABLE auth_keys ADD COLUMN passthrough_access ` + sqlx.TypeBool + ` NOT NULL DEFAULT TRUE`,
	`ALTER TABLE auth_keys ADD COLUMN hidden_at ` + sqlx.TypeInt64,
}

const selectAuthKeyColumns = `
	SELECT id, name, description, user_path, labels, allowed_models, dashboard_access,
		passthrough_access, redacted_value, secret_hash, imported_from, enabled, expires_at, deactivated_at,
		hidden_at, created_at, updated_at
	FROM auth_keys
`

// NewSQLStore creates the auth_keys table and indexes if needed.
func NewSQLStore(ctx context.Context, db sqlx.DB) (*SQLStore, error) {
	if db == nil {
		return nil, fmt.Errorf("database connection is required")
	}
	if err := db.Schema(ctx, sqlTable); err != nil {
		return nil, fmt.Errorf("failed to create auth_keys table: %w", err)
	}
	// Migrations run before the indexes so that an index over a backfilled
	// column would find it present on an older database.
	if err := sqlx.AddColumns(ctx, db, sqlMigrations...); err != nil {
		return nil, err
	}
	if err := db.Schema(ctx, sqlIndexes...); err != nil {
		return nil, fmt.Errorf("failed to create auth_keys index: %w", err)
	}
	return &SQLStore{db: db}, nil
}

func (s *SQLStore) List(ctx context.Context) ([]AuthKey, error) {
	rows, err := s.db.Query(ctx, selectAuthKeyColumns+`ORDER BY created_at DESC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list auth keys: %w", err)
	}
	defer rows.Close()
	result, err := collectAuthKeys(rows, scanSQLAuthKey)
	if err != nil {
		return nil, fmt.Errorf("iterate auth keys: %w", err)
	}
	return result, nil
}

func (s *SQLStore) Create(ctx context.Context, key AuthKey) error {
	affected, err := s.db.Exec(ctx, `
		INSERT INTO auth_keys (
			id, name, description, user_path, labels, allowed_models, dashboard_access,
			passthrough_access, redacted_value, secret_hash, imported_from, enabled, expires_at,
			deactivated_at, hidden_at, created_at, updated_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (secret_hash) DO NOTHING
	`, key.ID, key.Name, key.Description,
		sqlutil.NullableString(key.UserPath), sqlutil.NullableJSONStrings(key.Labels, key.ID),
		sqlutil.NullableJSONStrings(key.AllowedModels, key.ID),
		key.DashboardAccess, key.PassthroughAccess, key.RedactedValue, key.SecretHash,
		sqlutil.NullableString(key.ImportedFrom), key.Enabled,
		sqlutil.UnixOrNil(key.ExpiresAt), sqlutil.UnixOrNil(key.DeactivatedAt), sqlutil.UnixOrNil(key.HiddenAt),
		key.CreatedAt.Unix(), key.UpdatedAt.Unix())
	if err != nil {
		return fmt.Errorf("create auth key: %w", err)
	}
	if affected == 0 {
		return ErrSecretHashExists
	}
	return nil
}

func (s *SQLStore) UpdateImported(ctx context.Context, key AuthKey) error {
	affected, err := s.db.Exec(ctx, `
		UPDATE auth_keys
		SET name = ?,
			description = ?,
			user_path = ?,
			labels = ?,
			allowed_models = ?,
			redacted_value = ?,
			expires_at = ?,
			updated_at = ?
		WHERE id = ?
	`, key.Name, key.Description, sqlutil.NullableString(key.UserPath),
		sqlutil.NullableJSONStrings(key.Labels, key.ID), sqlutil.NullableJSONStrings(key.AllowedModels, key.ID),
		key.RedactedValue, sqlutil.UnixOrNil(key.ExpiresAt), key.UpdatedAt.Unix(), normalizeID(key.ID))
	if err != nil {
		return fmt.Errorf("update imported auth key: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) UpdateName(ctx context.Context, id, name string, now time.Time) error {
	affected, err := s.db.Exec(ctx, `
		UPDATE auth_keys
		SET name = ?,
			updated_at = ?
		WHERE id = ?
	`, name, now.Unix(), normalizeID(id))
	if err != nil {
		return fmt.Errorf("update auth key name: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) UpdateLabels(ctx context.Context, id string, labels []string, now time.Time) error {
	affected, err := s.db.Exec(ctx, `
		UPDATE auth_keys
		SET labels = ?,
			updated_at = ?
		WHERE id = ?
	`, sqlutil.NullableJSONStrings(labels, id), now.Unix(), normalizeID(id))
	if err != nil {
		return fmt.Errorf("update auth key labels: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) UpdateAllowedModels(ctx context.Context, id string, allowedModels []string, now time.Time) error {
	affected, err := s.db.Exec(ctx, `
		UPDATE auth_keys
		SET allowed_models = ?,
			updated_at = ?
		WHERE id = ?
	`, sqlutil.NullableJSONStrings(allowedModels, id), now.Unix(), normalizeID(id))
	if err != nil {
		return fmt.Errorf("update auth key allowed models: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) UpdateDashboardAccess(ctx context.Context, id string, allowed bool, now time.Time) error {
	affected, err := s.db.Exec(ctx, `
		UPDATE auth_keys
		SET dashboard_access = ?,
			updated_at = ?
		WHERE id = ?
	`, allowed, now.Unix(), normalizeID(id))
	if err != nil {
		return fmt.Errorf("update auth key dashboard access: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) UpdatePassthroughAccess(ctx context.Context, id string, allowed bool, now time.Time) error {
	affected, err := s.db.Exec(ctx, `
		UPDATE auth_keys
		SET passthrough_access = ?,
			updated_at = ?
		WHERE id = ?
	`, allowed, now.Unix(), normalizeID(id))
	if err != nil {
		return fmt.Errorf("update auth key passthrough access: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) Deactivate(ctx context.Context, id string, now time.Time) error {
	affected, err := s.db.Exec(ctx, `
		UPDATE auth_keys
		SET enabled = FALSE,
			deactivated_at = COALESCE(deactivated_at, ?),
			updated_at = ?
		WHERE id = ?
	`, now.Unix(), now.Unix(), normalizeID(id))
	if err != nil {
		return fmt.Errorf("deactivate auth key: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) Hide(ctx context.Context, id string, now time.Time) error {
	affected, err := s.db.Exec(ctx, `
		UPDATE auth_keys
		SET enabled = FALSE,
			deactivated_at = COALESCE(deactivated_at, ?),
			hidden_at = COALESCE(hidden_at, ?),
			updated_at = ?
		WHERE id = ?
	`, now.Unix(), now.Unix(), now.Unix(), normalizeID(id))
	if err != nil {
		return fmt.Errorf("hide auth key: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteInactive repeats the AuthKey.Active test in the statement, so the
// check and the delete are one atomic step.
func (s *SQLStore) DeleteInactive(ctx context.Context, id string, now time.Time) error {
	affected, err := s.db.Exec(ctx, `
		DELETE FROM auth_keys
		WHERE id = ?
			AND (enabled = FALSE
				OR deactivated_at IS NOT NULL
				OR (expires_at IS NOT NULL AND expires_at <= ?))
	`, normalizeID(id), now.Unix())
	if err != nil {
		return fmt.Errorf("delete auth key: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) Close() error {
	return nil
}

func scanSQLAuthKey(scanner authKeyScanner) (AuthKey, error) {
	var key AuthKey
	var userPath, labelsJSON, allowedModelsJSON, importedFrom *string
	var expiresAt, deactivatedAt, hiddenAt *int64
	var createdAt, updatedAt int64
	if err := scanner.Scan(
		&key.ID,
		&key.Name,
		&key.Description,
		&userPath,
		&labelsJSON,
		&allowedModelsJSON,
		&key.DashboardAccess,
		&key.PassthroughAccess,
		&key.RedactedValue,
		&key.SecretHash,
		&importedFrom,
		&key.Enabled,
		&expiresAt,
		&deactivatedAt,
		&hiddenAt,
		&createdAt,
		&updatedAt,
	); err != nil {
		if errors.Is(err, sqlx.ErrNoRows) {
			return AuthKey{}, ErrNotFound
		}
		return AuthKey{}, err
	}
	key.UserPath = sqlutil.DerefTrimmed(userPath)
	key.ImportedFrom = sqlutil.DerefTrimmed(importedFrom)
	if labelsJSON != nil {
		key.Labels = sqlutil.StringsFromJSON(*labelsJSON, key.ID)
	}
	if allowedModelsJSON != nil {
		key.AllowedModels = sqlutil.StringsFromJSON(*allowedModelsJSON, key.ID)
	}
	key.ExpiresAt = sqlutil.TimeFromUnixPtr(expiresAt)
	key.DeactivatedAt = sqlutil.TimeFromUnixPtr(deactivatedAt)
	key.HiddenAt = sqlutil.TimeFromUnixPtr(hiddenAt)
	key.CreatedAt = sqlutil.TimeFromUnix(createdAt)
	key.UpdatedAt = sqlutil.TimeFromUnix(updatedAt)
	return key, nil
}
