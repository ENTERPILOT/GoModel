package authkeys

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/enterpilot/gomodel/internal/apiaccess"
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
//
// api_access holds a JSON array as TEXT, not as a JSON column: conditional
// writes compare it with the text they read, which PostgreSQL's JSONB would
// reformat. NULL marks a key stored before the column existed.
var sqlTable = `CREATE TABLE IF NOT EXISTS auth_keys (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		description TEXT NOT NULL DEFAULT '',
		user_path TEXT,
		labels ` + sqlx.TypeJSON + `,
		allowed_models ` + sqlx.TypeJSON + `,
		dashboard_access ` + sqlx.TypeBool + ` NOT NULL DEFAULT FALSE,
		passthrough_access ` + sqlx.TypeBool + ` NOT NULL DEFAULT TRUE,
		api_access TEXT,
		redacted_value TEXT NOT NULL,
		secret_hash TEXT NOT NULL UNIQUE,
		imported_from TEXT,
		owner_principal_id TEXT NOT NULL DEFAULT '',
		enabled ` + sqlx.TypeBool + ` NOT NULL DEFAULT TRUE,
		expires_at ` + sqlx.TypeInt64 + `,
		deactivated_at ` + sqlx.TypeInt64 + `,
		created_at ` + sqlx.TypeInt64 + ` NOT NULL,
		updated_at ` + sqlx.TypeInt64 + ` NOT NULL
	)`

var sqlIndexes = []string{
	`CREATE INDEX IF NOT EXISTS idx_auth_keys_enabled ON auth_keys(enabled)`,
	`CREATE INDEX IF NOT EXISTS idx_auth_keys_created_at ON auth_keys(created_at DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_auth_keys_owner_principal_id ON auth_keys(owner_principal_id)`,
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
	`ALTER TABLE auth_keys ADD COLUMN api_access TEXT`,
	`ALTER TABLE auth_keys ADD COLUMN owner_principal_id TEXT NOT NULL DEFAULT ''`,
}

const selectAuthKeyColumns = `
	SELECT id, name, description, user_path, labels, allowed_models, dashboard_access,
		passthrough_access, api_access, redacted_value, secret_hash, imported_from, owner_principal_id, enabled, expires_at,
		deactivated_at, created_at, updated_at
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
	return insertSQLAuthKey(ctx, s.db, key)
}

// CreateForOwner reads the keys currently owned by ownerPrincipalID, lets build
// authorize and construct the new key outside the database transaction (so
// extension policies that perform SharedStore I/O never deadlock SQLite's
// single connection or hold a PostgreSQL lock across I/O), and then commits
// the insert inside a transaction after verifying the owner's keys have not
// changed concurrently.
func (s *SQLStore) CreateForOwner(ctx context.Context, ownerPrincipalID string, build func(owned []AuthKey) (AuthKey, error)) (AuthKey, error) {
	if ownerPrincipalID == "" {
		key, err := build(nil)
		if err != nil {
			return AuthKey{}, err
		}
		if err := insertSQLAuthKey(ctx, s.db, key); err != nil {
			return AuthKey{}, err
		}
		return key, nil
	}

	for range maxOwnerCreateRetries {
		owned, err := listSQLAuthKeysByOwner(ctx, s.db, ownerPrincipalID)
		if err != nil {
			return AuthKey{}, err
		}
		key, err := build(owned)
		if err != nil {
			return AuthKey{}, err
		}
		err = s.db.InTx(ctx, func(tx sqlx.Querier) error {
			if s.db.Dialect() == sqlx.PostgreSQL {
				if _, lockErr := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext(?))`, "auth_keys:owner:"+ownerPrincipalID); lockErr != nil {
					return fmt.Errorf("lock auth key owner: %w", lockErr)
				}
			}
			current, listErr := listSQLAuthKeysByOwner(ctx, tx, ownerPrincipalID)
			if listErr != nil {
				return listErr
			}
			if !ownedSnapshotMatches(owned, current) {
				return errOwnerStateChanged
			}
			return insertSQLAuthKey(ctx, tx, key)
		})
		if errors.Is(err, errOwnerStateChanged) {
			continue
		}
		if err != nil {
			return AuthKey{}, err
		}
		return key, nil
	}
	return AuthKey{}, fmt.Errorf("create auth key: concurrent modifications for owner %q exceeded retry budget", ownerPrincipalID)
}

func listSQLAuthKeysByOwner(ctx context.Context, q sqlx.Querier, ownerPrincipalID string) ([]AuthKey, error) {
	rows, err := q.Query(ctx, selectAuthKeyColumns+`WHERE owner_principal_id = ? ORDER BY created_at DESC, id ASC`, ownerPrincipalID)
	if err != nil {
		return nil, fmt.Errorf("list owned auth keys: %w", err)
	}
	defer rows.Close()
	owned, err := collectAuthKeys(rows, scanSQLAuthKey)
	if err != nil {
		return nil, fmt.Errorf("iterate owned auth keys: %w", err)
	}
	return owned, nil
}

func insertSQLAuthKey(ctx context.Context, q sqlx.Querier, key AuthKey) error {
	affected, err := q.Exec(ctx, `
		INSERT INTO auth_keys (
			id, name, description, user_path, labels, allowed_models, dashboard_access,
			passthrough_access, api_access, redacted_value, secret_hash, imported_from, owner_principal_id, enabled, expires_at,
			deactivated_at, created_at, updated_at
		)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (secret_hash) DO NOTHING
	`, key.ID, key.Name, key.Description,
		sqlutil.NullableString(key.UserPath), sqlutil.NullableJSONStrings(key.Labels, key.ID),
		sqlutil.NullableJSONStrings(key.AllowedModels, key.ID),
		key.DashboardAccess, key.PassthroughAccess, sqlutil.NullableString(apiAccessText(key.APIAccess)),
		key.RedactedValue, key.SecretHash,
		sqlutil.NullableString(key.ImportedFrom), key.OwnerPrincipalID, key.Enabled,
		sqlutil.UnixOrNil(key.ExpiresAt), sqlutil.UnixOrNil(key.DeactivatedAt),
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
		WHERE id = ? AND dashboard_access = ? AND passthrough_access = ? AND COALESCE(api_access, '') = ?
	`, key.Name, key.Description, sqlutil.NullableString(key.UserPath),
		sqlutil.NullableJSONStrings(key.Labels, key.ID), sqlutil.NullableJSONStrings(key.AllowedModels, key.ID),
		key.RedactedValue, sqlutil.UnixOrNil(key.ExpiresAt), key.UpdatedAt.Unix(), normalizeID(key.ID),
		key.DashboardAccess, key.PassthroughAccess, apiAccessText(key.APIAccess))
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

func (s *SQLStore) UpdateAPIAccess(ctx context.Context, seen AuthKey, apiAccess []string, now time.Time) error {
	dashboard, passthrough := apiaccess.Flags(apiAccess)
	affected, err := s.db.Exec(ctx, `
		UPDATE auth_keys
		SET api_access = ?,
			dashboard_access = ?,
			passthrough_access = ?,
			updated_at = ?
		WHERE id = ? AND COALESCE(user_path, '') = ?
			AND dashboard_access = ? AND passthrough_access = ? AND COALESCE(api_access, '') = ?
	`, sqlutil.NullableString(apiAccessText(apiAccess)), dashboard, passthrough, now.Unix(),
		normalizeID(seen.ID), seen.UserPath,
		seen.DashboardAccess, seen.PassthroughAccess, apiAccessText(seen.APIAccess))
	if err != nil {
		return fmt.Errorf("update auth key api access: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// apiAccessText is the api_access column for a list: its JSON array, or ""
// for no list, which is stored as NULL. Encoding a string slice cannot fail
// and always spells a list the same way, so the text also identifies it.
func apiAccessText(access []string) string {
	if len(access) == 0 {
		return ""
	}
	data, _ := json.Marshal(access)
	return string(data)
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

func (s *SQLStore) Delete(ctx context.Context, id string) error {
	affected, err := s.db.Exec(ctx, `DELETE FROM auth_keys WHERE id = ?`, normalizeID(id))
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
	var userPath, labelsJSON, allowedModelsJSON, apiAccessJSON, importedFrom *string
	var expiresAt, deactivatedAt *int64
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
		&apiAccessJSON,
		&key.RedactedValue,
		&key.SecretHash,
		&importedFrom,
		&key.OwnerPrincipalID,
		&key.Enabled,
		&expiresAt,
		&deactivatedAt,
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
	if apiAccessJSON != nil {
		key.APIAccess = sqlutil.StringsFromJSON(*apiAccessJSON, key.ID)
	}
	key.ExpiresAt = sqlutil.TimeFromUnixPtr(expiresAt)
	key.DeactivatedAt = sqlutil.TimeFromUnixPtr(deactivatedAt)
	key.CreatedAt = sqlutil.TimeFromUnix(createdAt)
	key.UpdatedAt = sqlutil.TimeFromUnix(updatedAt)
	return key, nil
}
