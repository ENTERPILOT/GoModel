package usage

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/enterpilot/gomodel/internal/storage/sqlutil"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
)

const defaultRecalculationBatchSize = 500

// RecalculatePricing updates matching usage rows with costs computed from the
// supplied pricing resolver. Rows are read in id order, one batch at a time,
// and each batch commits in its own transaction: one transaction for the
// whole run would hold SQLite's only connection, and PostgreSQL's row locks,
// until the last row. A run that fails keeps the batches it committed.
func (s *SQLStore) RecalculatePricing(ctx context.Context, params RecalculatePricingParams, resolver PricingResolver) (RecalculatePricingResult, error) {
	if err := recalculatePricingUnavailable(resolver); err != nil {
		return RecalculatePricingResult{}, err
	}
	params = normalizedRecalculatePricingParams(params)

	total := RecalculatePricingResult{}
	lastID := ""
	for {
		result := RecalculatePricingResult{}
		err := s.db.InTx(ctx, func(q sqlx.Querier) error {
			entries, err := s.recalculationEntries(ctx, q, params, lastID)
			if err != nil {
				return err
			}
			if len(entries) == 0 {
				return nil
			}
			for _, entry := range entries {
				update := recalculateEntryCosts(entry, resolver)
				if _, err := q.Exec(ctx, `
					UPDATE usage
					SET input_cost = ?, output_cost = ?, total_cost = ?, rewrite_cost_saved = ?, routing_cost_saved = ?, billed_cost = CASE WHEN ? THEN billed_cost ELSE ? END, cost_source = ?, costs_calculation_caveat = ?
					WHERE id = ?
				`,
					nullableFloat(update.InputCost),
					nullableFloat(update.OutputCost),
					nullableFloat(update.TotalCost),
					nullableFloat(update.RewriteCostSaved),
					nullableFloat(update.RoutingCostSaved),
					update.KeepBilledCost,
					nullableFloat(update.BilledCost),
					update.CostSource,
					update.Caveat,
					update.ID,
				); err != nil {
					return fmt.Errorf("update usage cost %s: %w", update.ID, err)
				}
				updateRecalculatePricingResult(&result, update)
			}
			lastID = entries[len(entries)-1].ID
			return nil
		})
		if err != nil {
			return RecalculatePricingResult{}, fmt.Errorf("recalculate usage pricing after %d committed rows: %w", total.Matched, err)
		}
		if result.Matched == 0 {
			return finalizeRecalculatePricingResult(total), nil
		}
		addRecalculatePricingResult(&total, result)
	}
}

func (s *SQLStore) recalculationEntries(ctx context.Context, q sqlx.Querier, params RecalculatePricingParams, lastID string) ([]recalculationEntry, error) {
	conditions, args, err := s.dialect.usageConditions(params.UsageQueryParams)
	if err != nil {
		return nil, err
	}
	if lastID != "" {
		conditions = append(conditions, "id > ?")
		args = append(args, lastID)
	}
	batchSize := s.recalculationBatchSize
	if batchSize <= 0 {
		batchSize = defaultRecalculationBatchSize
	}
	args = append(args, batchSize)

	rows, err := q.Query(ctx, `
		SELECT id, timestamp, model, provider, provider_name, endpoint, input_tokens, output_tokens, total_tokens, rewrite_tokens_saved, COALESCE(routing_baseline_model, ''), raw_data, COALESCE(costs_calculation_caveat, ''), COALESCE(cache_type, ''), markup_percent, billable
		FROM usage`+sqlutil.BuildWhereClause(conditions)+`
		ORDER BY id
		LIMIT ?`+s.dialect.lockRows, args...)
	if err != nil {
		return nil, fmt.Errorf("query usage costs for recalculation: %w", err)
	}
	defer rows.Close()

	entries := make([]recalculationEntry, 0)
	for rows.Next() {
		entry := recalculationEntry{Billing: params.Billing}
		var timestamp usageTimestamp
		var providerName, rawData *string
		var billable bool
		if err := rows.Scan(
			&entry.ID,
			&timestamp,
			&entry.Model,
			&entry.Provider,
			&providerName,
			&entry.Endpoint,
			&entry.InputTokens,
			&entry.OutputTokens,
			&entry.TotalTokens,
			&entry.RewriteTokensSaved,
			&entry.RoutingBaselineModel,
			&rawData,
			&entry.Caveat,
			&entry.CacheType,
			&entry.MarkupPercent,
			&billable,
		); err != nil {
			return nil, fmt.Errorf("scan usage cost row: %w", err)
		}
		entry.NonBillable = !billable
		if timestamp.Valid {
			entry.Timestamp = timestamp.Time
		} else {
			slog.Warn("failed to parse usage timestamp for pricing recalculation; using base rates", "id", entry.ID, "raw_timestamp", timestamp.Raw)
		}
		if providerName != nil {
			entry.ProviderName = *providerName
		}
		if rawData != nil {
			entry.RawData = rawDataFromJSON(*rawData, entry.ID)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage costs for recalculation: %w", err)
	}
	return entries, nil
}
