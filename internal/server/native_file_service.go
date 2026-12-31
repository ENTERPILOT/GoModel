package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/filestore"
	"github.com/enterpilot/gomodel/internal/modelselectors"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

// nativeFileService owns native file orchestration so HTTP handlers can remain
// thin transport adapters.
type nativeFileService struct {
	provider           core.RoutableProvider
	fileStore          filestore.Store
	modelAuthorizer    RequestModelAuthorizer
	exposedModelLister ExposedModelLister
	budgetChecker      BudgetChecker
	rateLimiter        RateLimiter
}

// providerName returns the configured provider instance for a native-file
// provider type, falling back to the type when the router cannot resolve it.
func (s *nativeFileService) providerName(providerType string) string {
	if resolver, ok := s.provider.(core.ProviderTypeNameResolver); ok {
		if providerName := strings.TrimSpace(resolver.GetProviderNameForType(providerType)); providerName != "" {
			return providerName
		}
	}
	return strings.TrimSpace(providerType)
}

// validateWholeProviderAccess checks that the caller holds a provider-wide or
// global grant on the configured provider instance backing providerType.
// Untracked upstream files have no gateway ownership or model binding, so
// reading, listing, or deleting them directly from the shared provider account
// requires whole-provider access.
func (s *nativeFileService) validateWholeProviderAccess(ctx context.Context, providerType string) error {
	if s.modelAuthorizer == nil {
		return nil
	}
	return s.modelAuthorizer.ValidateProviderAccess(ctx, s.providerName(providerType))
}

// validateFileProviderAccess checks that the caller may use providerType for
// gateway-tracked file workflows (uploading a file, or reading/deleting a
// tracked file). Whole-provider access passes immediately; otherwise any
// permitted model on that provider instance suffices so model-scoped keys can
// use /v1/files for Batch and Responses workflows.
func (s *nativeFileService) validateFileProviderAccess(ctx context.Context, providerType string) error {
	if s.modelAuthorizer == nil {
		return nil
	}
	providerType = strings.TrimSpace(providerType)
	providerName := s.providerName(providerType)
	wholeErr := s.modelAuthorizer.ValidateProviderAccess(ctx, providerName)
	if wholeErr == nil {
		return nil
	}
	if s.hasAllowedModelOnProvider(ctx, providerType, providerName) {
		return nil
	}
	if gwErr, ok := errors.AsType[*core.GatewayError](wholeErr); ok && gwErr.HTTPStatusCode() != http.StatusBadRequest {
		return wholeErr
	}
	return core.NewInvalidRequestErrorWithStatus(
		http.StatusBadRequest,
		fmt.Sprintf("provider %q is not available for this API key", providerName),
		nil,
	).WithCode("model_access_denied")
}

func (s *nativeFileService) allowsModel(ctx context.Context, requested core.RequestedModelSelector, selector core.ModelSelector) bool {
	return s.modelAuthorizer.AllowsModel(ctx, requested, selector) &&
		s.modelAuthorizer.ValidateModelAccess(ctx, requested, selector) == nil
}

func (s *nativeFileService) hasAllowedModelOnProvider(ctx context.Context, providerType, providerName string) bool {
	if s.provider != nil {
		if resp, err := s.provider.ListModels(ctx); err == nil && resp != nil {
			for _, model := range resp.Data {
				sel, ok := s.selectorForProviderModel(model.ID, providerType, providerName)
				if ok && s.allowsModel(ctx, core.RequestedModelSelector{}, sel) {
					return true
				}
			}
		}
	}

	if s.exposedModelLister != nil {
		matched := false
		allow := func(source string, target core.ModelSelector) bool {
			if matched || target.Provider != providerName {
				return false
			}
			if s.allowsModel(ctx, core.NewRequestedModelSelector(source, ""), target) {
				matched = true
				return true
			}
			return false
		}
		if scoped, ok := s.exposedModelLister.(UserPathExposedModelLister); ok {
			_ = scoped.ExposedModelsForUserPath(core.UserPathFromContext(ctx), allow)
		} else if filtered, ok := s.exposedModelLister.(FilteredExposedModelLister); ok {
			_ = filtered.ExposedModelsFiltered(allow)
		}
		if matched {
			return true
		}
	}

	for _, entry := range core.GetCredentialAllowedModels(ctx) {
		entryProvider, entryModel := modelselectors.ParseStoredParts(entry)
		if entryModel == "" {
			continue
		}
		switch {
		case entryProvider == providerName:
			sel := core.ModelSelector{Provider: providerName, Model: entryModel}
			if s.allowsModel(ctx, core.RequestedModelSelector{}, sel) {
				return true
			}
		case entryProvider == "" && s.provider != nil:
			if sel, ok := s.selectorForProviderModel(entryModel, providerType, providerName); ok {
				if s.allowsModel(ctx, core.RequestedModelSelector{}, sel) {
					return true
				}
			}
		}
	}
	return false
}

func (s *nativeFileService) selectorForProviderModel(modelID, providerType, providerName string) (core.ModelSelector, bool) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" || s.provider == nil {
		return core.ModelSelector{}, false
	}
	modelProviderType := strings.TrimSpace(s.provider.GetProviderType(modelID))
	if modelProviderType != "" && modelProviderType != providerType {
		return core.ModelSelector{}, false
	}
	modelProviderName := ""
	if named, ok := s.provider.(core.ProviderNameResolver); ok {
		modelProviderName = strings.TrimSpace(named.GetProviderName(modelID))
	}
	if modelProviderName == "" && modelProviderType != "" {
		modelProviderName = s.providerName(modelProviderType)
	}
	if modelProviderName == "" {
		parsed, err := core.ParseModelSelector(modelID, "")
		if err != nil || parsed.Provider != providerName {
			return core.ModelSelector{}, false
		}
		return parsed, true
	}
	if modelProviderName != providerName {
		return core.ModelSelector{}, false
	}
	sel, err := core.ParseModelSelector(modelID, providerName)
	if err != nil {
		return core.ModelSelector{}, false
	}
	return sel, true
}

func (s *nativeFileService) router() (core.NativeFileRoutableProvider, error) {
	nativeRouter, ok := s.provider.(core.NativeFileRoutableProvider)
	if !ok {
		return nil, core.NewInvalidRequestError("file routing is not supported by the current provider router", nil)
	}
	return nativeRouter, nil
}

func (s *nativeFileService) providerTypes() ([]string, error) {
	typed, ok := s.provider.(core.NativeFileProviderTypeLister)
	if !ok {
		return nil, core.NewProviderError("", http.StatusInternalServerError, "file provider inventory is unavailable", nil)
	}
	return typed.NativeFileProviderTypes(), nil
}

func (s *nativeFileService) fileByID(
	c *echo.Context,
	callFn func(core.NativeFileRoutableProvider, string, string) (any, error),
	respondFn func(*echo.Context, string, any) error,
	onSuccess func(context.Context, string, string) error,
) error {
	nativeRouter, err := s.router()
	if err != nil {
		return handleError(c, err)
	}

	fileReq, err := fileRouteInfoFromSemantics(c)
	if err != nil {
		return handleError(c, err)
	}

	id := strings.TrimSpace(fileReq.FileID)
	if id == "" {
		return handleError(c, core.NewInvalidRequestError("file id is required", nil))
	}

	ctx := c.Request().Context()
	if fileReq.Provider != "" {
		if err := s.validateFileProviderAccess(ctx, fileReq.Provider); err != nil {
			return handleError(c, err)
		}
	}

	stored, tracked, lookupErr := s.storedFileMapping(ctx, id)
	scope := core.AccessScopeFromContext(ctx)
	if lookupErr != nil && !scope.Global() {
		// Ownership cannot be established; a scoped caller must not fall
		// through to a provider lookup that ignores tenancy.
		return handleError(c, core.NewProviderError("file_store", http.StatusInternalServerError, "failed to look up file provider mapping", lookupErr))
	}
	if !scope.Global() && (!tracked || !scope.Allows(stored.UserPath)) {
		// A scoped caller may only address files the gateway tracks inside
		// its scope. Anything else is reported like a missing file and no
		// provider is consulted, so the ID leaks nothing.
		route := rateLimitRoute{}
		if fileReq.Provider != "" {
			route.provider = s.providerName(fileReq.Provider)
		}
		adm, err := enforceAdmission(c, s.rateLimiter, nil, route)
		if err != nil {
			return handleError(c, err)
		}
		defer adm.release()
		requestlog.EnrichEntry(c, "file", "")
		return handleError(c, core.NewNotFoundError("file not found: "+id))
	}

	if providerType := fileReq.Provider; providerType != "" {
		trackedOnProvider := tracked && strings.TrimSpace(stored.ProviderType) == providerType
		if !scope.Global() && !trackedOnProvider {
			adm, err := enforceAdmission(c, s.rateLimiter, nil, rateLimitRoute{provider: s.providerName(providerType)})
			if err != nil {
				return handleError(c, err)
			}
			defer adm.release()
			requestlog.EnrichEntry(c, "file", "")
			return handleError(c, core.NewNotFoundError("file not found: "+id))
		}
		if !trackedOnProvider {
			if err := s.validateWholeProviderAccess(ctx, providerType); err != nil {
				if lookupErr != nil {
					return handleError(c, core.NewProviderError("file_store", http.StatusInternalServerError, "failed to look up file provider mapping", lookupErr))
				}
				return handleError(c, err)
			}
		}
		adm, err := enforceAdmission(c, s.rateLimiter, nil, rateLimitRoute{provider: s.providerName(providerType)})
		if err != nil {
			return handleError(c, err)
		}
		defer adm.release()
		requestlog.EnrichEntry(c, "file", providerType)
		result, err := callFn(nativeRouter, providerType, id)
		if err != nil {
			return handleError(c, err)
		}
		if onSuccess != nil {
			if err := onSuccess(ctx, providerType, id); err != nil {
				return handleError(c, err)
			}
		}
		return respondFn(c, s.providerName(providerType), result)
	}

	admitted := false
	if tracked {
		providerType := strings.TrimSpace(stored.ProviderType)
		if err := s.validateFileProviderAccess(ctx, providerType); err != nil {
			return handleError(c, err)
		}
		adm, err := enforceAdmission(c, s.rateLimiter, nil, rateLimitRoute{provider: s.providerName(providerType)})
		if err != nil {
			return handleError(c, err)
		}
		defer adm.release()
		admitted = true
		result, err := callFn(nativeRouter, providerType, id)
		if err == nil {
			requestlog.EnrichEntry(c, "file", providerType)
			if onSuccess != nil {
				if err := onSuccess(ctx, providerType, id); err != nil {
					return handleError(c, err)
				}
			}
			return respondFn(c, s.providerName(providerType), result)
		}
		if !isNotFoundGatewayError(err) && !isUnsupportedNativeFilesError(err) {
			return handleError(c, err)
		}
		if err := s.deleteStoredFileMapping(ctx, id); err != nil {
			slog.Warn("failed to delete stale file provider mapping", "file_id", id, "provider", providerType, "error", err)
		}
		if !scope.Global() {
			// The record was stale; the provider sweep below is not tenant-aware.
			return handleError(c, core.NewNotFoundError("file not found: "+id))
		}
	}

	providers, err := s.providerTypes()
	if err != nil {
		return handleError(c, err)
	}
	wholeProviders := make([]string, 0, len(providers))
	anyFileProviderAllowed := false
	var firstFileDenyErr error
	for _, candidate := range providers {
		if err := s.validateWholeProviderAccess(ctx, candidate); err == nil {
			wholeProviders = append(wholeProviders, candidate)
			anyFileProviderAllowed = true
			continue
		}
		if err := s.validateFileProviderAccess(ctx, candidate); err == nil {
			anyFileProviderAllowed = true
		} else if firstFileDenyErr == nil {
			firstFileDenyErr = err
		}
	}
	if len(wholeProviders) == 0 {
		if lookupErr != nil {
			return handleError(c, core.NewProviderError("file_store", http.StatusInternalServerError, "failed to look up file provider mapping", lookupErr))
		}
		if len(providers) > 0 && !anyFileProviderAllowed && firstFileDenyErr != nil {
			return handleError(c, firstFileDenyErr)
		}
		if !admitted {
			adm, err := enforceAdmission(c, s.rateLimiter, nil, rateLimitRoute{})
			if err != nil {
				return handleError(c, err)
			}
			defer adm.release()
		}
		requestlog.EnrichEntry(c, "file", "")
		return handleError(c, core.NewNotFoundError("file not found: "+id))
	}

	if !admitted {
		route := rateLimitRoute{}
		if len(wholeProviders) == 1 {
			route.provider = s.providerName(wholeProviders[0])
		}
		adm, err := enforceAdmission(c, s.rateLimiter, nil, route)
		if err != nil {
			return handleError(c, err)
		}
		defer adm.release()
	}
	requestlog.EnrichEntry(c, "file", "")

	var firstErr error
	for _, candidate := range wholeProviders {
		result, err := callFn(nativeRouter, candidate, id)
		if err == nil {
			requestlog.EnrichEntry(c, "file", candidate)
			if onSuccess != nil {
				if err := onSuccess(ctx, candidate, id); err != nil {
					return handleError(c, err)
				}
			}
			return respondFn(c, s.providerName(candidate), result)
		}
		if isNotFoundGatewayError(err) || isUnsupportedNativeFilesError(err) {
			continue
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return handleError(c, firstErr)
	}
	return handleError(c, core.NewNotFoundError("file not found: "+id))
}

func (s *nativeFileService) CreateFile(c *echo.Context) error {
	nativeRouter, err := s.router()
	if err != nil {
		return handleError(c, err)
	}

	fileReq, err := fileRouteInfoFromSemantics(c)
	if err != nil {
		return handleError(c, err)
	}

	reqCtx := c.Request().Context()
	providerType := fileReq.Provider
	if providerType != "" {
		if err := s.validateFileProviderAccess(reqCtx, providerType); err != nil {
			return handleError(c, err)
		}
	} else {
		providers, err := s.providerTypes()
		if err != nil {
			return handleError(c, err)
		}
		if len(providers) == 0 {
			return handleError(c, core.NewInvalidRequestError("no providers are available for file uploads", nil))
		}
		authorized := make([]string, 0, len(providers))
		var firstDenyErr error
		for _, candidate := range providers {
			if err := s.validateFileProviderAccess(reqCtx, candidate); err != nil {
				if firstDenyErr == nil {
					firstDenyErr = err
				}
				continue
			}
			authorized = append(authorized, candidate)
		}
		switch len(authorized) {
		case 0:
			return handleError(c, firstDenyErr)
		case 1:
			providerType = authorized[0]
		default:
			return handleError(c, core.NewInvalidRequestError("provider is required when multiple providers are configured; pass ?provider=<type>", nil))
		}
	}
	requestlog.EnrichEntry(c, "file", providerType)

	adm, err := enforceAdmission(c, s.rateLimiter, s.budgetChecker, rateLimitRoute{provider: s.providerName(providerType)})
	if err != nil {
		return handleError(c, err)
	}
	defer adm.release()

	purpose := strings.TrimSpace(fileReq.Purpose)
	if purpose == "" {
		return handleError(c, core.NewInvalidRequestError("purpose is required", nil))
	}

	fileHeader, err := c.FormFile("file")
	if err != nil {
		return handleError(c, core.NewInvalidRequestError("file is required", err))
	}
	file, err := fileHeader.Open()
	if err != nil {
		return handleError(c, core.NewInvalidRequestError("failed to open uploaded file", err))
	}
	defer func() {
		_ = file.Close()
	}()

	ctx, _ := requestContextWithRequestID(c.Request())
	filename := strings.TrimSpace(fileReq.Filename)
	if filename == "" {
		filename = fileHeader.Filename
	}
	resp, err := nativeRouter.CreateFile(ctx, providerType, &core.FileCreateRequest{
		Purpose:       purpose,
		Filename:      filename,
		ContentReader: file,
	})
	if err != nil {
		return handleError(c, err)
	}
	if err := s.recordStoredFile(ctx, resp, providerType); err != nil {
		fileID := ""
		if resp != nil {
			fileID = resp.ID
		}
		slog.Warn("failed to persist file provider mapping", "file_id", fileID, "provider", providerType, "error", err)
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *nativeFileService) ListFiles(c *echo.Context) error {
	nativeRouter, err := s.router()
	if err != nil {
		return handleError(c, err)
	}

	fileReq, err := fileRouteInfoFromSemantics(c)
	if err != nil {
		return handleError(c, err)
	}
	limit := 20
	if fileReq.HasLimit {
		limit = fileReq.Limit
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	purpose := fileReq.Purpose
	after := fileReq.After
	providerType := fileReq.Provider

	ctx := c.Request().Context()
	scope := core.AccessScopeFromContext(ctx)

	if providerType != "" {
		if err := s.validateFileProviderAccess(ctx, providerType); err != nil {
			return handleError(c, err)
		}
	}

	if !scope.Global() {
		// A scoped caller lists its own tracked files, whichever provider
		// holds them; provider listings cannot tell tenants apart.
		route := rateLimitRoute{}
		if providerType != "" {
			route.provider = s.providerName(providerType)
		}
		adm, err := enforceAdmission(c, s.rateLimiter, nil, route)
		if err != nil {
			return handleError(c, err)
		}
		defer adm.release()
		requestlog.EnrichEntry(c, "file", providerType)
		resp, err := s.listScopedFiles(ctx, scope, providerType, purpose, limit, after)
		if err != nil {
			return handleError(c, err)
		}
		return c.JSON(http.StatusOK, resp)
	}

	if providerType != "" {
		adm, err := enforceAdmission(c, s.rateLimiter, nil, rateLimitRoute{provider: s.providerName(providerType)})
		if err != nil {
			return handleError(c, err)
		}
		defer adm.release()
		requestlog.EnrichEntry(c, "file", providerType)
		if err := s.validateWholeProviderAccess(ctx, providerType); err != nil {
			// Model-scoped callers without a provider-wide grant see only
			// gateway-tracked files on that provider rather than sweeping the
			// shared upstream account.
			resp, err := s.listScopedFiles(ctx, scope, providerType, purpose, limit, after)
			if err != nil {
				return handleError(c, err)
			}
			return c.JSON(http.StatusOK, resp)
		}
		resp, err := nativeRouter.ListFiles(ctx, providerType, purpose, limit, after)
		if err != nil {
			return handleError(c, err)
		}
		if resp == nil {
			resp = &core.FileListResponse{Object: "list"}
		}
		if resp.Object == "" {
			resp.Object = "list"
		}
		return c.JSON(http.StatusOK, resp)
	}

	providers, err := s.providerTypes()
	if err != nil {
		return handleError(c, err)
	}
	wholeProviders := make([]string, 0, len(providers))
	fileProviders := make([]string, 0, len(providers))
	var firstDenyErr error
	for _, candidate := range providers {
		if err := s.validateWholeProviderAccess(ctx, candidate); err == nil {
			wholeProviders = append(wholeProviders, candidate)
			fileProviders = append(fileProviders, candidate)
			continue
		}
		if err := s.validateFileProviderAccess(ctx, candidate); err == nil {
			fileProviders = append(fileProviders, candidate)
		} else if firstDenyErr == nil {
			firstDenyErr = err
		}
	}
	if len(providers) > 0 && len(fileProviders) == 0 && firstDenyErr != nil {
		return handleError(c, firstDenyErr)
	}

	route := rateLimitRoute{}
	if len(wholeProviders) == 1 {
		route.provider = s.providerName(wholeProviders[0])
	} else if len(wholeProviders) == 0 && len(fileProviders) == 1 {
		route.provider = s.providerName(fileProviders[0])
	}
	adm, err := enforceAdmission(c, s.rateLimiter, nil, route)
	if err != nil {
		return handleError(c, err)
	}
	defer adm.release()
	requestlog.EnrichEntry(c, "file", "")

	if len(wholeProviders) == 0 && len(fileProviders) > 0 {
		resp, err := s.listScopedFiles(ctx, scope, "", purpose, limit, after)
		if err != nil {
			return handleError(c, err)
		}
		return c.JSON(http.StatusOK, resp)
	}
	resp, err := s.listMergedFiles(ctx, nativeRouter, wholeProviders, purpose, limit, after)
	if err != nil {
		return handleError(c, err)
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *nativeFileService) GetFile(c *echo.Context) error {
	return s.fileByID(c,
		func(r core.NativeFileRoutableProvider, provider, id string) (any, error) {
			return r.GetFile(c.Request().Context(), provider, id)
		},
		func(c *echo.Context, _ string, result any) error {
			return c.JSON(http.StatusOK, result)
		},
		nil,
	)
}

func (s *nativeFileService) DeleteFile(c *echo.Context) error {
	return s.fileByID(c,
		func(r core.NativeFileRoutableProvider, provider, id string) (any, error) {
			return r.DeleteFile(c.Request().Context(), provider, id)
		},
		func(c *echo.Context, _ string, result any) error {
			return c.JSON(http.StatusOK, result)
		},
		func(ctx context.Context, providerType, id string) error {
			if err := s.deleteStoredFileMapping(ctx, id); err != nil {
				slog.Warn("failed to delete file provider mapping", "file_id", id, "provider", providerType, "error", err)
			}
			return nil
		},
	)
}

func (s *nativeFileService) GetFileContent(c *echo.Context) error {
	return s.fileByID(c,
		func(r core.NativeFileRoutableProvider, provider, id string) (any, error) {
			return r.GetFileContent(c.Request().Context(), provider, id)
		},
		func(c *echo.Context, providerName string, result any) error {
			resp, ok := result.(*core.FileContentResponse)
			if !ok || resp == nil {
				return handleError(c, core.NewProviderError(providerName, http.StatusBadGateway,
					"provider "+providerName+" returned empty file content response", nil))
			}
			contentType := strings.TrimSpace(resp.ContentType)
			if contentType == "" {
				contentType = "application/octet-stream"
			}
			return c.Blob(http.StatusOK, contentType, resp.Data)
		},
		nil,
	)
}

func (s *nativeFileService) recordStoredFile(ctx context.Context, resp *core.FileObject, providerType string) error {
	if s.fileStore == nil || resp == nil {
		return nil
	}
	if strings.TrimSpace(resp.ID) == "" {
		return nil
	}
	createdAt := max(resp.CreatedAt, 0)
	if err := s.fileStore.Upsert(ctx, &filestore.StoredFile{
		ID:           resp.ID,
		ProviderType: providerType,
		Purpose:      resp.Purpose,
		Filename:     resp.Filename,
		Bytes:        resp.Bytes,
		CreatedAt:    createdAt,
		UserPath:     core.UserPathFromContext(ctx),
	}); err != nil {
		return core.NewProviderError("file_store", http.StatusInternalServerError, "failed to persist file provider mapping", err)
	}
	return nil
}

// storedFileMapping returns the gateway's ownership record for a file when
// one is tracked. A store lookup failure is logged and returned alongside an
// untracked result: global callers keep today's provider fallback so a
// degraded store does not take file access down, scoped callers fail closed.
func (s *nativeFileService) storedFileMapping(ctx context.Context, id string) (*filestore.StoredFile, bool, error) {
	if s.fileStore == nil {
		return nil, false, nil
	}
	stored, err := s.fileStore.Get(ctx, id)
	if err != nil {
		if errors.Is(err, filestore.ErrNotFound) {
			return nil, false, nil
		}
		slog.Warn("failed to look up file provider mapping", "file_id", id, "error", err)
		return nil, false, err
	}
	if stored == nil || strings.TrimSpace(stored.ProviderType) == "" {
		return nil, false, nil
	}
	return stored, true, nil
}

func (s *nativeFileService) deleteStoredFileMapping(ctx context.Context, id string) error {
	if s.fileStore == nil {
		return nil
	}
	if err := s.fileStore.Delete(ctx, id); err != nil && !errors.Is(err, filestore.ErrNotFound) {
		return core.NewProviderError("file_store", http.StatusInternalServerError, "failed to delete file provider mapping", err)
	}
	return nil
}

func isNotFoundGatewayError(err error) bool {
	gatewayErr, ok := errors.AsType[*core.GatewayError](err)
	return ok && gatewayErr.HTTPStatusCode() == http.StatusNotFound
}

func isUnsupportedNativeFilesError(err error) bool {
	gatewayErr, ok := errors.AsType[*core.GatewayError](err)
	if !ok {
		return false
	}
	if gatewayErr.HTTPStatusCode() != http.StatusBadRequest {
		return false
	}
	return strings.Contains(strings.ToLower(gatewayErr.Message), "does not support native file operations")
}

type providerFileListState struct {
	provider  string
	after     string
	items     []core.FileObject
	index     int
	hasMore   bool
	exhausted bool
}

func (s *nativeFileService) listMergedFiles(
	ctx context.Context,
	nativeRouter core.NativeFileRoutableProvider,
	providers []string,
	purpose string,
	limit int,
	after string,
) (*core.FileListResponse, error) {
	pageSize := limit + 1
	if pageSize <= 0 {
		pageSize = 1
	}
	after = strings.TrimSpace(after)

	states := make([]*providerFileListState, 0, len(providers))
	anySuccess := false
	var firstErr error
	for _, candidate := range providers {
		state := &providerFileListState{provider: candidate}
		loaded, err := loadProviderFilePage(ctx, nativeRouter, state, purpose, pageSize)
		if err != nil {
			if isUnsupportedNativeFilesError(err) || isNotFoundGatewayError(err) {
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		anySuccess = true
		if loaded {
			states = append(states, state)
		}
	}
	if !anySuccess && firstErr != nil {
		return nil, firstErr
	}

	foundAfter := strings.TrimSpace(after) == ""
	collected := make([]core.FileObject, 0, limit+1)
	for len(collected) <= limit {
		next, err := nextMergedFile(ctx, nativeRouter, states, purpose, pageSize)
		if err != nil {
			return nil, err
		}
		if next == nil {
			break
		}
		if !foundAfter {
			if next.ID == after {
				foundAfter = true
			}
			continue
		}
		collected = append(collected, *next)
	}
	if !foundAfter {
		return nil, core.NewNotFoundError("after cursor file not found: " + after)
	}

	resp := &core.FileListResponse{
		Object: "list",
		Data:   collected,
	}
	if len(resp.Data) > limit {
		resp.HasMore = true
		resp.Data = resp.Data[:limit]
	}
	return resp, nil
}

func loadProviderFilePage(
	ctx context.Context,
	nativeRouter core.NativeFileRoutableProvider,
	state *providerFileListState,
	purpose string,
	limit int,
) (bool, error) {
	if state == nil {
		return false, nil
	}

	resp, err := nativeRouter.ListFiles(ctx, state.provider, purpose, limit, state.after)
	if err != nil {
		return false, err
	}

	state.index = 0
	state.items = nil
	state.hasMore = false
	state.exhausted = true
	if resp == nil || len(resp.Data) == 0 {
		return false, nil
	}

	state.items = make([]core.FileObject, len(resp.Data))
	copy(state.items, resp.Data)
	for i := range state.items {
		if strings.TrimSpace(state.items[i].Provider) == "" {
			state.items[i].Provider = state.provider
		}
	}
	state.hasMore = resp.HasMore
	state.after = strings.TrimSpace(state.items[len(state.items)-1].ID)
	state.exhausted = false
	return true, nil
}

func nextMergedFile(
	ctx context.Context,
	nativeRouter core.NativeFileRoutableProvider,
	states []*providerFileListState,
	purpose string,
	pageSize int,
) (*core.FileObject, error) {
	var best *providerFileListState
	for _, state := range states {
		for state != nil && !state.exhausted && state.index >= len(state.items) {
			if !state.hasMore {
				state.exhausted = true
				break
			}
			loaded, err := loadProviderFilePage(ctx, nativeRouter, state, purpose, pageSize)
			if err != nil {
				if isUnsupportedNativeFilesError(err) || isNotFoundGatewayError(err) {
					state.exhausted = true
					break
				}
				return nil, err
			}
			if !loaded {
				state.exhausted = true
				break
			}
		}
		if state == nil || state.exhausted || state.index >= len(state.items) {
			continue
		}
		if best == nil || fileSortsBefore(state.items[state.index], best.items[best.index]) {
			best = state
		}
	}
	if best == nil {
		return nil, nil
	}

	item := best.items[best.index]
	best.index++
	return &item, nil
}

func fileSortsBefore(left, right core.FileObject) bool {
	if left.CreatedAt == right.CreatedAt {
		if left.ID == right.ID {
			return left.Provider > right.Provider
		}
		return left.ID > right.ID
	}
	return left.CreatedAt > right.CreatedAt
}
