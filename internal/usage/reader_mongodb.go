package usage

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// MongoDBReader implements UsageReader for MongoDB.
type MongoDBReader struct {
	collection *mongo.Collection
}

type mongoUsageLogRow struct {
	ID                     string         `bson:"_id"`
	RequestID              string         `bson:"request_id"`
	ProviderID             string         `bson:"provider_id"`
	Timestamp              time.Time      `bson:"timestamp"`
	Model                  string         `bson:"model"`
	Provider               string         `bson:"provider"`
	ProviderName           string         `bson:"provider_name"`
	Endpoint               string         `bson:"endpoint"`
	UserPath               string         `bson:"user_path"`
	SessionID              string         `bson:"session_id"`
	AuthKeyID              string         `bson:"auth_key_id"`
	CacheType              string         `bson:"cache_type"`
	Labels                 []string       `bson:"labels"`
	InputTokens            int            `bson:"input_tokens"`
	OutputTokens           int            `bson:"output_tokens"`
	TotalTokens            int            `bson:"total_tokens"`
	InputCost              *float64       `bson:"input_cost"`
	OutputCost             *float64       `bson:"output_cost"`
	TotalCost              *float64       `bson:"total_cost"`
	CostSource             string         `bson:"cost_source"`
	MarkupPercent          *float64       `bson:"markup_percent"`
	MarkupSelector         string         `bson:"markup_selector"`
	BilledCost             *float64       `bson:"billed_cost"`
	Billable               *bool          `bson:"billable"`
	RawData                map[string]any `bson:"raw_data"`
	CostsCalculationCaveat string         `bson:"costs_calculation_caveat"`
	RewriteTokensSaved     int64          `bson:"rewrite_tokens_saved"`
	RewriteCostSaved       *float64       `bson:"rewrite_cost_saved"`
	RoutingBaselineModel   string         `bson:"routing_baseline_model"`
	RoutingCostSaved       *float64       `bson:"routing_cost_saved"`
}

// mongoSessionUsageRow is the decoded shape produced by the session grouping pipeline.
type mongoSessionUsageRow struct {
	ID struct {
		SessionID string `bson:"session_id"`
		UserPath  string `bson:"user_path"`
	} `bson:"_id"`
	Requests         int     `bson:"requests"`
	InputTokens      int64   `bson:"input_tokens"`
	OutputTokens     int64   `bson:"output_tokens"`
	TotalTokens      int64   `bson:"total_tokens"`
	InputCost        float64 `bson:"input_cost"`
	OutputCost       float64 `bson:"output_cost"`
	TotalCost        float64 `bson:"total_cost"`
	HasInputCost     int     `bson:"has_input_cost"`
	HasOutputCost    int     `bson:"has_output_cost"`
	HasTotalCost     int     `bson:"has_total_cost"`
	BilledCost       float64 `bson:"billed_cost"`
	HasBilledCost    int     `bson:"has_billed_cost"`
	ProviderRequests int     `bson:"provider_requests"`
}

func (row mongoUsageLogRow) toUsageLogEntry() UsageLogEntry {
	return UsageLogEntry{
		ID:                     row.ID,
		RequestID:              row.RequestID,
		ProviderID:             row.ProviderID,
		Timestamp:              row.Timestamp,
		Model:                  row.Model,
		Provider:               row.Provider,
		ProviderName:           displayUsageProviderName(row.ProviderName, row.Provider),
		Endpoint:               row.Endpoint,
		UserPath:               row.UserPath,
		SessionID:              row.SessionID,
		AuthKeyID:              row.AuthKeyID,
		CacheType:              normalizeCacheType(row.CacheType),
		Labels:                 row.Labels,
		InputTokens:            row.InputTokens,
		OutputTokens:           row.OutputTokens,
		TotalTokens:            row.TotalTokens,
		InputCost:              row.InputCost,
		OutputCost:             row.OutputCost,
		TotalCost:              row.TotalCost,
		CostSource:             row.CostSource,
		MarkupPercent:          row.MarkupPercent,
		MarkupSelector:         row.MarkupSelector,
		BilledCost:             row.BilledCost,
		Billable:               nonBillableFlag(row.Billable),
		RawData:                row.RawData,
		CostsCalculationCaveat: row.CostsCalculationCaveat,
		RewriteTokensSaved:     row.RewriteTokensSaved,
		RewriteCostSaved:       row.RewriteCostSaved,
		RoutingBaselineModel:   row.RoutingBaselineModel,
		RoutingCostSaved:       row.RoutingCostSaved,
	}
}

// NewMongoDBReader creates a new MongoDB usage reader.
// mongoCostSum sums a nullable cost field, treating missing values as zero.
func mongoCostSum(field string) bson.D {
	return bson.D{{Key: "$sum", Value: bson.D{{Key: "$ifNull", Value: bson.A{field, 0}}}}}
}

// mongoCostPresenceCount counts documents where a nullable cost field is set,
// so decoders can distinguish an all-null aggregate from a zero total.
func mongoCostPresenceCount(field string) bson.D {
	return bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{bson.D{{Key: "$gt", Value: bson.A{field, nil}}}, 1, 0}}}}}
}

// costPtr exposes an aggregated cost only when at least one document carried
// that cost, mirroring the nullable columns of the SQL backends.
func costPtr(present int, value float64) *float64 {
	if present > 0 {
		return &value
	}
	return nil
}

// mongoProviderUsageCondition identifies rows that reached a provider.
func mongoProviderUsageCondition() bson.D {
	return bson.D{{Key: "$and", Value: bson.A{
		bson.D{{Key: "$ne", Value: bson.A{"$cache_type", CacheTypeExact}}},
		bson.D{{Key: "$ne", Value: bson.A{"$cache_type", CacheTypeSemantic}}},
	}}}
}

// mongoProviderCostSum builds a conditional provider-spend accumulator.
func mongoProviderCostSum(field string) bson.D {
	return bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{
		mongoProviderUsageCondition(),
		bson.D{{Key: "$ifNull", Value: bson.A{field, 0}}},
		0,
	}}}}}
}

// mongoProviderCostPresenceCount counts priced provider rows for one cost field.
func mongoProviderCostPresenceCount(field string) bson.D {
	presentProviderCost := bson.D{{Key: "$and", Value: bson.A{
		mongoProviderUsageCondition(),
		bson.D{{Key: "$gt", Value: bson.A{field, nil}}},
	}}}
	return bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{presentProviderCost, 1, 0}}}}}
}

// sessionCostPtr distinguishes cache-only zero spend from unknown provider pricing.
func sessionCostPtr(providerRequests, present int, value float64) *float64 {
	if providerRequests == 0 {
		return new(float64)
	}
	return costPtr(present, value)
}

func NewMongoDBReader(database *mongo.Database) (*MongoDBReader, error) {
	if database == nil {
		return nil, fmt.Errorf("database is required")
	}
	return &MongoDBReader{collection: database.Collection("usage")}, nil
}

// GetSummary returns aggregated usage statistics for the given query parameters.
func (r *MongoDBReader) GetSummary(ctx context.Context, params UsageQueryParams) (*UsageSummary, error) {
	pipeline := bson.A{}
	matchFilters, err := mongoUsageMatchFilters(params)
	if err != nil {
		return nil, err
	}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}

	pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.D{
		{Key: "_id", Value: nil},
		{Key: "total_requests", Value: bson.D{{Key: "$sum", Value: 1}}},
		{Key: "total_input", Value: bson.D{{Key: "$sum", Value: "$input_tokens"}}},
		{Key: "total_output", Value: bson.D{{Key: "$sum", Value: "$output_tokens"}}},
		{Key: "total_tokens", Value: bson.D{{Key: "$sum", Value: "$total_tokens"}}},
		{Key: "total_input_cost", Value: mongoCostSum("$input_cost")},
		{Key: "total_output_cost", Value: mongoCostSum("$output_cost")},
		{Key: "total_cost", Value: mongoCostSum("$total_cost")},
		{Key: "has_input_cost", Value: mongoCostPresenceCount("$input_cost")},
		{Key: "has_output_cost", Value: mongoCostPresenceCount("$output_cost")},
		{Key: "has_total_cost", Value: mongoCostPresenceCount("$total_cost")},
		{Key: "billed_cost", Value: mongoCostSum("$billed_cost")},
		{Key: "has_billed_cost", Value: mongoCostPresenceCount("$billed_cost")},
		{Key: "rewrite_tokens_saved", Value: bson.D{{Key: "$sum", Value: "$rewrite_tokens_saved"}}},
		{Key: "rewrite_cost_saved", Value: mongoCostSum("$rewrite_cost_saved")},
		{Key: "has_rewrite_cost_saved", Value: mongoCostPresenceCount("$rewrite_cost_saved")},
		{Key: "routing_cost_saved", Value: mongoCostSum("$routing_cost_saved")},
		{Key: "has_routing_cost_saved", Value: mongoCostPresenceCount("$routing_cost_saved")},
	}}})

	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate usage summary: %w", err)
	}
	defer cursor.Close(ctx)

	summary := &UsageSummary{}
	if cursor.Next(ctx) {
		var result struct {
			TotalRequests   int     `bson:"total_requests"`
			TotalInput      int64   `bson:"total_input"`
			TotalOutput     int64   `bson:"total_output"`
			TotalTokens     int64   `bson:"total_tokens"`
			TotalInputCost  float64 `bson:"total_input_cost"`
			TotalOutputCost float64 `bson:"total_output_cost"`
			TotalCost       float64 `bson:"total_cost"`
			HasInputCost    int     `bson:"has_input_cost"`
			HasOutputCost   int     `bson:"has_output_cost"`
			HasTotalCost    int     `bson:"has_total_cost"`
			BilledCost      float64 `bson:"billed_cost"`
			HasBilledCost   int     `bson:"has_billed_cost"`

			RewriteTokensSaved  int64   `bson:"rewrite_tokens_saved"`
			RewriteCostSaved    float64 `bson:"rewrite_cost_saved"`
			HasRewriteCostSaved int     `bson:"has_rewrite_cost_saved"`
			RoutingCostSaved    float64 `bson:"routing_cost_saved"`
			HasRoutingCostSaved int     `bson:"has_routing_cost_saved"`
		}
		if err := cursor.Decode(&result); err != nil {
			return nil, fmt.Errorf("failed to decode usage summary: %w", err)
		}
		summary.TotalRequests = result.TotalRequests
		summary.TotalInput = result.TotalInput
		summary.TotalOutput = result.TotalOutput
		summary.TotalTokens = result.TotalTokens
		summary.TotalInputCost = costPtr(result.HasInputCost, result.TotalInputCost)
		summary.TotalOutputCost = costPtr(result.HasOutputCost, result.TotalOutputCost)
		summary.TotalCost = costPtr(result.HasTotalCost, result.TotalCost)
		summary.TotalBilledCost = costPtr(result.HasBilledCost, result.BilledCost)
		summary.RewriteTokensSaved = result.RewriteTokensSaved
		summary.RewriteCostSaved = costPtr(result.HasRewriteCostSaved, result.RewriteCostSaved)
		summary.RoutingCostSaved = costPtr(result.HasRoutingCostSaved, result.RoutingCostSaved)
	}

	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating usage summary cursor: %w", err)
	}

	if mode := billedCacheHitsMode(params.CacheMode); mode != "" {
		hits, err := r.billedCost(ctx, params, mode)
		if err != nil {
			return nil, err
		}
		summary.TotalBilledCost = addCost(summary.TotalBilledCost, hits)
	}

	if err := r.accumulateInputSegments(ctx, matchFilters, summary); err != nil {
		return nil, err
	}

	return summary, nil
}

// billedCost sums billed_cost over the documents params matches in cacheMode.
func (r *MongoDBReader) billedCost(ctx context.Context, params UsageQueryParams, cacheMode string) (*float64, error) {
	params.CacheMode = cacheMode
	matchFilters, err := mongoUsageMatchFilters(params)
	if err != nil {
		return nil, err
	}
	pipeline := bson.A{}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}
	pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.D{
		{Key: "_id", Value: nil},
		{Key: "billed_cost", Value: mongoCostSum("$billed_cost")},
		{Key: "has_billed_cost", Value: mongoCostPresenceCount("$billed_cost")},
	}}})
	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate usage billed cost: %w", err)
	}
	defer cursor.Close(ctx)
	var result struct {
		BilledCost    float64 `bson:"billed_cost"`
		HasBilledCost int     `bson:"has_billed_cost"`
	}
	if cursor.Next(ctx) {
		if err := cursor.Decode(&result); err != nil {
			return nil, fmt.Errorf("failed to decode usage billed cost: %w", err)
		}
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating usage billed cost cursor: %w", err)
	}
	return costPtr(result.HasBilledCost, result.BilledCost), nil
}

// accumulateInputSegments streams the matched documents and folds each row's
// provider prompt-cache split into the summary, reusing EntryInputSegments. The
// $group aggregate above cannot return per-document raw_data, so this is a
// second pass over the same filter projecting only the needed fields. This is
// the dashboard summary path, not a request hot path.
func (r *MongoDBReader) accumulateInputSegments(ctx context.Context, matchFilters bson.D, summary *UsageSummary) error {
	projection := bson.D{
		{Key: "input_tokens", Value: 1},
		{Key: "provider", Value: 1},
		{Key: "raw_data", Value: 1},
	}
	cursor, err := r.collection.Find(ctx, matchFilters, options.Find().SetProjection(projection))
	if err != nil {
		return fmt.Errorf("failed to query usage input segments: %w", err)
	}
	defer cursor.Close(ctx)

	for cursor.Next(ctx) {
		var row struct {
			InputTokens int            `bson:"input_tokens"`
			Provider    string         `bson:"provider"`
			RawData     map[string]any `bson:"raw_data"`
		}
		if err := cursor.Decode(&row); err != nil {
			return fmt.Errorf("failed to decode usage input segment row: %w", err)
		}
		summary.addInputSegments(row.InputTokens, row.Provider, row.RawData)
	}
	if err := cursor.Err(); err != nil {
		return fmt.Errorf("error iterating usage input segment cursor: %w", err)
	}
	return nil
}

// GetUsageByModel returns token and cost totals grouped by model and provider.
func (r *MongoDBReader) GetUsageByModel(ctx context.Context, params UsageQueryParams) ([]ModelUsage, error) {
	pipeline := bson.A{}
	matchFilters, err := mongoUsageMatchFilters(params)
	if err != nil {
		return nil, err
	}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}

	providerNameExpr := mongoUsageGroupedProviderNameExpr()
	pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.D{
		{Key: "_id", Value: bson.D{
			{Key: "model", Value: "$model"},
			{Key: "provider", Value: "$provider"},
			{Key: "provider_name", Value: providerNameExpr},
		}},
		{Key: "input_tokens", Value: bson.D{{Key: "$sum", Value: "$input_tokens"}}},
		{Key: "output_tokens", Value: bson.D{{Key: "$sum", Value: "$output_tokens"}}},
		{Key: "input_cost", Value: mongoCostSum("$input_cost")},
		{Key: "output_cost", Value: mongoCostSum("$output_cost")},
		{Key: "total_cost", Value: mongoCostSum("$total_cost")},
		{Key: "has_input_cost", Value: mongoCostPresenceCount("$input_cost")},
		{Key: "has_output_cost", Value: mongoCostPresenceCount("$output_cost")},
		{Key: "has_total_cost", Value: mongoCostPresenceCount("$total_cost")},
		{Key: "billed_cost", Value: mongoCostSum("$billed_cost")},
		{Key: "has_billed_cost", Value: mongoCostPresenceCount("$billed_cost")},
	}}})

	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate usage by model: %w", err)
	}
	defer cursor.Close(ctx)

	result := make([]ModelUsage, 0)
	for cursor.Next(ctx) {
		var row struct {
			ID struct {
				Model        string `bson:"model"`
				Provider     string `bson:"provider"`
				ProviderName string `bson:"provider_name"`
			} `bson:"_id"`
			InputTokens   int64   `bson:"input_tokens"`
			OutputTokens  int64   `bson:"output_tokens"`
			InputCost     float64 `bson:"input_cost"`
			OutputCost    float64 `bson:"output_cost"`
			TotalCost     float64 `bson:"total_cost"`
			HasInputCost  int     `bson:"has_input_cost"`
			HasOutputCost int     `bson:"has_output_cost"`
			HasTotalCost  int     `bson:"has_total_cost"`
			BilledCost    float64 `bson:"billed_cost"`
			HasBilledCost int     `bson:"has_billed_cost"`
		}
		if err := cursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("failed to decode usage by model row: %w", err)
		}
		m := ModelUsage{
			Model:        row.ID.Model,
			Provider:     row.ID.Provider,
			ProviderName: displayUsageProviderName(row.ID.ProviderName, row.ID.Provider),
			InputTokens:  row.InputTokens,
			OutputTokens: row.OutputTokens,

			InputCost:  costPtr(row.HasInputCost, row.InputCost),
			OutputCost: costPtr(row.HasOutputCost, row.OutputCost),
			TotalCost:  costPtr(row.HasTotalCost, row.TotalCost),
			BilledCost: costPtr(row.HasBilledCost, row.BilledCost)}
		result = append(result, m)
	}

	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating usage by model cursor: %w", err)
	}

	stats, err := r.usageCacheStats(ctx, params, false, modelGroupKeys)
	if err != nil {
		return nil, err
	}
	result = applyModelCacheStats(result, stats)

	return result, nil
}

// usageCacheStats runs the second streaming pass behind the chart aggregates
// and folds cache figures per group. For uncached-mode requests (the
// default) it streams with cache mode "all" so local-cache rows are counted
// even though the aggregates exclude them.
func (r *MongoDBReader) usageCacheStats(ctx context.Context, params UsageQueryParams, canonicalUserPath bool, keysFor groupKeysFunc) (map[string]*GroupCacheStats, error) {
	// The cache fields describe uncached-mode aggregates: for cached/all
	// modes the local tokens are already inside the aggregate sums (and the
	// provider split would not partition them), so the pass is skipped and
	// the fields stay zero.
	if normalizeCacheMode(params.CacheMode) != CacheModeUncached {
		return nil, nil
	}
	pipeline, err := mongoUsageCacheStatsPipeline(params, canonicalUserPath)
	if err != nil {
		return nil, err
	}

	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate usage cache stats: %w", err)
	}
	defer cursor.Close(ctx)

	out := map[string]*GroupCacheStats{}
	for cursor.Next(ctx) {
		var row struct {
			Model        string         `bson:"model"`
			Provider     string         `bson:"provider"`
			ProviderName string         `bson:"provider_name"`
			UserPath     string         `bson:"user_path"`
			Endpoint     string         `bson:"endpoint"`
			Labels       []string       `bson:"labels"`
			CacheType    string         `bson:"cache_type"`
			InputTokens  int            `bson:"input_tokens"`
			OutputTokens int            `bson:"output_tokens"`
			BilledCost   *float64       `bson:"billed_cost"`
			RawData      map[string]any `bson:"raw_data"`
			Timestamp    time.Time      `bson:"timestamp"`
		}
		if err := cursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("failed to decode usage cache stat row: %w", err)
		}
		accumulateGroupCacheStats(out, keysFor, usageCacheStatRow(row))
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating usage cache stat cursor: %w", err)
	}
	return out, nil
}

// mongoCanonicalUserPathField is the synthetic field holding the canonical
// (trimmed, root-normalized) user path the user-path aggregate groups by.
const mongoCanonicalUserPathField = "_gomodel_user_path"

// mongoCanonicalUserPathAddFieldsStage materializes the canonical user path
// mongoCanonicalUserPathAddFieldsStage creates a MongoDB aggregation stage that adds the canonical user path to each document.
func mongoCanonicalUserPathAddFieldsStage() bson.D {
	return bson.D{{Key: "$addFields", Value: bson.D{
		{Key: mongoCanonicalUserPathField, Value: mongoUsageGroupedUserPathExpr()},
	}}}
}

// mongoCanonicalUserPathMatchStage narrows to the user-path filters of
// params, matched on the canonical user-path field. It returns nil when no
// user-path filter is set.
func mongoCanonicalUserPathMatchStage(params UsageQueryParams) (bson.D, error) {
	condition, err := mongoUserPathCondition(params)
	if err != nil || len(condition) == 0 {
		return nil, err
	}
	return bson.D{{Key: "$match", Value: bson.D{{Key: mongoCanonicalUserPathField, Value: condition}}}}, nil
}

// mongoUserPathCondition builds the field condition for the user-path scope
// ($regex) and the any-of subtree list ($in of regexes), or nil when neither
// is set.
func mongoUserPathCondition(params UsageQueryParams) (bson.D, error) {
	scope, paths, err := usageUserPathFilters(params)
	if err != nil {
		return nil, err
	}
	condition := bson.D{}
	if scope != "" {
		condition = append(condition, bson.E{Key: "$regex", Value: usageUserPathSubtreeRegex(scope)})
	}
	if len(paths) > 0 {
		patterns := make(bson.A, 0, len(paths))
		for _, path := range paths {
			patterns = append(patterns, bson.Regex{Pattern: usageUserPathSubtreeRegex(path)})
		}
		condition = append(condition, bson.E{Key: "$in", Value: patterns})
	}
	if len(condition) == 0 {
		return nil, nil
	}
	return condition, nil
}

// mongoUsageCacheStatsPipeline builds the fold's aggregation pipeline. The
// fold must select the same row set as the aggregate it decorates:
// GetUsageByUserPath filters against the canonical path expression it groups
// by, so with canonicalUserPath the user-path filter moves onto the
// materialized canonical field; the model/label aggregates filter the raw
// field, and so do their folds. Cache mode is always widened to "all" so
// mongoUsageCacheStatsPipeline builds a MongoDB aggregation pipeline for cache statistics,
// including local-cache rows and optionally filtering by canonical user path. It returns an
// error if the usage filters or user path cannot be normalized.
func mongoUsageCacheStatsPipeline(params UsageQueryParams, canonicalUserPath bool) (bson.A, error) {
	params.CacheMode = CacheModeAll
	matchParams := params
	if canonicalUserPath {
		matchParams = withoutUserPathFilters(params)
	}
	matchFilters, err := mongoUsageMatchFilters(matchParams)
	if err != nil {
		return nil, err
	}
	pipeline := bson.A{}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}
	if canonicalUserPath {
		matchStage, err := mongoCanonicalUserPathMatchStage(params)
		if err != nil {
			return nil, err
		}
		if matchStage != nil {
			pipeline = append(pipeline, mongoCanonicalUserPathAddFieldsStage(), matchStage)
		}
	}
	pipeline = append(pipeline, bson.D{{Key: "$project", Value: bson.D{
		{Key: "model", Value: 1},
		{Key: "provider", Value: 1},
		{Key: "provider_name", Value: 1},
		{Key: "user_path", Value: 1},
		{Key: "endpoint", Value: 1},
		{Key: "labels", Value: 1},
		{Key: "cache_type", Value: 1},
		{Key: "input_tokens", Value: 1},
		{Key: "output_tokens", Value: 1},
		{Key: "billed_cost", Value: 1},
		{Key: "raw_data", Value: 1},
		{Key: "timestamp", Value: 1},
	}}})
	return pipeline, nil
}

// GetUsageByUserPath returns token and cost totals grouped by tracked user path.
func (r *MongoDBReader) GetUsageByUserPath(ctx context.Context, params UsageQueryParams) ([]UserPathUsage, error) {
	pipeline := bson.A{}
	matchFilters, err := mongoUsageMatchFilters(withoutUserPathFilters(params))
	if err != nil {
		return nil, err
	}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}

	pipeline = append(pipeline, mongoCanonicalUserPathAddFieldsStage())

	matchStage, err := mongoCanonicalUserPathMatchStage(params)
	if err != nil {
		return nil, err
	}
	if matchStage != nil {
		pipeline = append(pipeline, matchStage)
	}

	pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.D{
		{Key: "_id", Value: "$" + mongoCanonicalUserPathField},
		{Key: "input_tokens", Value: bson.D{{Key: "$sum", Value: "$input_tokens"}}},
		{Key: "output_tokens", Value: bson.D{{Key: "$sum", Value: "$output_tokens"}}},
		{Key: "total_tokens", Value: bson.D{{Key: "$sum", Value: "$total_tokens"}}},
		{Key: "input_cost", Value: mongoCostSum("$input_cost")},
		{Key: "output_cost", Value: mongoCostSum("$output_cost")},
		{Key: "total_cost", Value: mongoCostSum("$total_cost")},
		{Key: "has_input_cost", Value: mongoCostPresenceCount("$input_cost")},
		{Key: "has_output_cost", Value: mongoCostPresenceCount("$output_cost")},
		{Key: "has_total_cost", Value: mongoCostPresenceCount("$total_cost")},
		{Key: "billed_cost", Value: mongoCostSum("$billed_cost")},
		{Key: "has_billed_cost", Value: mongoCostPresenceCount("$billed_cost")},
	}}})

	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate usage by user path: %w", err)
	}
	defer cursor.Close(ctx)

	result := make([]UserPathUsage, 0)
	for cursor.Next(ctx) {
		var row struct {
			UserPath      string  `bson:"_id"`
			InputTokens   int64   `bson:"input_tokens"`
			OutputTokens  int64   `bson:"output_tokens"`
			TotalTokens   int64   `bson:"total_tokens"`
			InputCost     float64 `bson:"input_cost"`
			OutputCost    float64 `bson:"output_cost"`
			TotalCost     float64 `bson:"total_cost"`
			HasInputCost  int     `bson:"has_input_cost"`
			HasOutputCost int     `bson:"has_output_cost"`
			HasTotalCost  int     `bson:"has_total_cost"`
			BilledCost    float64 `bson:"billed_cost"`
			HasBilledCost int     `bson:"has_billed_cost"`
		}
		if err := cursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("failed to decode usage by user path row: %w", err)
		}
		u := UserPathUsage{
			UserPath:     row.UserPath,
			InputTokens:  row.InputTokens,
			OutputTokens: row.OutputTokens,
			TotalTokens:  row.TotalTokens,
		}
		if u.UserPath == "" {
			u.UserPath = "/"
		}
		u.InputCost = costPtr(row.HasInputCost, row.InputCost)
		u.OutputCost = costPtr(row.HasOutputCost, row.OutputCost)
		u.TotalCost = costPtr(row.HasTotalCost, row.TotalCost)
		u.BilledCost = costPtr(row.HasBilledCost, row.BilledCost)
		result = append(result, u)
	}

	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating usage by user path cursor: %w", err)
	}

	stats, err := r.usageCacheStats(ctx, params, true, userPathGroupKeys)
	if err != nil {
		return nil, err
	}
	result = applyUserPathCacheStats(result, stats)

	return result, nil
}

// mongoGroupedUsageRow decodes a $group document keyed by a string _id with
// the shared per-group token totals and nullable cost aggregates.
type mongoGroupedUsageRow struct {
	Key           string  `bson:"_id"`
	Requests      int     `bson:"requests"`
	InputTokens   int64   `bson:"input_tokens"`
	OutputTokens  int64   `bson:"output_tokens"`
	TotalTokens   int64   `bson:"total_tokens"`
	InputCost     float64 `bson:"input_cost"`
	OutputCost    float64 `bson:"output_cost"`
	TotalCost     float64 `bson:"total_cost"`
	HasInputCost  int     `bson:"has_input_cost"`
	HasOutputCost int     `bson:"has_output_cost"`
	HasTotalCost  int     `bson:"has_total_cost"`
	BilledCost    float64 `bson:"billed_cost"`
	HasBilledCost int     `bson:"has_billed_cost"`
}

// decodeGroupedUsageRows drains an aggregation cursor of grouped usage
// documents, converting each decoded row via build. what names the query in
// error messages.
func decodeGroupedUsageRows[T any](ctx context.Context, cursor *mongo.Cursor, what string, build func(mongoGroupedUsageRow) T) ([]T, error) {
	result := make([]T, 0)
	for cursor.Next(ctx) {
		var row mongoGroupedUsageRow
		if err := cursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("failed to decode %s row: %w", what, err)
		}
		result = append(result, build(row))
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating %s cursor: %w", what, err)
	}
	return result, nil
}

// GetUsageByLabel returns token and cost totals grouped by request label.
// $unwind expands each document's labels array, so a document with several
// labels contributes its totals to each of them; documents without labels are
// dropped by $unwind.
func (r *MongoDBReader) GetUsageByLabel(ctx context.Context, params UsageQueryParams) ([]LabelUsage, error) {
	pipeline := bson.A{}
	matchFilters, err := mongoUsageMatchFilters(params)
	if err != nil {
		return nil, err
	}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}

	pipeline = append(pipeline,
		bson.D{{Key: "$unwind", Value: "$labels"}},
		bson.D{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: "$labels"},
			{Key: "requests", Value: bson.D{{Key: "$sum", Value: 1}}},
			{Key: "input_tokens", Value: bson.D{{Key: "$sum", Value: "$input_tokens"}}},
			{Key: "output_tokens", Value: bson.D{{Key: "$sum", Value: "$output_tokens"}}},
			{Key: "total_tokens", Value: bson.D{{Key: "$sum", Value: "$total_tokens"}}},
			{Key: "input_cost", Value: mongoCostSum("$input_cost")},
			{Key: "output_cost", Value: mongoCostSum("$output_cost")},
			{Key: "total_cost", Value: mongoCostSum("$total_cost")},
			{Key: "has_input_cost", Value: mongoCostPresenceCount("$input_cost")},
			{Key: "has_output_cost", Value: mongoCostPresenceCount("$output_cost")},
			{Key: "has_total_cost", Value: mongoCostPresenceCount("$total_cost")},
			{Key: "billed_cost", Value: mongoCostSum("$billed_cost")},
			{Key: "has_billed_cost", Value: mongoCostPresenceCount("$billed_cost")},
		}}},
		bson.D{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
	)

	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate usage by label: %w", err)
	}
	defer cursor.Close(ctx)

	result, err := decodeGroupedUsageRows(ctx, cursor, "usage by label", func(row mongoGroupedUsageRow) LabelUsage {
		return LabelUsage{
			Label:        row.Key,
			Requests:     row.Requests,
			InputTokens:  row.InputTokens,
			OutputTokens: row.OutputTokens,
			TotalTokens:  row.TotalTokens,
			InputCost:    costPtr(row.HasInputCost, row.InputCost),
			OutputCost:   costPtr(row.HasOutputCost, row.OutputCost),
			TotalCost:    costPtr(row.HasTotalCost, row.TotalCost),
			BilledCost:   costPtr(row.HasBilledCost, row.BilledCost),
		}
	})
	if err != nil {
		return nil, err
	}

	stats, err := r.usageCacheStats(ctx, params, false, labelGroupKeys)
	if err != nil {
		return nil, err
	}
	result = applyLabelCacheStats(result, stats)

	return result, nil
}

// GetUsageByEndpoint returns request, token, and cost totals grouped by
// request endpoint, each tagged with its operation.
func (r *MongoDBReader) GetUsageByEndpoint(ctx context.Context, params UsageQueryParams) ([]EndpointUsage, error) {
	pipeline := bson.A{}
	matchFilters, err := mongoUsageMatchFilters(params)
	if err != nil {
		return nil, err
	}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}

	pipeline = append(pipeline,
		bson.D{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$endpoint", ""}}}},
			{Key: "requests", Value: bson.D{{Key: "$sum", Value: 1}}},
			{Key: "input_tokens", Value: bson.D{{Key: "$sum", Value: "$input_tokens"}}},
			{Key: "output_tokens", Value: bson.D{{Key: "$sum", Value: "$output_tokens"}}},
			{Key: "total_tokens", Value: bson.D{{Key: "$sum", Value: "$total_tokens"}}},
			{Key: "input_cost", Value: mongoCostSum("$input_cost")},
			{Key: "output_cost", Value: mongoCostSum("$output_cost")},
			{Key: "total_cost", Value: mongoCostSum("$total_cost")},
			{Key: "has_input_cost", Value: mongoCostPresenceCount("$input_cost")},
			{Key: "has_output_cost", Value: mongoCostPresenceCount("$output_cost")},
			{Key: "has_total_cost", Value: mongoCostPresenceCount("$total_cost")},
			{Key: "billed_cost", Value: mongoCostSum("$billed_cost")},
			{Key: "has_billed_cost", Value: mongoCostPresenceCount("$billed_cost")},
		}}},
		bson.D{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
	)

	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate usage by endpoint: %w", err)
	}
	defer cursor.Close(ctx)

	result, err := decodeGroupedUsageRows(ctx, cursor, "usage by endpoint", func(row mongoGroupedUsageRow) EndpointUsage {
		return EndpointUsage{
			Endpoint:     row.Key,
			Requests:     row.Requests,
			InputTokens:  row.InputTokens,
			OutputTokens: row.OutputTokens,
			TotalTokens:  row.TotalTokens,
			InputCost:    costPtr(row.HasInputCost, row.InputCost),
			OutputCost:   costPtr(row.HasOutputCost, row.OutputCost),
			TotalCost:    costPtr(row.HasTotalCost, row.TotalCost),
			BilledCost:   costPtr(row.HasBilledCost, row.BilledCost),
		}
	})
	if err != nil {
		return nil, err
	}

	stats, err := r.usageCacheStats(ctx, params, false, endpointGroupKeys)
	if err != nil {
		return nil, err
	}
	return applyEndpointCacheStats(result, stats), nil
}

// GetUsageBySession returns request, token, and cost totals grouped by the
// detected session id and canonical tracked user path.
func (r *MongoDBReader) GetUsageBySession(ctx context.Context, params SessionUsageParams) (*SessionUsageResult, error) {
	dataPipeline, countPipeline, limit, offset, err := mongoSessionUsagePipelines(params)
	if err != nil {
		return nil, err
	}

	aggregateOptions := options.Aggregate().SetAllowDiskUse(true)
	cursor, err := r.collection.Aggregate(ctx, dataPipeline, aggregateOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate usage by session: %w", err)
	}
	defer cursor.Close(ctx)

	result := make([]SessionUsage, 0, limit)
	for cursor.Next(ctx) {
		var row mongoSessionUsageRow
		if err := cursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("failed to decode usage by session result: %w", err)
		}
		result = append(result, SessionUsage{
			SessionID:    row.ID.SessionID,
			UserPath:     row.ID.UserPath,
			Requests:     row.Requests,
			InputTokens:  row.InputTokens,
			OutputTokens: row.OutputTokens,
			TotalTokens:  row.TotalTokens,
			InputCost:    sessionCostPtr(row.ProviderRequests, row.HasInputCost, row.InputCost),
			OutputCost:   sessionCostPtr(row.ProviderRequests, row.HasOutputCost, row.OutputCost),
			TotalCost:    sessionCostPtr(row.ProviderRequests, row.HasTotalCost, row.TotalCost),
			BilledCost:   costPtr(row.HasBilledCost, row.BilledCost),
		})
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating usage by session cursor: %w", err)
	}

	countCursor, err := r.collection.Aggregate(ctx, countPipeline, aggregateOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to count usage sessions: %w", err)
	}
	defer countCursor.Close(ctx)
	var countResult struct {
		Count int `bson:"count"`
	}
	if countCursor.Next(ctx) {
		if err := countCursor.Decode(&countResult); err != nil {
			return nil, fmt.Errorf("failed to decode usage session count: %w", err)
		}
	}
	if err := countCursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating usage session count cursor: %w", err)
	}

	total := countResult.Count
	return &SessionUsageResult{Entries: result, Total: total, Limit: limit, Offset: offset}, nil
}

// mongoSessionUsagePipelines builds separate data and count aggregations so
// high-cardinality session sets do not collect into one $facet document.
func mongoSessionUsagePipelines(params SessionUsageParams) (bson.A, bson.A, int, int, error) {
	limit, offset := clampLimitOffset(params.Limit, params.Offset)
	queryParams := params.UsageQueryParams
	queryParams.CacheMode = CacheModeAll
	matchFilters, err := mongoUsageMatchFilters(queryParams)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	nonBlankSession := bson.D{{Key: "session_id", Value: bson.D{
		{Key: "$exists", Value: true},
		{Key: "$type", Value: "string"},
		{Key: "$ne", Value: ""},
	}}}
	matchFilters = mongoAndFilters(matchFilters, nonBlankSession)
	basePipeline := bson.A{}
	if len(matchFilters) > 0 {
		basePipeline = append(basePipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}
	basePipeline = append(basePipeline,
		mongoCanonicalUserPathAddFieldsStage(),
		bson.D{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: bson.D{
				{Key: "session_id", Value: "$session_id"},
				{Key: "user_path", Value: "$" + mongoCanonicalUserPathField},
			}},
			{Key: "requests", Value: bson.D{{Key: "$sum", Value: 1}}},
			{Key: "input_tokens", Value: bson.D{{Key: "$sum", Value: "$input_tokens"}}},
			{Key: "output_tokens", Value: bson.D{{Key: "$sum", Value: "$output_tokens"}}},
			{Key: "total_tokens", Value: bson.D{{Key: "$sum", Value: "$total_tokens"}}},
			{Key: "provider_requests", Value: bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{mongoProviderUsageCondition(), 1, 0}}}}}},
			{Key: "input_cost", Value: mongoProviderCostSum("$input_cost")},
			{Key: "output_cost", Value: mongoProviderCostSum("$output_cost")},
			{Key: "total_cost", Value: mongoProviderCostSum("$total_cost")},
			{Key: "has_input_cost", Value: mongoProviderCostPresenceCount("$input_cost")},
			{Key: "has_output_cost", Value: mongoProviderCostPresenceCount("$output_cost")},
			{Key: "has_total_cost", Value: mongoProviderCostPresenceCount("$total_cost")},
			{Key: "billed_cost", Value: mongoCostSum("$billed_cost")},
			{Key: "has_billed_cost", Value: mongoCostPresenceCount("$billed_cost")},
			{Key: "latest", Value: bson.D{{Key: "$max", Value: "$timestamp"}}},
		}}},
	)

	dataPipeline := append(append(bson.A(nil), basePipeline...),
		bson.D{{Key: "$sort", Value: bson.D{{Key: "latest", Value: -1}, {Key: "_id", Value: 1}}}},
		bson.D{{Key: "$skip", Value: offset}},
		bson.D{{Key: "$limit", Value: limit}},
	)
	countPipeline := append(append(bson.A(nil), basePipeline...),
		bson.D{{Key: "$count", Value: "count"}},
	)

	return dataPipeline, countPipeline, limit, offset, nil
}

// mongoUsageGroupedProviderNameExpr builds the MongoDB expression used to derive a grouped provider name, preferring a trimmed provider name and falling back to the trimmed provider value.
func mongoUsageGroupedProviderNameExpr() bson.D {
	trimmedProviderName := bson.D{{Key: "$trim", Value: bson.D{
		{Key: "input", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$provider_name", ""}}}},
	}}}
	return bson.D{{Key: "$cond", Value: bson.A{
		bson.D{{Key: "$ne", Value: bson.A{trimmedProviderName, ""}}},
		trimmedProviderName,
		bson.D{{Key: "$trim", Value: bson.D{{Key: "input", Value: "$provider"}}}},
	}}}
}

func mongoUsageGroupedUserPathExpr() bson.D {
	trimmedUserPath := bson.D{{Key: "$trim", Value: bson.D{
		{Key: "input", Value: bson.D{{Key: "$ifNull", Value: bson.A{"$user_path", ""}}}},
	}}}
	return bson.D{{Key: "$cond", Value: bson.A{
		bson.D{{Key: "$ne", Value: bson.A{trimmedUserPath, ""}}},
		trimmedUserPath,
		"/",
	}}}
}

// GetUsageLog returns a paginated list of individual usage log entries.
func (r *MongoDBReader) GetUsageLog(ctx context.Context, params UsageLogParams) (*UsageLogResult, error) {
	limit, offset := clampLimitOffset(params.Limit, params.Offset)

	matchFilters, err := mongoUsageLogMatchFilters(params)
	if err != nil {
		return nil, err
	}

	pipeline := bson.A{}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}

	pipeline = append(pipeline, bson.D{{Key: "$facet", Value: bson.D{
		{Key: "data", Value: bson.A{
			bson.D{{Key: "$sort", Value: bson.D{{Key: "timestamp", Value: -1}}}},
			bson.D{{Key: "$skip", Value: offset}},
			bson.D{{Key: "$limit", Value: limit}},
		}},
		{Key: "total", Value: bson.A{
			bson.D{{Key: "$count", Value: "count"}},
		}},
	}}})

	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate usage log: %w", err)
	}
	defer cursor.Close(ctx)

	var facetResult struct {
		Data  []mongoUsageLogRow `bson:"data"`
		Total []struct {
			Count int `bson:"count"`
		} `bson:"total"`
	}

	if cursor.Next(ctx) {
		if err := cursor.Decode(&facetResult); err != nil {
			return nil, fmt.Errorf("failed to decode usage log facet result: %w", err)
		}
	}

	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating usage log cursor: %w", err)
	}

	total := 0
	if len(facetResult.Total) > 0 {
		total = facetResult.Total[0].Count
	}

	entries := make([]UsageLogEntry, 0, len(facetResult.Data))
	for _, row := range facetResult.Data {
		entries = append(entries, row.toUsageLogEntry())
	}

	return &UsageLogResult{
		Entries: entries,
		Total:   total,
		Limit:   limit,
		Offset:  offset,
	}, nil
}

// GetUsageByRequestIDs returns usage entries grouped by request ID.
func (r *MongoDBReader) GetUsageByRequestIDs(ctx context.Context, requestIDs []string) (map[string][]UsageLogEntry, error) {
	requestIDs = compactNonEmptyStrings(requestIDs)
	if len(requestIDs) == 0 {
		return map[string][]UsageLogEntry{}, nil
	}

	cursor, err := r.collection.Find(ctx,
		bson.D{{Key: "request_id", Value: bson.D{{Key: "$in", Value: requestIDs}}}},
		options.Find().SetSort(bson.D{{Key: "timestamp", Value: -1}, {Key: "_id", Value: -1}}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query usage by request IDs: %w", err)
	}
	defer cursor.Close(ctx)

	var rows []mongoUsageLogRow
	if err := cursor.All(ctx, &rows); err != nil {
		return nil, fmt.Errorf("failed to decode usage by request ID rows: %w", err)
	}

	grouped := make(map[string][]UsageLogEntry, len(requestIDs))
	for _, row := range rows {
		entry := row.toUsageLogEntry()
		grouped[entry.RequestID] = append(grouped[entry.RequestID], entry)
	}

	return grouped, nil
}

// mongoDateRangeFilter returns a bson.D timestamp filter for the given date range.
// Returns nil if no date filtering is needed.
func mongoDateRangeFilter(params UsageQueryParams) bson.D {
	startZero := params.StartDate.IsZero()
	endZero := params.EndDate.IsZero()

	if !startZero && !endZero {
		return bson.D{{Key: "$gte", Value: params.StartDate.UTC()}, {Key: "$lt", Value: usageEndExclusive(params).UTC()}}
	}
	if !startZero {
		return bson.D{{Key: "$gte", Value: params.StartDate.UTC()}}
	}
	if !endZero {
		return bson.D{{Key: "$lt", Value: usageEndExclusive(params).UTC()}}
	}
	return nil
}

func mongoDateFormat(interval string) string {
	switch interval {
	case "weekly":
		return "%G-W%V"
	case "monthly":
		return "%Y-%m"
	case "yearly":
		return "%Y"
	default:
		return "%Y-%m-%d"
	}
}

// GetDailyUsage returns usage statistics grouped by time period (daily, weekly, monthly, yearly).
func (r *MongoDBReader) GetDailyUsage(ctx context.Context, params UsageQueryParams) ([]DailyUsage, error) {
	interval := params.Interval
	if interval == "" {
		interval = "daily"
	}

	pipeline := bson.A{}
	matchFilters, err := mongoUsageMatchFilters(params)
	if err != nil {
		return nil, err
	}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}

	dateFormat := mongoDateFormat(interval)

	pipeline = append(pipeline,
		bson.D{{Key: "$group", Value: bson.D{
			{Key: "_id", Value: bson.D{{Key: "$dateToString", Value: bson.D{
				{Key: "format", Value: dateFormat},
				{Key: "date", Value: "$timestamp"},
				{Key: "timezone", Value: usageTimeZone(params)},
			}}}},
			{Key: "requests", Value: bson.D{{Key: "$sum", Value: 1}}},
			{Key: "input_tokens", Value: bson.D{{Key: "$sum", Value: "$input_tokens"}}},
			{Key: "output_tokens", Value: bson.D{{Key: "$sum", Value: "$output_tokens"}}},
			{Key: "total_tokens", Value: bson.D{{Key: "$sum", Value: "$total_tokens"}}},
			{Key: "input_cost", Value: mongoCostSum("$input_cost")},
			{Key: "output_cost", Value: mongoCostSum("$output_cost")},
			{Key: "total_cost", Value: mongoCostSum("$total_cost")},
			{Key: "has_input_cost", Value: mongoCostPresenceCount("$input_cost")},
			{Key: "has_output_cost", Value: mongoCostPresenceCount("$output_cost")},
			{Key: "has_total_cost", Value: mongoCostPresenceCount("$total_cost")},
			{Key: "billed_cost", Value: mongoCostSum("$billed_cost")},
			{Key: "has_billed_cost", Value: mongoCostPresenceCount("$billed_cost")},
		}}},
		bson.D{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
	)

	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate daily usage: %w", err)
	}
	defer cursor.Close(ctx)

	result, err := decodeGroupedUsageRows(ctx, cursor, "daily usage", func(row mongoGroupedUsageRow) DailyUsage {
		return DailyUsage{
			Date:         row.Key,
			Requests:     row.Requests,
			InputTokens:  row.InputTokens,
			OutputTokens: row.OutputTokens,
			TotalTokens:  row.TotalTokens,
			InputCost:    costPtr(row.HasInputCost, row.InputCost),
			OutputCost:   costPtr(row.HasOutputCost, row.OutputCost),
			TotalCost:    costPtr(row.HasTotalCost, row.TotalCost),
			BilledCost:   costPtr(row.HasBilledCost, row.BilledCost),
		}
	})
	if err != nil {
		return nil, err
	}

	// Second pass: project the same period key onto each document and fold the
	// prompt-cache split from raw_data in Go (the split is provider-specific and
	// cannot be computed in the aggregation). Using the same $dateToString keeps
	// the period keys aligned with the grouped result above.
	splitPipeline := bson.A{}
	if len(matchFilters) > 0 {
		splitPipeline = append(splitPipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}
	splitPipeline = append(splitPipeline, bson.D{{Key: "$project", Value: bson.D{
		{Key: "period", Value: bson.D{{Key: "$dateToString", Value: bson.D{
			{Key: "format", Value: dateFormat},
			{Key: "date", Value: "$timestamp"},
			{Key: "timezone", Value: usageTimeZone(params)},
		}}}},
		{Key: "cache_type", Value: 1},
		{Key: "input_tokens", Value: 1},
		{Key: "provider", Value: 1},
		{Key: "raw_data", Value: 1},
	}}})
	splitCursor, err := r.collection.Aggregate(ctx, splitPipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate daily input segments: %w", err)
	}
	defer splitCursor.Close(ctx)
	splits := map[string]periodInputSplit{}
	for splitCursor.Next(ctx) {
		var row struct {
			Period      string         `bson:"period"`
			CacheType   string         `bson:"cache_type"`
			InputTokens int            `bson:"input_tokens"`
			Provider    string         `bson:"provider"`
			RawData     map[string]any `bson:"raw_data"`
		}
		if err := splitCursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("failed to decode daily input segment row: %w", err)
		}
		// Skip local-cache hits: they are not provider input.
		if isLocalCacheType(&row.CacheType) {
			continue
		}
		accumulatePeriodSplit(splits, row.Period, row.InputTokens, row.Provider, row.RawData)
	}
	if err := splitCursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating daily input segment cursor: %w", err)
	}
	applyDailyInputSplit(result, splits)

	if mode := billedCacheHitsMode(params.CacheMode); mode != "" {
		hits, err := r.periodBilledCost(ctx, params, dateFormat, mode)
		if err != nil {
			return nil, err
		}
		result = addPeriodBilledCost(result, hits)
	}
	return result, nil
}

// periodBilledCost sums billed_cost per period over the documents params
// matches in cacheMode, keyed like GetDailyUsage.
func (r *MongoDBReader) periodBilledCost(ctx context.Context, params UsageQueryParams, dateFormat, cacheMode string) (map[string]*float64, error) {
	params.CacheMode = cacheMode
	matchFilters, err := mongoUsageMatchFilters(params)
	if err != nil {
		return nil, err
	}
	pipeline := bson.A{}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}
	pipeline = append(pipeline, bson.D{{Key: "$group", Value: bson.D{
		{Key: "_id", Value: bson.D{{Key: "$dateToString", Value: bson.D{
			{Key: "format", Value: dateFormat},
			{Key: "date", Value: "$timestamp"},
			{Key: "timezone", Value: usageTimeZone(params)},
		}}}},
		{Key: "billed_cost", Value: mongoCostSum("$billed_cost")},
		{Key: "has_billed_cost", Value: mongoCostPresenceCount("$billed_cost")},
	}}})

	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate daily billed cost: %w", err)
	}
	defer cursor.Close(ctx)
	rows, err := decodeGroupedUsageRows(ctx, cursor, "daily billed cost", func(row mongoGroupedUsageRow) mongoGroupedUsageRow { return row })
	if err != nil {
		return nil, err
	}
	billed := make(map[string]*float64, len(rows))
	for _, row := range rows {
		billed[row.Key] = costPtr(row.HasBilledCost, row.BilledCost)
	}
	return billed, nil
}

// GetCacheOverview returns cached-only aggregates for the admin dashboard.
func (r *MongoDBReader) GetCacheOverview(ctx context.Context, params UsageQueryParams) (*CacheOverview, error) {
	params.CacheMode = CacheModeCached

	matchFilters, err := mongoUsageMatchFilters(params)
	if err != nil {
		return nil, err
	}

	interval := params.Interval
	if interval == "" {
		interval = "daily"
	}

	pipeline := bson.A{}
	if len(matchFilters) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: matchFilters}})
	}
	pipeline = append(pipeline, bson.D{{Key: "$facet", Value: bson.D{
		{Key: "summary", Value: bson.A{
			bson.D{{Key: "$group", Value: bson.D{
				{Key: "_id", Value: nil},
				{Key: "total_hits", Value: bson.D{{Key: "$sum", Value: 1}}},
				{Key: "exact_hits", Value: bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{bson.D{{Key: "$eq", Value: bson.A{"$cache_type", CacheTypeExact}}}, 1, 0}}}}}},
				{Key: "semantic_hits", Value: bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{bson.D{{Key: "$eq", Value: bson.A{"$cache_type", CacheTypeSemantic}}}, 1, 0}}}}}},
				{Key: "total_input_tokens", Value: bson.D{{Key: "$sum", Value: "$input_tokens"}}},
				{Key: "total_output_tokens", Value: bson.D{{Key: "$sum", Value: "$output_tokens"}}},
				{Key: "total_tokens", Value: bson.D{{Key: "$sum", Value: "$total_tokens"}}},
				{Key: "total_saved_cost", Value: mongoCostSum("$total_cost")},
				{Key: "has_saved_cost", Value: mongoCostPresenceCount("$total_cost")},
			}}},
		}},
		{Key: "daily", Value: bson.A{
			bson.D{{Key: "$group", Value: bson.D{
				{Key: "_id", Value: bson.D{{Key: "$dateToString", Value: bson.D{
					{Key: "format", Value: mongoDateFormat(interval)},
					{Key: "date", Value: "$timestamp"},
					{Key: "timezone", Value: usageTimeZone(params)},
				}}}},
				{Key: "hits", Value: bson.D{{Key: "$sum", Value: 1}}},
				{Key: "exact_hits", Value: bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{bson.D{{Key: "$eq", Value: bson.A{"$cache_type", CacheTypeExact}}}, 1, 0}}}}}},
				{Key: "semantic_hits", Value: bson.D{{Key: "$sum", Value: bson.D{{Key: "$cond", Value: bson.A{bson.D{{Key: "$eq", Value: bson.A{"$cache_type", CacheTypeSemantic}}}, 1, 0}}}}}},
				{Key: "input_tokens", Value: bson.D{{Key: "$sum", Value: "$input_tokens"}}},
				{Key: "output_tokens", Value: bson.D{{Key: "$sum", Value: "$output_tokens"}}},
				{Key: "total_tokens", Value: bson.D{{Key: "$sum", Value: "$total_tokens"}}},
				{Key: "saved_cost", Value: mongoCostSum("$total_cost")},
				{Key: "has_saved_cost", Value: mongoCostPresenceCount("$total_cost")},
			}}},
			bson.D{{Key: "$sort", Value: bson.D{{Key: "_id", Value: 1}}}},
		}},
	}}})

	overview := &CacheOverview{Daily: []CacheOverviewDaily{}}
	cursor, err := r.collection.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("failed to aggregate cache overview: %w", err)
	}
	defer cursor.Close(ctx)

	var facetResult struct {
		Summary []struct {
			TotalHits      int     `bson:"total_hits"`
			ExactHits      int     `bson:"exact_hits"`
			SemanticHits   int     `bson:"semantic_hits"`
			TotalInput     int64   `bson:"total_input_tokens"`
			TotalOutput    int64   `bson:"total_output_tokens"`
			TotalTokens    int64   `bson:"total_tokens"`
			TotalSavedCost float64 `bson:"total_saved_cost"`
			HasSavedCost   int     `bson:"has_saved_cost"`
		} `bson:"summary"`
		Daily []struct {
			Date         string  `bson:"_id"`
			Hits         int     `bson:"hits"`
			ExactHits    int     `bson:"exact_hits"`
			SemanticHits int     `bson:"semantic_hits"`
			InputTokens  int64   `bson:"input_tokens"`
			OutputTokens int64   `bson:"output_tokens"`
			TotalTokens  int64   `bson:"total_tokens"`
			SavedCost    float64 `bson:"saved_cost"`
			HasSavedCost int     `bson:"has_saved_cost"`
		} `bson:"daily"`
	}

	if cursor.Next(ctx) {
		if err := cursor.Decode(&facetResult); err != nil {
			return nil, fmt.Errorf("failed to decode cache overview facet result: %w", err)
		}
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating cache overview cursor: %w", err)
	}

	if len(facetResult.Summary) > 0 {
		row := facetResult.Summary[0]
		overview.Summary = CacheOverviewSummary{
			TotalHits:    row.TotalHits,
			ExactHits:    row.ExactHits,
			SemanticHits: row.SemanticHits,
			TotalInput:   row.TotalInput,
			TotalOutput:  row.TotalOutput,
			TotalTokens:  row.TotalTokens,
		}
		if row.HasSavedCost > 0 {
			overview.Summary.TotalSavedCost = &row.TotalSavedCost
		}
	}

	for _, row := range facetResult.Daily {
		entry := CacheOverviewDaily{
			Date:         row.Date,
			Hits:         row.Hits,
			ExactHits:    row.ExactHits,
			SemanticHits: row.SemanticHits,
			InputTokens:  row.InputTokens,
			OutputTokens: row.OutputTokens,
			TotalTokens:  row.TotalTokens,

			SavedCost: costPtr(row.HasSavedCost, row.SavedCost)}
		overview.Daily = append(overview.Daily, entry)
	}

	return overview, nil
}

// GetTokenThroughput returns the trailing window of token-volume buckets for the
// overview live-throughput chart. Documents are streamed within the window and
// bucketed in Go (the prompt-cache split lives in raw_data), mirroring the
// summary input-segment pass. See foldThroughput in throughput.go for why this
// streams-and-folds rather than grouping in the database (and TODO(perf) there).
func (r *MongoDBReader) GetTokenThroughput(ctx context.Context, gran ThroughputGranularity, end time.Time, offset int64) (*TokenThroughput, error) {
	acc := newThroughputAccumulator(gran, end, offset)
	bucketSeconds, first, upper := throughputWindow(gran, end, offset)

	match := bson.D{{Key: "timestamp", Value: bson.D{
		{Key: "$gte", Value: time.Unix(first, 0).UTC()},
		{Key: "$lt", Value: time.Unix(upper, 0).UTC()},
	}}}
	projection := bson.D{
		{Key: "timestamp", Value: 1},
		{Key: "cache_type", Value: 1},
		{Key: "input_tokens", Value: 1},
		{Key: "output_tokens", Value: 1},
		{Key: "total_tokens", Value: 1},
		{Key: "provider", Value: 1},
		{Key: "raw_data", Value: 1},
	}

	cursor, err := r.collection.Find(ctx, match, options.Find().SetProjection(projection))
	if err != nil {
		return nil, fmt.Errorf("failed to query token throughput: %w", err)
	}
	defer cursor.Close(ctx)

	for cursor.Next(ctx) {
		var row struct {
			Timestamp    time.Time      `bson:"timestamp"`
			CacheType    string         `bson:"cache_type"`
			InputTokens  int            `bson:"input_tokens"`
			OutputTokens int            `bson:"output_tokens"`
			TotalTokens  int            `bson:"total_tokens"`
			Provider     string         `bson:"provider"`
			RawData      map[string]any `bson:"raw_data"`
		}
		if err := cursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("failed to decode token throughput row: %w", err)
		}
		bucketStart := throughputBucketStart(row.Timestamp.Unix(), bucketSeconds, offset)
		acc.add(bucketStart, row.CacheType, row.Provider, row.InputTokens, row.OutputTokens, row.TotalTokens, row.RawData)
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("error iterating token throughput cursor: %w", err)
	}
	return acc.result(gran), nil
}

func mongoUsageMatchFilters(params UsageQueryParams) (bson.D, error) {
	matchFilters := bson.D{}
	if tsFilter := mongoDateRangeFilter(params); tsFilter != nil {
		matchFilters = append(matchFilters, bson.E{Key: "timestamp", Value: tsFilter})
	}
	userPathCondition, err := mongoUserPathCondition(params)
	if err != nil {
		return nil, err
	}
	if len(userPathCondition) > 0 {
		matchFilters = append(matchFilters, bson.E{Key: "user_path", Value: userPathCondition})
	}
	if params.Model != "" {
		matchFilters = append(matchFilters, bson.E{Key: "model", Value: params.Model})
	}
	if len(params.Models) > 0 {
		// A field holds one condition document, so the single-value filter
		// and the any-of list must not both claim the key.
		matchFilters = mongoAndFilters(matchFilters, bson.D{{Key: "model", Value: bson.D{{Key: "$in", Value: params.Models}}}})
	}
	if params.SessionID != "" {
		matchFilters = append(matchFilters, bson.E{Key: "session_id", Value: params.SessionID})
	}
	if params.AuthKeyID != "" {
		matchFilters = append(matchFilters, bson.E{Key: "auth_key_id", Value: params.AuthKeyID})
	}
	if len(params.AuthKeyIDs) > 0 {
		matchFilters = mongoAndFilters(matchFilters, bson.D{{Key: "auth_key_id", Value: bson.D{{Key: "$in", Value: params.AuthKeyIDs}}}})
	}
	if params.Label != "" {
		// Matching a scalar against an array field matches documents whose
		// labels array contains the value.
		matchFilters = append(matchFilters, bson.E{Key: "labels", Value: params.Label})
	}
	if len(params.Labels) > 0 {
		// $in against an array field matches documents whose labels array
		// contains any of the values.
		matchFilters = mongoAndFilters(matchFilters, bson.D{{Key: "labels", Value: bson.D{{Key: "$in", Value: params.Labels}}}})
	}
	if len(params.Endpoints) > 0 {
		matchFilters = append(matchFilters, bson.E{Key: "endpoint", Value: bson.D{{Key: "$in", Value: params.Endpoints}}})
	}
	if len(params.Operations) > 0 {
		matchFilters = mongoAndFilters(matchFilters, mongoOperationFilter(params.Operations))
	}
	if params.Provider != "" {
		matchFilters = mongoAndFilters(matchFilters, bson.D{{Key: "$or", Value: bson.A{
			bson.D{{Key: "provider", Value: params.Provider}},
			bson.D{{Key: "provider_name", Value: params.Provider}},
		}}})
	}
	if len(params.Providers) > 0 {
		matchFilters = mongoAndFilters(matchFilters, bson.D{{Key: "$or", Value: bson.A{
			bson.D{{Key: "provider", Value: bson.D{{Key: "$in", Value: params.Providers}}}},
			bson.D{{Key: "provider_name", Value: bson.D{{Key: "$in", Value: params.Providers}}}},
		}}})
	}
	if filter := mongoCacheModeFilter(params.CacheMode); len(filter) > 0 {
		matchFilters = mongoAndFilters(matchFilters, filter)
	}
	return matchFilters, nil
}

func mongoUsageLogMatchFilters(params UsageLogParams) (bson.D, error) {
	matchFilters, err := mongoUsageMatchFilters(params.UsageQueryParams)
	if err != nil {
		return nil, err
	}

	if params.Search != "" {
		regex := bson.D{{Key: "$regex", Value: regexp.QuoteMeta(params.Search)}, {Key: "$options", Value: "i"}}
		searchFilter := bson.D{{Key: "$or", Value: bson.A{
			bson.D{{Key: "model", Value: regex}},
			bson.D{{Key: "provider", Value: regex}},
			bson.D{{Key: "provider_name", Value: regex}},
			bson.D{{Key: "endpoint", Value: regex}},
			bson.D{{Key: "request_id", Value: regex}},
			bson.D{{Key: "provider_id", Value: regex}},
			bson.D{{Key: "session_id", Value: regex}},
		}}}
		matchFilters = mongoAndFilters(matchFilters, searchFilter)
	}

	return matchFilters, nil
}

func mongoAndFilters(filters ...bson.D) bson.D {
	nonEmpty := make([]bson.D, 0, len(filters))
	for _, filter := range filters {
		if len(filter) > 0 {
			nonEmpty = append(nonEmpty, filter)
		}
	}

	switch len(nonEmpty) {
	case 0:
		return nil
	case 1:
		return nonEmpty[0]
	default:
		clauses := make(bson.A, 0, len(nonEmpty))
		for _, filter := range nonEmpty {
			clauses = append(clauses, filter)
		}
		return bson.D{{Key: "$and", Value: clauses}}
	}
}

func mongoCacheModeFilter(mode string) bson.D {
	switch normalizeCacheMode(mode) {
	case CacheModeCached:
		return bson.D{{Key: "cache_type", Value: bson.D{{Key: "$in", Value: bson.A{CacheTypeExact, CacheTypeSemantic}}}}}
	case CacheModeAll:
		return nil
	default:
		return bson.D{{Key: "$or", Value: bson.A{
			bson.D{{Key: "cache_type", Value: bson.D{{Key: "$exists", Value: false}}}},
			bson.D{{Key: "cache_type", Value: nil}},
			bson.D{{Key: "cache_type", Value: ""}},
		}}}
	}
}

// nonBillableFlag keeps a stored billable flag only when it is false, so a
// billable row (the default, and every row written before the field) is
// reported without one.
func nonBillableFlag(billable *bool) *bool {
	if billable == nil || *billable {
		return nil
	}
	return billable
}
