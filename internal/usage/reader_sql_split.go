package usage

import "strings"

// The provider prompt-cache split (uncached prompt input, cached read, and
// cache write input tokens) lives in raw_data, one provider-specific field
// per provider. Folding it in Go meant streaming every matched row's JSON out
// of the database and parsing it there: for the admin overview that was
// hundreds of megabytes of JSON per page load, and by far the most expensive
// part of the request.
//
// PostgreSQL stores raw_data as jsonb, so the same split is a handful of
// binary lookups per row and the database can aggregate it in place.
// SQLite keeps the Go fold: its json_extract re-parses the document on every
// call, which makes the SQL split slower than streaming the rows it already
// holds in memory.

// usageSplitField is one raw_data field the prompt-cache split reads.
type usageSplitField struct {
	column string // alias in the generated SQL
	field  string // key in raw_data
}

// usageSplitFields are the raw_data fields EntryInputSegments reads. The
// aliases match the names used while folding the split in Go.
var usageSplitFields = []usageSplitField{
	{column: "read_top", field: "cache_read_input_tokens"},           // Anthropic, Bedrock
	{column: "read_norm", field: "prompt_cached_tokens"},             // OpenAI, DeepSeek
	{column: "read_generic", field: "cached_tokens"},                 // Gemini
	{column: "read_hit", field: "prompt_cache_hit_tokens"},           // DeepSeek
	{column: "write_creation", field: "cache_creation_input_tokens"}, // Anthropic
	{column: "write_generic", field: "cache_write_input_tokens"},     // Bedrock Converse
	{column: "write_subset", field: "prompt_cache_write_tokens"},     // OpenAI
}

// usageSplitBaseColumns are the row columns every level of the split carries
// along: the summary and daily aggregates read them, and the split itself
// needs the input tokens, the provider, and the cache type.
const usageSplitBaseColumns = `input_tokens, output_tokens, total_tokens, input_cost, output_cost, total_cost, ` +
	`billed_cost, rewrite_tokens_saved, rewrite_cost_saved, routing_cost_saved, cache_type`

// postgresUsageSplitNumber renders the SQL that reads one token count out of
// a jsonb column. Only JSON numbers count, exactly like extractInt in Go,
// and the value is clamped into the bigint range so that a wild number cannot
// fail the whole query.
func postgresUsageSplitNumber(column string) string {
	return "CASE WHEN jsonb_typeof(" + column + ") = 'number' THEN " +
		"LEAST(GREATEST(trunc((" + column + ")::numeric), -9223372036854775808::numeric), 9223372036854775807::numeric)::bigint " +
		"ELSE 0 END"
}

// postgresUsageSplitCTE returns the CTE chain that adds the per-row
// provider prompt-cache split to the matched usage rows.
//
// The chain keeps one row per usage row and adds the split columns, so the
// caller can aggregate the totals and the split in the same statement. The
// split mirrors EntryInputSegments: the cached read is the largest of the
// provider read fields, the cache write the largest of the write fields, and
// providers that report the cache separately (Anthropic, or any row with a
// top-level cache read or write) keep their input tokens uncached.
func postgresUsageSplitCTE(where, periodExpr string) string {
	extracts := make([]string, 0, len(usageSplitFields))
	normalized := make([]string, 0, len(usageSplitFields))
	for _, field := range usageSplitFields {
		extracts = append(extracts, "raw_data->'"+field.field+"' AS "+field.column)
		normalized = append(normalized, postgresUsageSplitNumber(field.column)+" AS "+field.column)
	}

	// The period is only known in the first level; the levels above it carry
	// the column on.
	period := ""
	carried := ""
	if periodExpr != "" {
		period = periodExpr + " AS period, "
		carried = "period, "
	}

	return `WITH usage_rows AS (
		SELECT ` + period + usageSplitBaseColumns + `, provider,
			` + strings.Join(extracts, ",\n\t\t\t") + `
		FROM usage` + where + `
	), usage_split AS (
		SELECT ` + carried + usageSplitBaseColumns + `, provider,
			` + strings.Join(normalized, ",\n\t\t\t") + `
		FROM usage_rows
	), usage_max AS (
		SELECT ` + carried + usageSplitBaseColumns + `,
			GREATEST(0, read_top, read_norm, read_generic, read_hit) AS cached_max,
			GREATEST(0, write_creation, write_generic) AS write_input,
			(read_top > 0 OR write_creation > 0 OR write_generic > 0 OR LOWER(TRIM(provider)) = 'anthropic') AS split_flag,
			write_subset
		FROM usage_split
	), usage_cached AS (
		SELECT ` + carried + usageSplitBaseColumns + `, split_flag, cached_max, write_input, write_subset,
			CASE WHEN split_flag THEN cached_max ELSE LEAST(cached_max, input_tokens) END AS cached
		FROM usage_max
	), usage_write AS (
		SELECT ` + carried + usageSplitBaseColumns + `, split_flag, cached,
			CASE WHEN split_flag THEN write_input ELSE LEAST(write_subset, input_tokens - cached) END AS write
		FROM usage_cached
	)`
}

// postgresUsageSplitUncached is the per-row uncached prompt input of the
// split.
const postgresUsageSplitUncached = `CASE WHEN split_flag THEN input_tokens ELSE input_tokens - cached - write END`

// postgresUsageSplitNotLocalCache matches the rows the Go fold counts as
// provider input: a local response-cache hit is not a provider request, so it
// never contributes to the prompt-cache split.
const postgresUsageSplitNotLocalCache = `COALESCE(LOWER(TRIM(cache_type)), '') NOT IN ('` + CacheTypeExact + `', '` + CacheTypeSemantic + `')`

// postgresUsageSplitSum renders the aggregate of one split column, guarded by
// an optional condition. The sum is cast back to bigint because PostgreSQL
// sums bigint columns into numeric.
func postgresUsageSplitSum(column, condition string) string {
	if condition != "" {
		column = "CASE WHEN " + condition + " THEN " + column + " ELSE 0 END"
	}
	return "CAST(COALESCE(SUM(" + column + "), 0) AS bigint)"
}
