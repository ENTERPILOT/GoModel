package users

import (
	"context"
	"fmt"

	"github.com/enterpilot/gomodel/internal/storage/sqlutil"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
)

// SQLStore stores user policies in a SQL database.
type SQLStore struct {
	db sqlx.DB
}

var sqlTable = `CREATE TABLE IF NOT EXISTS users (
		user_path TEXT PRIMARY KEY,
		allowed_models ` + sqlx.TypeJSONText + ` NOT NULL DEFAULT '[]',
		description TEXT NOT NULL DEFAULT '',
		default_model TEXT NOT NULL DEFAULT '',
		max_reasoning_effort TEXT NOT NULL DEFAULT '',
		cap_default_reasoning_effort ` + sqlx.TypeInt64 + ` NOT NULL DEFAULT 0,
		max_output_tokens ` + sqlx.TypeInt64 + ` NOT NULL DEFAULT 0,
		api_access ` + sqlx.TypeJSONText + ` NOT NULL DEFAULT '[]',
		created_at ` + sqlx.TypeInt64 + ` NOT NULL,
		updated_at ` + sqlx.TypeInt64 + ` NOT NULL
	)`

// userMigrations backfill columns added after the table's first release.
var userMigrations = []string{
	"ALTER TABLE users ADD COLUMN default_model TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE users ADD COLUMN max_reasoning_effort TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE users ADD COLUMN cap_default_reasoning_effort " + sqlx.TypeInt64 + " NOT NULL DEFAULT 0",
	"ALTER TABLE users ADD COLUMN max_output_tokens " + sqlx.TypeInt64 + " NOT NULL DEFAULT 0",
	"ALTER TABLE users ADD COLUMN api_access " + sqlx.TypeJSONText + " NOT NULL DEFAULT '[]'",
}

// NewSQLStore creates the users table if needed.
func NewSQLStore(ctx context.Context, db sqlx.DB) (*SQLStore, error) {
	if db == nil {
		return nil, fmt.Errorf("database connection is required")
	}
	if err := db.Schema(ctx, sqlTable); err != nil {
		return nil, fmt.Errorf("failed to create users table: %w", err)
	}
	if err := sqlx.AddColumns(ctx, db, userMigrations...); err != nil {
		return nil, err
	}
	return &SQLStore{db: db}, nil
}

func (s *SQLStore) List(ctx context.Context) ([]User, error) {
	rows, err := s.db.Query(ctx, `
		SELECT user_path, allowed_models, description, default_model, max_reasoning_effort, cap_default_reasoning_effort, max_output_tokens, api_access, created_at, updated_at
		FROM users
		ORDER BY user_path ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()

	result := make([]User, 0)
	for rows.Next() {
		var user User
		var allowedJSON, apiAccessJSON string
		var maxOutputTokens, capDefaultEffort, createdAt, updatedAt int64
		if err := rows.Scan(&user.UserPath, &allowedJSON, &user.Description, &user.DefaultModel, &user.MaxReasoningEffort, &capDefaultEffort, &maxOutputTokens, &apiAccessJSON, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("scan user: %w", err)
		}
		if user.AllowedModels, err = sqlutil.DecodeJSONStrings([]byte(allowedJSON)); err != nil {
			return nil, fmt.Errorf("decode allowed_models: %w", err)
		}
		if user.APIAccess, err = sqlutil.DecodeJSONStrings([]byte(apiAccessJSON)); err != nil {
			return nil, fmt.Errorf("decode api_access: %w", err)
		}
		user.CapDefaultReasoningEffort = capDefaultEffort != 0
		user.MaxOutputTokens = int(maxOutputTokens)
		user.CreatedAt = sqlutil.TimeFromUnix(createdAt)
		user.UpdatedAt = sqlutil.TimeFromUnix(updatedAt)
		result = append(result, user)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate users: %w", err)
	}
	return result, nil
}

func (s *SQLStore) Upsert(ctx context.Context, user User) error {
	var capDefault int64
	if user.CapDefaultReasoningEffort {
		capDefault = 1
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO users (user_path, allowed_models, description, default_model, max_reasoning_effort, cap_default_reasoning_effort, max_output_tokens, api_access, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_path) DO UPDATE SET
			allowed_models = excluded.allowed_models,
			description = excluded.description,
			default_model = excluded.default_model,
			max_reasoning_effort = excluded.max_reasoning_effort,
			cap_default_reasoning_effort = excluded.cap_default_reasoning_effort,
			max_output_tokens = excluded.max_output_tokens,
			api_access = excluded.api_access,
			updated_at = excluded.updated_at
	`, user.UserPath, sqlutil.JSONStrings(user.AllowedModels), user.Description, user.DefaultModel, user.MaxReasoningEffort, capDefault, int64(user.MaxOutputTokens), sqlutil.JSONStrings(user.APIAccess), user.CreatedAt.Unix(), user.UpdatedAt.Unix())
	if err != nil {
		return fmt.Errorf("upsert user: %w", err)
	}
	return nil
}

func (s *SQLStore) Delete(ctx context.Context, userPath string) error {
	affected, err := s.db.Exec(ctx, `DELETE FROM users WHERE user_path = ?`, userPath)
	if err != nil {
		return fmt.Errorf("delete user: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) Close() error {
	return nil
}
