package admin

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/usage"
)

// maxUsageLogLimit caps the page size accepted by the usage log endpoint and
// matches the value documented in the @Param limit annotation below.
const maxUsageLogLimit = 200

// defaultUsageLogLimit is the effective page size when the caller omits limit.
// It mirrors the reader's pagination default so the disabled-reader fast path
// reports the same limit an enabled reader would.
const defaultUsageLogLimit = 50

const (
	defaultSessionUsageLimit = 50
	maxSessionUsageLimit     = 200
)

// UsageSummary handles GET /admin/usage/summary
//
// @Summary      Get usage summary
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        days        query     int     false  "Number of days (default 30)"
// @Param        start_date  query     string  false  "Start date (YYYY-MM-DD)"
// @Param        end_date    query     string  false  "End date (YYYY-MM-DD)"
// @Param        model       query     []string  false  "Filter by exact model names; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        provider    query     []string  false  "Filter by provider names or types; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        label       query     []string  false  "Filter by request labels (exact match); repeat for several"  collectionFormat(multi)
// @Param        endpoint    query     []string  false  "Filter by exact request endpoints, e.g. /v1/chat/completions,/v1/messages; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        operation   query     string  false  "Filter by comma-separated operations, e.g. chat_completions,embeddings"
// @Param        session_id  query     string  false  "Filter by exact detected session ID"
// @Param        auth_key_id query     []string  false  "Filter by managed auth key IDs; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        user_path   query     []string  false  "Filter by tracked user path subtrees; repeat for several"  collectionFormat(multi)
// @Param        cache_mode  query     string  false  "Cache mode filter: uncached, cached, all (default uncached)"
// @Success      200  {object}  usage.UsageSummary
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Router       /admin/usage/summary [get]
func (h *Handler) UsageSummary(c *echo.Context) error {
	// Validate request shape before the disabled-reader fast path so callers
	// always get a 400 for malformed inputs, regardless of wiring.
	params, err := parseUsageParams(c)
	if err != nil {
		return handleError(c, err)
	}

	if h.usageReader == nil {
		return c.JSON(http.StatusOK, usage.UsageSummary{})
	}

	summary, err := h.usageReader.GetSummary(c.Request().Context(), params)
	if err != nil {
		return handleError(c, err)
	}
	if summary == nil {
		summary = &usage.UsageSummary{}
	}

	return c.JSON(http.StatusOK, summary)
}

func usageSliceResponse[T any](
	c *echo.Context,
	reader usage.UsageReader,
	fetch func(context.Context, usage.UsageQueryParams) ([]T, error),
) error {
	// Validate before the disabled-reader fast path so malformed query
	// params produce a 400 even when usage tracking is disabled.
	params, err := parseUsageParams(c)
	if err != nil {
		return handleError(c, err)
	}

	if reader == nil {
		return c.JSON(http.StatusOK, []T{})
	}

	values, err := fetch(c.Request().Context(), params)
	if err != nil {
		return handleError(c, err)
	}
	if values == nil {
		values = []T{}
	}
	return c.JSON(http.StatusOK, values)
}

// DailyUsage handles GET /admin/usage/daily
//
// @Summary      Get usage breakdown by period
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        days        query     int     false  "Number of days (default 30)"
// @Param        start_date  query     string  false  "Start date (YYYY-MM-DD)"
// @Param        end_date    query     string  false  "End date (YYYY-MM-DD)"
// @Param        interval    query     string  false  "Grouping interval: daily, weekly, monthly, yearly (default daily)"
// @Param        model       query     []string  false  "Filter by exact model names; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        provider    query     []string  false  "Filter by provider names or types; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        label       query     []string  false  "Filter by request labels (exact match); repeat for several"  collectionFormat(multi)
// @Param        endpoint    query     []string  false  "Filter by exact request endpoints, e.g. /v1/chat/completions,/v1/messages; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        operation   query     string  false  "Filter by comma-separated operations, e.g. chat_completions,embeddings"
// @Param        session_id  query     string  false  "Filter by exact detected session ID"
// @Param        auth_key_id query     []string  false  "Filter by managed auth key IDs; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        user_path   query     []string  false  "Filter by tracked user path subtrees; repeat for several"  collectionFormat(multi)
// @Param        cache_mode  query     string  false  "Cache mode filter: uncached, cached, all (default uncached)"
// @Success      200  {array}   usage.DailyUsage
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Router       /admin/usage/daily [get]
func (h *Handler) DailyUsage(c *echo.Context) error {
	return usageSliceResponse(c, h.usageReader, func(ctx context.Context, params usage.UsageQueryParams) ([]usage.DailyUsage, error) {
		return h.usageReader.GetDailyUsage(ctx, params)
	})
}

// UsageByModel handles GET /admin/usage/models
//
// @Summary      Get usage breakdown by model
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        days        query     int     false  "Number of days (default 30)"
// @Param        start_date  query     string  false  "Start date (YYYY-MM-DD)"
// @Param        end_date    query     string  false  "End date (YYYY-MM-DD)"
// @Param        model       query     []string  false  "Filter by exact model names; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        provider    query     []string  false  "Filter by provider names or types; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        label       query     []string  false  "Filter by request labels (exact match); repeat for several"  collectionFormat(multi)
// @Param        endpoint    query     []string  false  "Filter by exact request endpoints, e.g. /v1/chat/completions,/v1/messages; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        operation   query     string  false  "Filter by comma-separated operations, e.g. chat_completions,embeddings"
// @Param        session_id  query     string  false  "Filter by exact detected session ID"
// @Param        auth_key_id query     []string  false  "Filter by managed auth key IDs; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        user_path   query     []string  false  "Filter by tracked user path subtrees; repeat for several"  collectionFormat(multi)
// @Param        cache_mode  query     string  false  "Cache mode filter: uncached, cached, all (default uncached)"
// @Success      200  {array}   usage.ModelUsage
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Router       /admin/usage/models [get]
func (h *Handler) UsageByModel(c *echo.Context) error {
	return usageSliceResponse(c, h.usageReader, func(ctx context.Context, params usage.UsageQueryParams) ([]usage.ModelUsage, error) {
		rows, err := h.usageReader.GetUsageByModel(ctx, params)
		for i := range rows {
			rows[i].CachedInputCost = usage.EstimateCachedInputCost(rows[i].CachedTokensByPricing, h.pricingResolver)
		}
		return rows, err
	})
}

// UsageByUserPath handles GET /admin/usage/user-paths
//
// @Summary      Get usage breakdown by user path
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        days        query     int     false  "Number of days (default 30)"
// @Param        start_date  query     string  false  "Start date (YYYY-MM-DD)"
// @Param        end_date    query     string  false  "End date (YYYY-MM-DD)"
// @Param        model       query     []string  false  "Filter by exact model names; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        provider    query     []string  false  "Filter by provider names or types; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        label       query     []string  false  "Filter by request labels (exact match); repeat for several"  collectionFormat(multi)
// @Param        endpoint    query     []string  false  "Filter by exact request endpoints, e.g. /v1/chat/completions,/v1/messages; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        operation   query     string  false  "Filter by comma-separated operations, e.g. chat_completions,embeddings"
// @Param        session_id  query     string  false  "Filter by exact detected session ID"
// @Param        auth_key_id query     []string  false  "Filter by managed auth key IDs; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        user_path   query     []string  false  "Filter by tracked user path subtrees; repeat for several"  collectionFormat(multi)
// @Param        cache_mode  query     string  false  "Cache mode filter: uncached, cached, all (default uncached)"
// @Success      200  {array}   usage.UserPathUsage
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Router       /admin/usage/user-paths [get]
func (h *Handler) UsageByUserPath(c *echo.Context) error {
	return usageSliceResponse(c, h.usageReader, func(ctx context.Context, params usage.UsageQueryParams) ([]usage.UserPathUsage, error) {
		rows, err := h.usageReader.GetUsageByUserPath(ctx, params)
		for i := range rows {
			rows[i].CachedInputCost = usage.EstimateCachedInputCost(rows[i].CachedTokensByPricing, h.pricingResolver)
		}
		return rows, err
	})
}

// UsageByLabel handles GET /admin/usage/labels
//
// @Summary      Get usage breakdown by request label
// @Description  Returns per-label token and cost aggregates. Requests carrying
// @Description  several labels count once per label, so rows overlap and do
// @Description  not sum to the period totals. Unlabelled requests are omitted.
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        days        query     int     false  "Number of days (default 30)"
// @Param        start_date  query     string  false  "Start date (YYYY-MM-DD)"
// @Param        end_date    query     string  false  "End date (YYYY-MM-DD)"
// @Param        model       query     []string  false  "Filter by exact model names; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        provider    query     []string  false  "Filter by provider names or types; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        label       query     []string  false  "Filter by request labels (exact match); repeat for several"  collectionFormat(multi)
// @Param        endpoint    query     []string  false  "Filter by exact request endpoints, e.g. /v1/chat/completions,/v1/messages; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        operation   query     string  false  "Filter by comma-separated operations, e.g. chat_completions,embeddings"
// @Param        session_id  query     string  false  "Filter by exact detected session ID"
// @Param        auth_key_id query     []string  false  "Filter by managed auth key IDs; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        user_path   query     []string  false  "Filter by tracked user path subtrees; repeat for several"  collectionFormat(multi)
// @Param        cache_mode  query     string  false  "Cache mode filter: uncached, cached, all (default uncached)"
// @Success      200  {array}   usage.LabelUsage
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Router       /admin/usage/labels [get]
func (h *Handler) UsageByLabel(c *echo.Context) error {
	return usageSliceResponse(c, h.usageReader, func(ctx context.Context, params usage.UsageQueryParams) ([]usage.LabelUsage, error) {
		rows, err := h.usageReader.GetUsageByLabel(ctx, params)
		for i := range rows {
			rows[i].CachedInputCost = usage.EstimateCachedInputCost(rows[i].CachedTokensByPricing, h.pricingResolver)
		}
		return rows, err
	})
}

// UsageByEndpoint handles GET /admin/usage/endpoints
//
// @Summary      Get usage breakdown by request endpoint
// @Description  Returns per-endpoint token and cost aggregates. Each row names
// @Description  the operation its endpoint belongs to, so endpoints that mean
// @Description  the same thing can be folded: /v1/chat/completions and
// @Description  /v1/messages are both chat_completions.
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        days        query     int     false  "Number of days (default 30)"
// @Param        start_date  query     string  false  "Start date (YYYY-MM-DD)"
// @Param        end_date    query     string  false  "End date (YYYY-MM-DD)"
// @Param        model       query     []string  false  "Filter by exact model names; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        provider    query     []string  false  "Filter by provider names or types; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        label       query     []string  false  "Filter by request labels (exact match); repeat for several"  collectionFormat(multi)
// @Param        endpoint    query     []string  false  "Filter by exact request endpoints, e.g. /v1/chat/completions,/v1/messages; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        operation   query     string  false  "Filter by comma-separated operations, e.g. chat_completions,embeddings"
// @Param        session_id  query     string  false  "Filter by exact detected session ID"
// @Param        auth_key_id query     []string  false  "Filter by managed auth key IDs; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        user_path   query     []string  false  "Filter by tracked user path subtrees; repeat for several"  collectionFormat(multi)
// @Param        cache_mode  query     string  false  "Cache mode filter: uncached, cached, all (default uncached)"
// @Success      200  {array}   usage.EndpointUsage
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Router       /admin/usage/endpoints [get]
func (h *Handler) UsageByEndpoint(c *echo.Context) error {
	return usageSliceResponse(c, h.usageReader, func(ctx context.Context, params usage.UsageQueryParams) ([]usage.EndpointUsage, error) {
		rows, err := h.usageReader.GetUsageByEndpoint(ctx, params)
		for i := range rows {
			rows[i].CachedInputCost = usage.EstimateCachedInputCost(rows[i].CachedTokensByPricing, h.pricingResolver)
		}
		return rows, err
	})
}

// UsageBreakdown handles GET /admin/usage/breakdown
//
// @Summary      Get a two-dimension usage breakdown
// @Description  Pivots the filtered usage by a row and an optional column dimension. Keys rank by the metric; those past limit fold into a trailing "other" key. Period keys follow interval and are never folded. A request with several labels counts once per label.
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        rows            query     string  true   "Row dimension: model, provider, user_path, label, endpoint, auth_key, period"
// @Param        columns         query     string  false  "Column dimension (same values, different from rows); omit or none for one column"
// @Param        metric          query     string  false  "Ranking metric for the top-N cut: cost, tokens, requests (default cost)"
// @Param        limit           query     int     false  "Keys kept per dimension before the rest fold into other (default 10, max 50)"
// @Param        user_path_depth query     int     false  "Group user paths by their first N segments (0 keeps full paths, max 16)"
// @Param        days        query     int     false  "Number of days (default 30)"
// @Param        start_date  query     string  false  "Start date (YYYY-MM-DD)"
// @Param        end_date    query     string  false  "End date (YYYY-MM-DD)"
// @Param        interval    query     string  false  "Period grouping: daily, weekly, monthly, yearly (default daily)"
// @Param        model       query     []string  false  "Filter by exact model names; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        provider    query     []string  false  "Filter by provider names or types; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        label       query     []string  false  "Filter by request labels (exact match); repeat for several"  collectionFormat(multi)
// @Param        endpoint    query     []string  false  "Filter by exact request endpoints, e.g. /v1/chat/completions,/v1/messages; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        operation   query     string  false  "Filter by comma-separated operations, e.g. chat_completions,embeddings"
// @Param        session_id  query     string  false  "Filter by exact detected session ID"
// @Param        auth_key_id query     []string  false  "Filter by managed auth key IDs; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        user_path   query     []string  false  "Filter by tracked user path subtrees; repeat for several"  collectionFormat(multi)
// @Param        cache_mode  query     string  false  "Cache mode filter: uncached, cached, all (default uncached)"
// @Success      200  {object}  usage.UsageBreakdown
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Router       /admin/usage/breakdown [get]
func (h *Handler) UsageBreakdown(c *echo.Context) error {
	baseParams, err := parseUsageParams(c)
	if err != nil {
		return handleError(c, err)
	}
	params := usage.UsageBreakdownParams{
		UsageQueryParams: baseParams,
		Rows:             usage.BreakdownDimension(c.QueryParam("rows")),
		Columns:          usage.BreakdownDimension(c.QueryParam("columns")),
		Metric:           usage.BreakdownMetric(strings.TrimSpace(c.QueryParam("metric"))),
	}
	if params.Limit, err = optionalIntQueryParam(c, "limit"); err != nil {
		return handleError(c, err)
	}
	if params.UserPathDepth, err = optionalIntQueryParam(c, "user_path_depth"); err != nil {
		return handleError(c, err)
	}
	params, err = usage.NormalizeUsageBreakdownParams(params)
	if err != nil {
		return handleError(c, err)
	}

	if h.usageReader == nil {
		return c.JSON(http.StatusOK, usage.UsageBreakdown{
			RowDimension: params.Rows, ColumnDimension: params.Columns, Metric: params.Metric,
			Rows: []usage.BreakdownKey{}, Columns: []usage.BreakdownKey{}, Cells: []usage.BreakdownCell{},
		})
	}
	result, err := h.usageReader.GetUsageBreakdown(c.Request().Context(), params)
	if err != nil {
		return handleError(c, err)
	}
	if result == nil {
		result = &usage.UsageBreakdown{RowDimension: params.Rows, ColumnDimension: params.Columns, Metric: params.Metric}
	}
	return c.JSON(http.StatusOK, result)
}

// optionalIntQueryParam parses an optional integer query parameter; an
// absent value is zero.
func optionalIntQueryParam(c *echo.Context, name string) (int, error) {
	raw := strings.TrimSpace(c.QueryParam(name))
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, core.NewInvalidRequestError("invalid "+name+", expected integer", err)
	}
	return value, nil
}

// UsageBySession handles GET /admin/usage/sessions
//
// @Summary      Get usage breakdown by detected session
// @Description  Returns a bounded page of request, token, and cost aggregates
// @Description  for detected, user-path-scoped sessions. Requests and tokens
// @Description  include local-cache hits; costs represent provider spend only.
// @Description  Usage without a detected session is omitted.
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        days        query     int     false  "Number of days (default 30)"
// @Param        start_date  query     string  false  "Start date (YYYY-MM-DD)"
// @Param        end_date    query     string  false  "End date (YYYY-MM-DD)"
// @Param        model       query     []string  false  "Filter by exact model names; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        provider    query     []string  false  "Filter by provider names or types; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        label       query     []string  false  "Filter by request labels (exact match); repeat for several"  collectionFormat(multi)
// @Param        endpoint    query     []string  false  "Filter by exact request endpoints, e.g. /v1/chat/completions,/v1/messages; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        operation   query     string  false  "Filter by comma-separated operations, e.g. chat_completions,embeddings"
// @Param        session_id  query     string  false  "Filter by exact detected session ID"
// @Param        auth_key_id query     []string  false  "Filter by managed auth key IDs; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        user_path   query     []string  false  "Filter by tracked user path subtrees; repeat for several"  collectionFormat(multi)
// @Param        limit       query     int     false  "Page size (default 50, max 200)"
// @Param        offset      query     int     false  "Offset for pagination"
// @Success      200  {object}  usage.SessionUsageResult
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Router       /admin/usage/sessions [get]
func (h *Handler) UsageBySession(c *echo.Context) error {
	baseParams, err := parseUsageParams(c)
	if err != nil {
		return handleError(c, err)
	}
	params := usage.SessionUsageParams{UsageQueryParams: baseParams}
	if raw := c.QueryParam("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit <= 0 || limit > maxSessionUsageLimit {
			return handleError(c, core.NewInvalidRequestError("invalid limit parameter: limit must be between 1 and 200", nil))
		}
		params.Limit = limit
	}
	if raw := c.QueryParam("offset"); raw != "" {
		offset, err := strconv.Atoi(raw)
		if err != nil || offset < 0 {
			return handleError(c, core.NewInvalidRequestError("invalid offset, expected non-negative integer", nil))
		}
		params.Offset = offset
	}
	if params.Limit == 0 {
		params.Limit = defaultSessionUsageLimit
	}

	if h.usageReader == nil {
		return c.JSON(http.StatusOK, usage.SessionUsageResult{
			Entries: []usage.SessionUsage{}, Limit: params.Limit, Offset: params.Offset,
		})
	}
	result, err := h.usageReader.GetUsageBySession(c.Request().Context(), params)
	if err != nil {
		return handleError(c, err)
	}
	if result == nil {
		result = &usage.SessionUsageResult{Limit: params.Limit, Offset: params.Offset}
	}
	// Keep the paging envelope authoritative even if a reader omits it.
	result.Limit = params.Limit
	result.Offset = params.Offset
	if result.Entries == nil {
		result.Entries = []usage.SessionUsage{}
	}
	return c.JSON(http.StatusOK, result)
}

// UsageLog handles GET /admin/usage/log
//
// @Summary      Get paginated usage log entries
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        days        query     int     false  "Number of days (default 30)"
// @Param        start_date  query     string  false  "Start date (YYYY-MM-DD)"
// @Param        end_date    query     string  false  "End date (YYYY-MM-DD)"
// @Param        model       query     []string  false  "Filter by exact model names; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        provider    query     []string  false  "Filter by provider names or types; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        label       query     []string  false  "Filter by request labels (exact match); repeat for several"  collectionFormat(multi)
// @Param        endpoint    query     []string  false  "Filter by exact request endpoints, e.g. /v1/chat/completions,/v1/messages; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        operation   query     string  false  "Filter by comma-separated operations, e.g. chat_completions,embeddings"
// @Param        user_path   query     []string  false  "Filter by tracked user path subtrees; repeat for several"  collectionFormat(multi)
// @Param        cache_mode  query     string  false  "Cache mode filter: uncached, cached, all (default uncached)"
// @Param        session_id  query     string  false  "Filter by exact detected session ID"
// @Param        auth_key_id query     []string  false  "Filter by managed auth key IDs; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        search      query     string  false  "Search across model, provider, endpoint, request_id, provider_id, session_id"
// @Param        limit       query     int     false  "Page size (default 50, max 200)"
// @Param        offset      query     int     false  "Offset for pagination"
// @Success      200  {object}  usage.UsageLogResult
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Router       /admin/usage/log [get]
func (h *Handler) UsageLog(c *echo.Context) error {
	// Validate request shape before the disabled-reader fast path so callers
	// always get a 400 for malformed inputs, regardless of wiring.
	baseParams, err := parseUsageParams(c)
	if err != nil {
		return handleError(c, err)
	}

	params := usage.UsageLogParams{
		UsageQueryParams: baseParams,
		Search:           c.QueryParam("search"),
	}

	if l := c.QueryParam("limit"); l != "" {
		parsed, err := strconv.Atoi(l)
		if err != nil || parsed <= 0 {
			return handleError(c, core.NewInvalidRequestError("invalid limit, expected positive integer", nil))
		}
		if parsed > maxUsageLogLimit {
			return handleError(c, core.NewInvalidRequestError("invalid limit parameter: limit must be between 1 and 200", nil))
		}
		params.Limit = parsed
	}
	if o := c.QueryParam("offset"); o != "" {
		parsed, err := strconv.Atoi(o)
		if err != nil || parsed < 0 {
			return handleError(c, core.NewInvalidRequestError("invalid offset, expected non-negative integer", nil))
		}
		params.Offset = parsed
	}

	if h.usageReader == nil {
		// Echo the effective pagination so the response matches the enabled-reader
		// contract. Returning limit:0 here would make the client send limit=0 on
		// its next request, which fails validation above with a 400.
		limit := params.Limit
		if limit <= 0 {
			limit = defaultUsageLogLimit
		}
		return c.JSON(http.StatusOK, usage.UsageLogResult{
			Entries: []usage.UsageLogEntry{},
			Limit:   limit,
			Offset:  params.Offset,
		})
	}

	asOf := time.Now().UnixMicro()
	result, err := h.usageReader.GetUsageLog(c.Request().Context(), params)
	if err != nil {
		return handleError(c, err)
	}
	if result == nil {
		result = &usage.UsageLogResult{Entries: []usage.UsageLogEntry{}}
	}
	if result.Entries == nil {
		result.Entries = []usage.UsageLogEntry{}
	}
	for i := range result.Entries {
		usage.EnrichUsageLogEntry(&result.Entries[i])
	}
	result.AsOf = asOf

	return c.JSON(http.StatusOK, result)
}

// RecalculateUsagePricing handles POST /admin/usage/recalculate-pricing.
//
// @Summary      Recalculate stored usage costs from current model pricing metadata
// @Tags         admin
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        request  body      recalculatePricingRequest       true  "Recalculation filters and confirmation"
// @Success      200      {object}  usage.RecalculatePricingResult
// @Failure      400      {object}  core.GatewayError
// @Failure      401      {object}  core.GatewayError
// @Failure      403      {object}  core.GatewayError
// @Failure      500      {object}  core.GatewayError
// @Failure      503      {object}  core.GatewayError
// @Router       /admin/usage/recalculate-pricing [post]
func (h *Handler) RecalculateUsagePricing(c *echo.Context) error {
	if h.usageRecalculator == nil {
		return handleError(c, featureUnavailableError("usage pricing recalculation is unavailable"))
	}
	if h.pricingResolver == nil {
		return handleError(c, featureUnavailableError("model pricing metadata is unavailable"))
	}

	var req recalculatePricingRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	if strings.TrimSpace(strings.ToLower(req.confirmationValue())) != "recalculate" {
		return handleError(c, core.NewInvalidRequestError("confirmation must be recalculate", nil))
	}

	params, err := h.recalculatePricingParams(c, req)
	if err != nil {
		return handleError(c, err)
	}

	// A recalculation rewrites every matching usage row, which on a large
	// table outlasts the server-wide write timeout.
	clearWriteDeadline(c)

	h.pricingMu.Lock()
	defer h.pricingMu.Unlock()

	result, err := h.usageRecalculator.RecalculatePricing(c.Request().Context(), params, h.pricingResolver)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return handleError(c, err)
		}
		if gatewayErr, ok := errors.AsType[*core.GatewayError](err); ok {
			return handleError(c, gatewayErr)
		}
		return handleError(c, core.NewProviderError("usage", http.StatusInternalServerError, "failed to recalculate usage pricing", err))
	}
	return c.JSON(http.StatusOK, result)
}

// CacheOverview handles GET /admin/cache/overview
//
// @Summary      Get cached-only usage overview
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        days        query     int     false  "Number of days (default 30)"
// @Param        start_date  query     string  false  "Start date (YYYY-MM-DD)"
// @Param        end_date    query     string  false  "End date (YYYY-MM-DD)"
// @Param        interval    query     string  false  "Grouping interval: daily, weekly, monthly, yearly (default daily)"
// @Param        model       query     []string  false  "Filter by exact model names; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        provider    query     []string  false  "Filter by provider names or types; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        label       query     []string  false  "Filter by request labels (exact match); repeat for several"  collectionFormat(multi)
// @Param        endpoint    query     []string  false  "Filter by exact request endpoints, e.g. /v1/chat/completions,/v1/messages; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        operation   query     string  false  "Filter by comma-separated operations, e.g. chat_completions,embeddings"
// @Param        session_id  query     string  false  "Filter by exact detected session ID"
// @Param        auth_key_id query     []string  false  "Filter by managed auth key IDs; repeat or comma-separate for several"  collectionFormat(multi)
// @Param        user_path   query     []string  false  "Filter by tracked user path subtrees; repeat for several"  collectionFormat(multi)
// @Param        cache_mode  query     string  false  "Cache mode filter: uncached, cached, all (cache overview always uses cached mode)"
// @Success      200  {object}  usage.CacheOverview
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Failure      503  {object}  core.GatewayError
// @Router       /admin/cache/overview [get]
func (h *Handler) CacheOverview(c *echo.Context) error {
	// Feature-gate check stays first: this endpoint is conceptually unavailable
	// when cache analytics is off, and the response shape (503) communicates
	// that to the dashboard.
	if strings.TrimSpace(h.runtimeConfig.CacheEnabled) != "on" {
		return handleError(c, featureUnavailableError("cache analytics is unavailable"))
	}

	// Validate request shape before the disabled-reader fast path so callers
	// always get a 400 for malformed inputs, regardless of wiring.
	params, err := parseUsageParams(c)
	if err != nil {
		return handleError(c, err)
	}

	if h.usageReader == nil {
		return c.JSON(http.StatusOK, usage.CacheOverview{
			Daily: []usage.CacheOverviewDaily{},
		})
	}

	overview, err := h.usageReader.GetCacheOverview(c.Request().Context(), params)
	if err != nil {
		return handleError(c, err)
	}
	if overview == nil {
		overview = &usage.CacheOverview{}
	}
	if overview.Daily == nil {
		overview.Daily = []usage.CacheOverviewDaily{}
	}

	return c.JSON(http.StatusOK, overview)
}

// TokenThroughput handles GET /admin/usage/throughput.
//
// @Summary      Get the live token-throughput window
// @Description  Returns a fixed, trailing window of token-volume buckets
// @Description  (input / output / prompt-cached / locally-cached) at the
// @Description  requested granularity, for the overview live chart.
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        granularity  query     string  true   "Bucket granularity: second, minute, hour, day"
// @Success      200  {object}  usage.TokenThroughput
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Router       /admin/usage/throughput [get]
func (h *Handler) TokenThroughput(c *echo.Context) error {
	gran, err := usage.ParseThroughputGranularity(c.QueryParam("granularity"))
	if err != nil {
		return handleError(c, core.NewInvalidRequestError(err.Error(), nil))
	}

	now := time.Now().UTC()
	// Align buckets to the dashboard's timezone so day buckets start at local
	// midnight (matching the Daily chart), not UTC.
	_, location := dashboardTimeZone(c)
	if location == nil {
		location = time.UTC
	}
	_, offsetSeconds := now.In(location).Zone()
	offset := int64(offsetSeconds)

	if h.usageReader == nil {
		return c.JSON(http.StatusOK, usage.EmptyTokenThroughput(gran, now, offset))
	}

	result, err := h.usageReader.GetTokenThroughput(c.Request().Context(), gran, now, offset)
	if err != nil {
		return handleError(c, err)
	}
	if result == nil {
		result = usage.EmptyTokenThroughput(gran, now, offset)
	}
	return c.JSON(http.StatusOK, result)
}

type recalculatePricingRequest struct {
	Days         int    `json:"days,omitempty"`
	StartDate    string `json:"start_date,omitempty"`
	EndDate      string `json:"end_date,omitempty"`
	UserPath     string `json:"user_path,omitempty"`
	Selector     string `json:"selector,omitempty"`
	Confirmation string `json:"confirmation"`
	Confirm      string `json:"confirm,omitempty"`
}

func (r recalculatePricingRequest) confirmationValue() string {
	if strings.TrimSpace(r.Confirmation) != "" {
		return r.Confirmation
	}
	return r.Confirm
}

func (h *Handler) recalculatePricingParams(c *echo.Context, req recalculatePricingRequest) (usage.RecalculatePricingParams, error) {
	baseParams, err := recalculatePricingDateParams(c, req)
	if err != nil {
		return usage.RecalculatePricingParams{}, err
	}

	userPath, err := normalizeUserPathQueryParam("user_path", req.UserPath)
	if err != nil {
		return usage.RecalculatePricingParams{}, err
	}
	baseParams.UserPath = userPath
	baseParams.CacheMode = usage.CacheModeAll

	provider, model, err := h.recalculatePricingSelector(req.Selector)
	if err != nil {
		return usage.RecalculatePricingParams{}, err
	}
	baseParams.Provider = provider
	baseParams.Model = model

	return usage.RecalculatePricingParams{UsageQueryParams: baseParams, Billing: h.billing}, nil
}

func recalculatePricingDateParams(c *echo.Context, req recalculatePricingRequest) (usage.UsageQueryParams, error) {
	var params usage.UsageQueryParams

	timeZone, location := dashboardTimeZone(c)
	params.TimeZone = timeZone

	now := timeNow().In(location)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, location)

	start, end, err := usage.BuildDateRange(strings.TrimSpace(req.StartDate), strings.TrimSpace(req.EndDate), usage.NormalizeDateRangeDays(req.Days), location, today)
	if err != nil {
		return params, err
	}
	params.StartDate = start
	params.EndDate = end
	return params, nil
}

func (h *Handler) recalculatePricingSelector(raw string) (provider, model string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", nil
	}

	if h.virtualModels != nil {
		selector, changed, err := h.virtualModels.ResolveStaticSelector(core.NewRequestedModelSelector(raw, ""))
		if err != nil {
			return "", "", core.NewInvalidRequestError("invalid selector: "+err.Error(), err)
		}
		if changed {
			return selector.Provider, selector.Model, nil
		}
	}

	selector, err := core.ParseModelSelector(raw, "")
	if err != nil {
		return "", "", core.NewInvalidRequestError("invalid selector: "+err.Error(), err)
	}
	if selector.Provider == "" {
		return "", "", core.NewInvalidRequestError("invalid selector: provider/model or alias is required", nil)
	}
	return selector.Provider, selector.Model, nil
}
