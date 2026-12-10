package admin

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/budget"
	"github.com/enterpilot/gomodel/internal/core"
)

// ListBudgets handles GET /admin/budgets.
//
// @Summary      List budgets with current status
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Success      200  {object}  budgetListResponse
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Failure      503  {object}  core.GatewayError
// @Router       /admin/budgets [get]
func (h *Handler) ListBudgets(c *echo.Context) error {
	if h.budgets == nil {
		return handleError(c, featureUnavailableError("budgets feature is unavailable"))
	}
	now := time.Now().UTC()
	statuses, err := h.budgets.Statuses(c.Request().Context(), now)
	if err != nil {
		return handleError(c, budgetServiceError("failed to list budgets", err))
	}
	statuses = scopedBudgetStatuses(requestScope(c), statuses)
	alerts := h.budgets.AlertSettings()
	return c.JSON(http.StatusOK, budgetListResponse{
		Budgets:    budgetStatusResponses(statuses, now),
		Alerts:     budgetAlertsResponse{Enabled: alerts.Enabled, DefaultThresholds: alerts.DefaultThresholds},
		ServerTime: now,
	})
}

// UpsertBudget handles PUT /admin/budgets.
// @Summary      Create or update one budget
// @Tags         admin
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        budget     body      upsertBudgetRequest  true  "Budget key and amount"
// @Success      200        {object}  budgetListResponse
// @Failure      400        {object}  core.GatewayError
// @Failure      401        {object}  core.GatewayError
// @Failure      403        {object}  core.GatewayError
// @Failure      503        {object}  core.GatewayError
// @Router       /admin/budgets [put]
func (h *Handler) UpsertBudget(c *echo.Context) error {
	if h.budgets == nil {
		return handleError(c, featureUnavailableError("budgets feature is unavailable"))
	}
	var req upsertBudgetRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	if req.PerChild && !h.quotaTemplates {
		return handleError(c, quotaTemplatesUnavailableError())
	}
	costBasis, err := budget.NormalizeCostBasis(req.CostBasis)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError(err.Error(), err))
	}
	scope, subject, periodSeconds, err := budgetRequestKey(req.Scope, req.Subject, req.UserPath, req.BudgetKey)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError(err.Error(), err))
	}
	if err := requireScopedSubject(c, scope == budget.ScopeUserPath, subject); err != nil {
		return handleError(c, err)
	}
	item, err := budget.NormalizeBudget(budget.Budget{
		Scope:           scope,
		Subject:         subject,
		PerChild:        req.PerChild,
		CostBasis:       costBasis,
		PeriodSeconds:   periodSeconds,
		Amount:          req.Amount,
		AlertThresholds: req.AlertThresholds,
		Source:          budget.SourceManual,
	})
	if err != nil {
		return handleError(c, core.NewInvalidRequestError(err.Error(), err))
	}
	// A budget already stored as billed keeps its basis while billed budgets
	// are unavailable, so the dashboard can still edit its amount.
	if item.CostBasis == budget.CostBasisBilled && !h.budgets.StoredAsBilled(item.Scope, item.Subject, item.PeriodSeconds) {
		if !h.billedBudgets {
			return handleError(c, billedBudgetsUnavailableError())
		}
		if !h.billing.Enabled {
			return handleError(c, billedBudgetsMarkupsDisabledError())
		}
	}
	if err := h.budgets.UpsertBudgets(c.Request().Context(), []budget.Budget{item}); err != nil {
		return handleError(c, budgetServiceError("failed to save budget", err))
	}
	return respondAsReader(c, ext.AdminBudgetsRead, h.ListBudgets)
}

// DeleteBudget handles DELETE /admin/budgets.
// @Summary      Delete one budget
// @Tags         admin
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        budget     body      deleteBudgetRequest  true  "Budget key"
// @Success      200        {object}  budgetListResponse
// @Failure      400        {object}  core.GatewayError
// @Failure      401        {object}  core.GatewayError
// @Failure      403        {object}  core.GatewayError
// @Failure      503        {object}  core.GatewayError
// @Router       /admin/budgets [delete]
//
//nolint:dupl // structurally similar to DeleteRateLimit but operates on different types and services.
func (h *Handler) DeleteBudget(c *echo.Context) error {
	if h.budgets == nil {
		return handleError(c, featureUnavailableError("budgets feature is unavailable"))
	}
	var req deleteBudgetRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	scope, subject, periodSeconds, err := budgetRequestKey(req.Scope, req.Subject, req.UserPath, req.BudgetKey)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError(err.Error(), err))
	}
	if err := requireScopedSubject(c, scope == budget.ScopeUserPath, subject); err != nil {
		return handleError(c, err)
	}
	if err := h.budgets.DeleteBudget(c.Request().Context(), scope, subject, periodSeconds); err != nil {
		return handleError(c, budgetServiceError("failed to delete budget", err))
	}
	return respondAsReader(c, ext.AdminBudgetsRead, h.ListBudgets)
}

// BudgetSettings handles GET /admin/budgets/settings.
// @Summary      Get budget reset settings
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Success      200  {object}  budget.Settings
// @Failure      401  {object}  core.GatewayError
// @Failure      403  {object}  core.GatewayError
// @Failure      503  {object}  core.GatewayError
// @Router       /admin/budgets/settings [get]
func (h *Handler) BudgetSettings(c *echo.Context) error {
	if h.budgets == nil {
		return handleError(c, featureUnavailableError("budgets feature is unavailable"))
	}
	return c.JSON(http.StatusOK, h.budgets.Settings())
}

// UpdateBudgetSettings handles PUT /admin/budgets/settings.
// @Summary      Update budget reset settings
// @Tags         admin
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        settings  body      updateBudgetSettingsRequest  true  "Budget reset settings"
// @Success      200       {object}  budget.Settings
// @Failure      400       {object}  core.GatewayError
// @Failure      401       {object}  core.GatewayError
// @Failure      403       {object}  core.GatewayError
// @Failure      503       {object}  core.GatewayError
// @Router       /admin/budgets/settings [put]
func (h *Handler) UpdateBudgetSettings(c *echo.Context) error {
	if h.budgets == nil {
		return handleError(c, featureUnavailableError("budgets feature is unavailable"))
	}
	var req updateBudgetSettingsRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	settings := req.apply(h.budgets.Settings())
	if err := budget.ValidateSettings(settings); err != nil {
		return handleError(c, core.NewInvalidRequestError(err.Error(), err))
	}
	saved, err := h.budgets.SaveSettings(c.Request().Context(), settings)
	if err != nil {
		return handleError(c, budgetServiceError("failed to save budget settings", err))
	}
	return c.JSON(http.StatusOK, saved)
}

// ResetBudget handles POST /admin/budgets/reset-one.
// @Summary      Reset one budget period
// @Tags         admin
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        budget  body      resetBudgetRequest  true  "Budget key"
// @Success      200     {object}  budgetListResponse
// @Failure      400     {object}  core.GatewayError
// @Failure      401     {object}  core.GatewayError
// @Failure      403     {object}  core.GatewayError
// @Failure      503     {object}  core.GatewayError
// @Router       /admin/budgets/reset-one [post]
func (h *Handler) ResetBudget(c *echo.Context) error {
	if h.budgets == nil {
		return handleError(c, featureUnavailableError("budgets feature is unavailable"))
	}
	var req resetBudgetRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	// The reset request spells the period flat rather than under budget_key.
	periodSeconds, err := budgetRequestPeriodSeconds(req.Period, req.PeriodSeconds)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError(err.Error(), err))
	}
	scope, subject, err := budgetRequestSubject(req.Scope, req.Subject, req.UserPath)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError(err.Error(), err))
	}
	if err := requireScopedSubject(c, scope == budget.ScopeUserPath, subject); err != nil {
		return handleError(c, err)
	}
	if err := h.budgets.ResetBudget(c.Request().Context(), scope, subject, periodSeconds, time.Now().UTC()); err != nil {
		return handleError(c, budgetServiceError("failed to reset budget", err))
	}
	return respondAsReader(c, ext.AdminBudgetsRead, h.ListBudgets)
}

// ResetBudgets handles POST /admin/budgets/reset.
// @Summary      Reset all budget periods
// @Tags         admin
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        confirmation  body      resetBudgetsRequest  true  "Reset confirmation"
// @Success      200           {object}  resetBudgetsResponse
// @Failure      400           {object}  core.GatewayError
// @Failure      401           {object}  core.GatewayError
// @Failure      403           {object}  core.GatewayError
// @Failure      503           {object}  core.GatewayError
// @Router       /admin/budgets/reset [post]
func (h *Handler) ResetBudgets(c *echo.Context) error {
	if h.budgets == nil {
		return handleError(c, featureUnavailableError("budgets feature is unavailable"))
	}
	var req resetBudgetsRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	if strings.TrimSpace(strings.ToLower(req.confirmationValue())) != "reset" {
		return handleError(c, core.NewInvalidRequestError("confirmation must be reset", nil))
	}
	if err := h.budgets.ResetAll(c.Request().Context(), time.Now().UTC()); err != nil {
		return handleError(c, budgetServiceError("failed to reset budgets", err))
	}
	return c.JSON(http.StatusOK, resetBudgetsResponse{Status: "ok"})
}

type budgetListResponse struct {
	Budgets []budgetStatusResponse `json:"budgets"`
	// Alerts describes soft budget alerts for the deployment.
	Alerts     budgetAlertsResponse `json:"alerts"`
	ServerTime time.Time            `json:"server_time"`
}

type budgetAlertsResponse struct {
	// Enabled reports that an alert destination exists (a webhook under
	// budgets.alerts.webhooks, or a registered alert sink), so thresholds are
	// evaluated. Without one no alert is ever raised.
	Enabled bool `json:"enabled"`
	// DefaultThresholds are the alert thresholds, as percentages of the
	// amount, of every budget without alert_thresholds of its own.
	DefaultThresholds []int `json:"default_thresholds"`
}

type budgetStatusResponse struct {
	Scope     string `json:"scope"`
	Subject   string `json:"subject"`
	PerChild  bool   `json:"per_child"`
	CostBasis string `json:"cost_basis" enums:"provider,billed"`
	// EnforcedCostBasis names the spend Spent measures. It is provider for a
	// billed budget while billed budgets are unavailable (no billing
	// entitlement or markups disabled); cost_basis keeps the stored basis.
	EnforcedCostBasis string     `json:"enforced_cost_basis" enums:"provider,billed"`
	EffectiveSubject  string     `json:"effective_subject,omitempty"`
	UserPath          string     `json:"user_path,omitempty"`
	PeriodSeconds     int64      `json:"period_seconds"`
	PeriodLabel       string     `json:"period_label"`
	Amount            float64    `json:"amount"`
	Source            string     `json:"source,omitempty"`
	LastResetAt       *time.Time `json:"last_reset_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	PeriodStart       time.Time  `json:"period_start"`
	PeriodEnd         time.Time  `json:"period_end"`
	Spent             float64    `json:"spent"`
	HasUsage          bool       `json:"has_usage"`
	Remaining         float64    `json:"remaining"`
	UsageRatio        float64    `json:"usage_ratio"`
	PeriodRatio       float64    `json:"period_ratio"`
	// AlertThresholds are this budget's own alert thresholds, as percentages
	// of the amount. Omitted when it uses alerts.default_thresholds.
	AlertThresholds []int `json:"alert_thresholds,omitempty"`
	// ProjectedSpend is the spend the period ends on at the rate seen so far
	// (spent / period_ratio). Omitted while less than 5% of the period has
	// elapsed, and for a per-child template.
	ProjectedSpend *float64 `json:"projected_spend,omitempty"`
	// ProjectedExhaustionAt is when the budget runs out at that rate. Omitted
	// when the budget lasts the period or is already spent.
	ProjectedExhaustionAt *time.Time `json:"projected_exhaustion_at,omitempty"`
}

type upsertBudgetRequest struct {
	Scope     string            `json:"scope"`
	Subject   string            `json:"subject"`
	UserPath  string            `json:"user_path"`
	BudgetKey *budgetKeyRequest `json:"budget_key"`
	Amount    float64           `json:"amount"`
	PerChild  bool              `json:"per_child"`
	// CostBasis selects the spend the amount limits: provider (default) or
	// billed (provider cost plus markup, including billed cache hits). billed
	// requires PRICING_MARKUPS_ENABLED and a GoModel Pro license with the
	// billing entitlement.
	CostBasis string `json:"cost_basis,omitempty" enums:"provider,billed"`
	// AlertThresholds overrides the default alert thresholds for this budget:
	// percentages of the amount, each 1-100. Empty or omitted uses the
	// defaults.
	AlertThresholds []int `json:"alert_thresholds,omitempty"`
}

type deleteBudgetRequest struct {
	Scope     string            `json:"scope"`
	Subject   string            `json:"subject"`
	UserPath  string            `json:"user_path"`
	BudgetKey *budgetKeyRequest `json:"budget_key"`
}

type budgetKeyRequest struct {
	Period        string `json:"period,omitempty"`
	PeriodSeconds int64  `json:"period_seconds,omitempty"`
}

type resetBudgetRequest struct {
	Scope         string `json:"scope"`
	Subject       string `json:"subject"`
	UserPath      string `json:"user_path"`
	Period        string `json:"period,omitempty"`
	PeriodSeconds int64  `json:"period_seconds,omitempty"`
}

type updateBudgetSettingsRequest struct {
	DailyResetHour     *int `json:"daily_reset_hour"`
	DailyResetMinute   *int `json:"daily_reset_minute"`
	WeeklyResetWeekday *int `json:"weekly_reset_weekday"`
	WeeklyResetHour    *int `json:"weekly_reset_hour"`
	WeeklyResetMinute  *int `json:"weekly_reset_minute"`
	MonthlyResetDay    *int `json:"monthly_reset_day"`
	MonthlyResetHour   *int `json:"monthly_reset_hour"`
	MonthlyResetMinute *int `json:"monthly_reset_minute"`
}

func (r updateBudgetSettingsRequest) apply(settings budget.Settings) budget.Settings {
	if r.DailyResetHour != nil {
		settings.DailyResetHour = *r.DailyResetHour
	}
	if r.DailyResetMinute != nil {
		settings.DailyResetMinute = *r.DailyResetMinute
	}
	if r.WeeklyResetWeekday != nil {
		settings.WeeklyResetWeekday = *r.WeeklyResetWeekday
	}
	if r.WeeklyResetHour != nil {
		settings.WeeklyResetHour = *r.WeeklyResetHour
	}
	if r.WeeklyResetMinute != nil {
		settings.WeeklyResetMinute = *r.WeeklyResetMinute
	}
	if r.MonthlyResetDay != nil {
		settings.MonthlyResetDay = *r.MonthlyResetDay
	}
	if r.MonthlyResetHour != nil {
		settings.MonthlyResetHour = *r.MonthlyResetHour
	}
	if r.MonthlyResetMinute != nil {
		settings.MonthlyResetMinute = *r.MonthlyResetMinute
	}
	return settings
}

type resetBudgetsRequest struct {
	Confirmation string `json:"confirmation"`
	Confirm      string `json:"confirm,omitempty"`
}

func (r resetBudgetsRequest) confirmationValue() string {
	if strings.TrimSpace(r.Confirmation) != "" {
		return r.Confirmation
	}
	return r.Confirm
}

type resetBudgetsResponse struct {
	Status string `json:"status"`
}

func budgetStatusResponses(statuses []budget.CheckResult, now time.Time) []budgetStatusResponse {
	if len(statuses) == 0 {
		return []budgetStatusResponse{}
	}
	responses := make([]budgetStatusResponse, 0, len(statuses))
	for _, status := range statuses {
		item := status.Budget
		response := budgetStatusResponse{
			Scope:             string(item.Scope),
			Subject:           item.Subject,
			PerChild:          item.PerChild,
			CostBasis:         string(item.CostBasis),
			EnforcedCostBasis: string(item.EnforcedBasis()),
			EffectiveSubject:  item.EffectiveSubject,
			PeriodSeconds:     item.PeriodSeconds,
			PeriodLabel:       budget.PeriodLabel(item.PeriodSeconds),
			Amount:            item.Amount,
			Source:            item.Source,
			LastResetAt:       item.LastResetAt,
			CreatedAt:         item.CreatedAt,
			UpdatedAt:         item.UpdatedAt,
			PeriodStart:       status.PeriodStart,
			PeriodEnd:         status.PeriodEnd,
			Spent:             status.Spent,
			HasUsage:          status.HasUsage,
			Remaining:         status.Remaining,
			UsageRatio:        status.UsageRatio(),
			PeriodRatio:       status.PeriodRatio(now),
			AlertThresholds:   item.AlertThresholds,
		}
		if projection, ok := status.Projection(now); ok {
			response.ProjectedSpend = &projection.Spend
			response.ProjectedExhaustionAt = projection.ExhaustionAt
		}
		// Convenience duplicate: user-path budgets keep the natural spelling.
		if item.Scope == budget.ScopeUserPath {
			response.UserPath = item.Subject
		}
		responses = append(responses, response)
	}
	return responses
}

// budgetRequestSubject resolves which budget a request names. The subject may
// arrive as `subject` (any scope) or as `user_path` (the natural spelling for
// user-path budgets); scope defaults to user_path.
func budgetRequestSubject(rawScope, rawSubject, rawUserPath string) (budget.Scope, string, error) {
	scope, err := budget.NormalizeScope(rawScope)
	if err != nil {
		return "", "", err
	}
	rawSubject = strings.TrimSpace(rawSubject)
	if rawSubject == "" {
		if scope != budget.ScopeUserPath && strings.TrimSpace(rawUserPath) != "" {
			return "", "", fmt.Errorf("subject is required for %s budgets; user_path only names user-path budgets", scope)
		}
		rawSubject = rawUserPath
	} else if scope != budget.ScopeUserPath && strings.TrimSpace(rawUserPath) != "" {
		// Silently dropping the conflicting field would mask authoring mistakes.
		return "", "", fmt.Errorf("user_path must not be set alongside subject for %s budgets", scope)
	}
	subject, err := budget.NormalizeSubject(scope, rawSubject)
	if err != nil {
		return "", "", err
	}
	return scope, subject, nil
}

// budgetRequestKey resolves the full budget identity, period included.
func budgetRequestKey(rawScope, rawSubject, rawUserPath string, key *budgetKeyRequest) (budget.Scope, string, int64, error) {
	scope, subject, err := budgetRequestSubject(rawScope, rawSubject, rawUserPath)
	if err != nil {
		return "", "", 0, err
	}
	periodSeconds, err := budgetKeyPeriodSeconds(key)
	if err != nil {
		return "", "", 0, err
	}
	return scope, subject, periodSeconds, nil
}

func budgetKeyPeriodSeconds(key *budgetKeyRequest) (int64, error) {
	if key == nil {
		return 0, errors.New("budget_key is required")
	}
	period := strings.TrimSpace(key.Period)
	hasPeriod := period != ""
	hasPeriodSeconds := key.PeriodSeconds != 0
	if !hasPeriod && !hasPeriodSeconds {
		return 0, errors.New("budget_key.period or budget_key.period_seconds is required")
	}
	if hasPeriod && hasPeriodSeconds {
		return 0, errors.New("set either budget_key.period or budget_key.period_seconds, not both")
	}
	if key.PeriodSeconds < 0 {
		return 0, errors.New("budget_key.period_seconds must be greater than 0")
	}
	return budgetRequestPeriodSeconds(period, key.PeriodSeconds)
}

func budgetRequestPeriodSeconds(period string, periodSeconds int64) (int64, error) {
	if periodSeconds > 0 {
		return periodSeconds, nil
	}
	period = strings.TrimSpace(period)
	if parsed, ok := budget.PeriodSeconds(period); ok {
		return parsed, nil
	}
	if parsed, err := strconv.ParseInt(period, 10, 64); err == nil {
		if parsed <= 0 {
			return 0, errors.New("period_seconds must be greater than 0")
		}
		return parsed, nil
	}
	return 0, errors.New("period must be one of hourly, daily, weekly, monthly or period_seconds must be set")
}

// scopedBudgetStatuses keeps only the user_path budgets a scoped credential
// may see; label and provider budgets are gateway-wide. Global scopes pass through.
func scopedBudgetStatuses(scope core.AccessScope, statuses []budget.CheckResult) []budget.CheckResult {
	if scope.Global() {
		return statuses
	}
	kept := make([]budget.CheckResult, 0, len(statuses))
	for _, status := range statuses {
		if status.Budget.Scope == budget.ScopeUserPath && scope.Allows(status.Budget.Subject) {
			kept = append(kept, status)
		}
	}
	return kept
}
