package virtualmodels

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/enterpilot/gomodel/internal/storage/sqlutil"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
)

// SQLStore stores virtual models in a SQL database.
type SQLStore struct {
	db sqlx.DB
}

var sqlSchema = []string{
	`CREATE TABLE IF NOT EXISTS virtual_models (
		source TEXT PRIMARY KEY,
		targets TEXT NOT NULL DEFAULT '[]',
		strategy TEXT NOT NULL DEFAULT '',
		strategy_plugin TEXT NOT NULL DEFAULT '',
		strategy_config TEXT NOT NULL DEFAULT '{}',
		session_affinity TEXT NOT NULL DEFAULT '',
		failover TEXT NOT NULL DEFAULT '',
		provider_name TEXT NOT NULL DEFAULT '',
		model TEXT NOT NULL DEFAULT '',
		user_paths TEXT NOT NULL DEFAULT '[]',
		description TEXT NOT NULL DEFAULT '',
		slowdown DOUBLE PRECISION DEFAULT NULL,
		context_window ` + sqlx.TypeInt64 + ` DEFAULT NULL,
		max_output_tokens ` + sqlx.TypeInt64 + ` DEFAULT NULL,
		timeout_seconds INTEGER DEFAULT NULL,
		response_header_timeout_seconds INTEGER DEFAULT NULL,
		reasoning_effort TEXT NOT NULL DEFAULT '',
		params TEXT NOT NULL DEFAULT '',
		default_params TEXT NOT NULL DEFAULT '',
		enabled ` + sqlx.TypeBool + ` NOT NULL DEFAULT TRUE,
		created_at ` + sqlx.TypeInt64 + ` NOT NULL,
		updated_at ` + sqlx.TypeInt64 + ` NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_virtual_models_provider_name ON virtual_models(provider_name)`,
	`CREATE INDEX IF NOT EXISTS idx_virtual_models_model ON virtual_models(model)`,
	`CREATE INDEX IF NOT EXISTS idx_virtual_models_enabled ON virtual_models(enabled)`,
	`CREATE INDEX IF NOT EXISTS idx_virtual_models_updated_at ON virtual_models(updated_at DESC)`,
}

// virtualModelMigrations backfill columns added after the table's first release.
var virtualModelMigrations = []string{
	"ALTER TABLE virtual_models ADD COLUMN session_affinity TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE virtual_models ADD COLUMN slowdown DOUBLE PRECISION DEFAULT NULL",
	"ALTER TABLE virtual_models ADD COLUMN failover TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE virtual_models ADD COLUMN strategy_plugin TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE virtual_models ADD COLUMN strategy_config TEXT NOT NULL DEFAULT '{}'",
	"ALTER TABLE virtual_models ADD COLUMN context_window " + sqlx.TypeInt64 + " DEFAULT NULL",
	"ALTER TABLE virtual_models ADD COLUMN max_output_tokens " + sqlx.TypeInt64 + " DEFAULT NULL",
	"ALTER TABLE virtual_models ADD COLUMN reasoning_effort TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE virtual_models ADD COLUMN params TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE virtual_models ADD COLUMN default_params TEXT NOT NULL DEFAULT ''",
	"ALTER TABLE virtual_models ADD COLUMN timeout_seconds INTEGER DEFAULT NULL",
	"ALTER TABLE virtual_models ADD COLUMN response_header_timeout_seconds INTEGER DEFAULT NULL",
}

const selectVirtualModelColumns = `
	SELECT source, targets, strategy, strategy_plugin, strategy_config, session_affinity, failover, provider_name, model, user_paths,
		description, slowdown, context_window, max_output_tokens, timeout_seconds, response_header_timeout_seconds, reasoning_effort, params, default_params, enabled, created_at, updated_at
	FROM virtual_models
`

const upsertVirtualModelSQL = `
	INSERT INTO virtual_models (
		source, targets, strategy, strategy_plugin, strategy_config, session_affinity, failover, provider_name, model, user_paths, description, slowdown, context_window, max_output_tokens, timeout_seconds, response_header_timeout_seconds, reasoning_effort, params, default_params, enabled, created_at, updated_at
	)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(source) DO UPDATE SET
		targets = excluded.targets,
		strategy = excluded.strategy,
		strategy_plugin = excluded.strategy_plugin,
		strategy_config = excluded.strategy_config,
		session_affinity = excluded.session_affinity,
		failover = excluded.failover,
		provider_name = excluded.provider_name,
		model = excluded.model,
		user_paths = excluded.user_paths,
		description = excluded.description,
		slowdown = excluded.slowdown,
		context_window = excluded.context_window,
		max_output_tokens = excluded.max_output_tokens,
		timeout_seconds = excluded.timeout_seconds,
		response_header_timeout_seconds = excluded.response_header_timeout_seconds,
		reasoning_effort = excluded.reasoning_effort,
		params = excluded.params,
		default_params = excluded.default_params,
		enabled = excluded.enabled,
		updated_at = excluded.updated_at
`

// NewSQLStore creates the virtual_models table and indexes if needed.
func NewSQLStore(ctx context.Context, db sqlx.DB) (*SQLStore, error) {
	if db == nil {
		return nil, fmt.Errorf("database connection is required")
	}
	if err := db.Schema(ctx, sqlSchema...); err != nil {
		return nil, fmt.Errorf("failed to create virtual_models table: %w", err)
	}
	if err := sqlx.AddColumns(ctx, db, virtualModelMigrations...); err != nil {
		return nil, err
	}
	return &SQLStore{db: db}, nil
}

func (s *SQLStore) List(ctx context.Context) ([]VirtualModel, error) {
	rows, err := s.db.Query(ctx, selectVirtualModelColumns+`ORDER BY source ASC`)
	if err != nil {
		return nil, fmt.Errorf("list virtual models: %w", err)
	}
	defer rows.Close()

	result := make([]VirtualModel, 0)
	for rows.Next() {
		vm, err := scanSQLVirtualModel(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, vm)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate virtual models: %w", err)
	}
	return result, nil
}

func (s *SQLStore) Get(ctx context.Context, source string) (*VirtualModel, error) {
	row := s.db.QueryRow(ctx, selectVirtualModelColumns+`WHERE source = ?`, strings.TrimSpace(source))
	vm, err := scanSQLVirtualModel(row)
	if err != nil {
		if errors.Is(err, sqlx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &vm, nil
}

func (s *SQLStore) Upsert(ctx context.Context, vm VirtualModel) error {
	args, err := virtualModelUpsertArgs(vm)
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, upsertVirtualModelSQL, args...); err != nil {
		return fmt.Errorf("upsert virtual model: %w", err)
	}
	return nil
}

func (s *SQLStore) Delete(ctx context.Context, source string) error {
	affected, err := s.db.Exec(ctx,
		`DELETE FROM virtual_models WHERE source = ?`, strings.TrimSpace(source))
	if err != nil {
		return fmt.Errorf("delete virtual model: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *SQLStore) Close() error {
	return nil
}

func virtualModelUpsertArgs(vm VirtualModel) ([]any, error) {
	stampUpsert(&vm)
	targetsJSON, err := encodeTargets(vm.Targets)
	if err != nil {
		return nil, err
	}
	configJSON, err := encodeStrategyConfig(vm.StrategyConfig)
	if err != nil {
		return nil, err
	}
	paramsJSON, err := encodeParams("params", vm.Params)
	if err != nil {
		return nil, err
	}
	defaultParamsJSON, err := encodeParams("default_params", vm.DefaultParams)
	if err != nil {
		return nil, err
	}
	return []any{
		strings.TrimSpace(vm.Source),
		targetsJSON,
		vm.Strategy,
		vm.StrategyPlugin,
		configJSON,
		encodeTriStateBool(vm.SessionAffinity),
		encodeTriStateBool(vm.Failover),
		vm.ProviderName,
		vm.Model,
		sqlutil.JSONStrings(vm.UserPaths),
		vm.Description,
		vm.Slowdown,
		vm.ContextWindow,
		vm.MaxOutputTokens,
		vm.Timeout,
		vm.ResponseHeaderTimeout,
		vm.ReasoningEffort,
		paramsJSON,
		defaultParamsJSON,
		vm.Enabled,
		vm.CreatedAt.Unix(),
		vm.UpdatedAt.Unix(),
	}, nil
}

func scanSQLVirtualModel(scanner sqlx.Row) (VirtualModel, error) {
	var vm VirtualModel
	var targets, userPaths, strategyConfig, params, defaultParams []byte
	var sessionAffinity, failover string
	var contextWindow, maxOutputTokens *int64
	var createdAt, updatedAt int64
	if err := scanner.Scan(
		&vm.Source,
		&targets,
		&vm.Strategy,
		&vm.StrategyPlugin,
		&strategyConfig,
		&sessionAffinity,
		&failover,
		&vm.ProviderName,
		&vm.Model,
		&userPaths,
		&vm.Description,
		&vm.Slowdown,
		&contextWindow,
		&maxOutputTokens,
		&vm.Timeout,
		&vm.ResponseHeaderTimeout,
		&vm.ReasoningEffort,
		&params,
		&defaultParams,
		&vm.Enabled,
		&createdAt,
		&updatedAt,
	); err != nil {
		return VirtualModel{}, err
	}
	var err error
	if vm.Targets, err = decodeTargets(targets); err != nil {
		return VirtualModel{}, err
	}
	if vm.UserPaths, err = sqlutil.DecodeJSONStrings(userPaths); err != nil {
		return VirtualModel{}, fmt.Errorf("decode user_paths: %w", err)
	}
	if vm.StrategyConfig, err = decodeStrategyConfig(strategyConfig); err != nil {
		return VirtualModel{}, err
	}
	if vm.Params, err = decodeParams("params", params); err != nil {
		return VirtualModel{}, err
	}
	if vm.DefaultParams, err = decodeParams("default_params", defaultParams); err != nil {
		return VirtualModel{}, err
	}
	vm.SessionAffinity = decodeTriStateBool(sessionAffinity)
	vm.Failover = decodeTriStateBool(failover)
	vm.ContextWindow = intFromNullable(contextWindow)
	vm.MaxOutputTokens = intFromNullable(maxOutputTokens)
	vm.CreatedAt = sqlutil.TimeFromUnix(createdAt)
	vm.UpdatedAt = sqlutil.TimeFromUnix(updatedAt)
	return vm, nil
}

// encodeTriStateBool stores a *bool as "", "true", or "false" so the unset
// (default) state survives a roundtrip on both SQL engines.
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

// intFromNullable converts a nullable integer column to the *int the model
// uses; NULL stays nil.
func intFromNullable(value *int64) *int {
	if value == nil {
		return nil
	}
	converted := int(*value)
	return &converted
}
