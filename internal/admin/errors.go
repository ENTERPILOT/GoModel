package admin

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/budget"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/guardrails"
	"github.com/enterpilot/gomodel/internal/pricingoverrides"
	"github.com/enterpilot/gomodel/internal/ratelimit"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
	"github.com/enterpilot/gomodel/internal/workflows"
)

func budgetServiceError(message string, err error) error {
	if errors.Is(err, budget.ErrNotFound) {
		return core.NewNotFoundError("budget not found").WithCode("budget_not_found")
	}
	return core.NewProviderError("budgets", http.StatusServiceUnavailable, message, err)
}

func rateLimitServiceError(message string, err error) error {
	if errors.Is(err, ratelimit.ErrNotFound) {
		return core.NewNotFoundError("rate limit rule not found").WithCode("rate_limit_not_found")
	}
	return core.NewProviderError("ratelimits", http.StatusServiceUnavailable, message, err)
}

func featureUnavailableError(message string) error {
	return core.NewInvalidRequestErrorWithStatus(http.StatusServiceUnavailable, message, nil).
		WithCode("feature_unavailable")
}

func quotaTemplatesUnavailableError() error {
	return core.NewInvalidRequestErrorWithStatus(
		http.StatusForbidden,
		"per-child quota templates require a GoModel Pro quota_templates entitlement",
		nil,
	).WithCode("quota_templates_not_entitled")
}

func invoiceExportUnavailableError() error {
	return core.NewInvalidRequestErrorWithStatus(
		http.StatusForbidden,
		"invoice export requires a GoModel Pro license with the billing entitlement",
		nil,
	).WithCode("invoice_export_not_entitled")
}

// markupsDisabledError reports that a usage view needs billed cost while
// pricing markups are off.
func markupsDisabledError(message string) error {
	return core.NewInvalidRequestErrorWithStatus(http.StatusConflict, message, nil).WithCode("markups_disabled")
}

func billedBudgetsUnavailableError() error {
	return core.NewInvalidRequestErrorWithStatus(
		http.StatusForbidden,
		"budgets on billed cost require a GoModel Pro license with the billing entitlement",
		nil,
	).WithCode("billed_budgets_not_entitled")
}

func billedBudgetsMarkupsDisabledError() error {
	return core.NewInvalidRequestError(
		"budgets on billed cost require pricing markups; set PRICING_MARKUPS_ENABLED=true",
		nil,
	).WithCode("billed_budgets_markups_disabled")
}

func validationWriter(isValidation func(error) bool) func(error) error {
	return func(err error) error {
		if err == nil {
			return nil
		}
		if isValidation(err) {
			return core.NewInvalidRequestError(err.Error(), err)
		}
		return err
	}
}

var workflowWriteError = validationWriter(workflows.IsValidationError)

const codeAuthKeyLastKey = "auth_key_last_key"

// authKeyWriteError surfaces validation errors as 400, and as 409 a refused
// delete of the last stored key and an edit of API access that changed.
func authKeyWriteError(err error) error {
	if errors.Is(err, authkeys.ErrAPIAccessChanged) {
		return core.NewInvalidRequestErrorWithStatus(http.StatusConflict, err.Error(), err).WithCode("api_access_changed")
	}
	if errors.Is(err, authkeys.ErrLastKey) {
		return core.NewInvalidRequestErrorWithStatus(http.StatusConflict, err.Error()+"; create another API key first, or set GOMODEL_MASTER_KEY and restart", err).
			WithCode(codeAuthKeyLastKey)
	}
	return validationWriter(authkeys.IsValidationError)(err)
}

func guardrailWriteError(err error) error {
	if restricted := secretReferenceRestrictedError(err); restricted != nil {
		return restricted
	}
	return validationWriter(guardrails.IsValidationError)(err)
}

const codeSecretReferenceRequiresMasterKey = "secret_reference_requires_master_key"

// secretReferenceRestrictedError turns a save refused for adding or changing
// a secret reference, or changing where one is sent, without the master key
// (config.ErrSecretReferenceRestricted, config.ErrSecretDestinationRestricted)
// into a 403 naming the field and scheme, never the value. It returns nil for
// any other error.
func secretReferenceRestrictedError(err error) error {
	secretErr, ok := errors.AsType[*config.SecretError](err)
	if !ok || !errors.Is(secretErr, config.ErrSecretReferenceRestricted) && !errors.Is(secretErr, config.ErrSecretDestinationRestricted) {
		return nil
	}
	return core.NewPermissionError(secretErr.Error()).WithCode(codeSecretReferenceRequiresMasterKey)
}

// virtualModelWriteError surfaces validation errors as 400 and other failures
// as 502 so the dashboard distinguishes store/provider failures from input issues.
func virtualModelWriteError(err error) error {
	if err == nil {
		return nil
	}
	if virtualmodels.IsValidationError(err) {
		return core.NewInvalidRequestError(err.Error(), err)
	}
	return core.NewProviderError("virtual_models", http.StatusBadGateway, err.Error(), err)
}

func pricingOverrideWriteError(err error) error {
	if err == nil {
		return nil
	}
	if pricingoverrides.IsValidationError(err) {
		return core.NewInvalidRequestError(err.Error(), err)
	}
	return core.NewProviderError("model_pricing_overrides", http.StatusBadGateway, err.Error(), err)
}

func deactivateByID(
	c *echo.Context,
	unavailableErr error,
	idLabel string,
	notFoundErr error,
	notFoundMessage string,
	deactivate func(context.Context, string) error,
	writeError func(error) error,
) error {
	if unavailableErr != nil {
		return handleError(c, unavailableErr)
	}

	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		return handleError(c, core.NewInvalidRequestError(idLabel+" id is required", nil))
	}

	if err := deactivate(c.Request().Context(), id); err != nil {
		if errors.Is(err, notFoundErr) {
			return handleError(c, core.NewNotFoundError(notFoundMessage+id))
		}
		return handleError(c, writeError(err))
	}
	return c.NoContent(http.StatusNoContent)
}

// modelOverrideSelectorMaxLen caps decoded selectors to a sane size; provider
// IDs and model IDs are short identifiers, never essays.
const modelOverrideSelectorMaxLen = 256

// normalizeModelOverrideSelector trims and bounds the selector of a model
// pricing or metadata override; kind names the override in error messages.
func normalizeModelOverrideSelector(kind, selector string) (string, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return "", core.NewInvalidRequestError(kind+" selector is required", nil)
	}
	if len(selector) > modelOverrideSelectorMaxLen {
		return "", core.NewInvalidRequestError(kind+" selector is too long", nil)
	}
	return selector, nil
}
