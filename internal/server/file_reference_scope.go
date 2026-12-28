package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/goccy/go-json"
	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/apiaccess"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/filestore"
)

// fileReferenceScope applies the /v1/files ownership rule to the provider
// files a request hands to a model. The provider reads a referenced file with
// the gateway's shared credential, so a scoped caller may only reference a
// file the gateway tracks inside its scope; anything else is reported like a
// missing file before the request is routed. Global callers are not checked.
func fileReferenceScope(routes *routeAccess, fileStore func() filestore.Store) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			scope := core.AccessScopeFromContext(c.Request().Context())
			if scope.Global() || !mayReferenceFiles(routes, c) {
				return next(c)
			}
			body, err := requestBodyBytes(c)
			if err != nil {
				return handleError(c, core.NewInvalidRequestError("failed to read request body", err))
			}
			if contentType := c.Request().Header.Get("Content-Type"); isSystemOneForm(c.Request(), contentType) {
				// System One also takes its JSON request as the first part of
				// a form; a form it cannot read is the handler's to report.
				if body, err = systemOneMultipartToJSON(contentType, body); err != nil {
					return next(c)
				}
			}
			if err := checkFileReferences(c.Request().Context(), fileStore(), scope, body, "request body"); err != nil {
				return handleError(c, err)
			}
			return next(c)
		}
	}
}

// mayReferenceFiles reports whether the request is a JSON call to a model
// API. Passthrough is left out: its access reaches beyond any user path.
func mayReferenceFiles(routes *routeAccess, c *echo.Context) bool {
	req := c.Request()
	if req.Method != http.MethodPost {
		return false
	}
	switch group, _ := routes.matchedGroup(c); group {
	case apiaccess.OpenAI, apiaccess.Anthropic, apiaccess.Gemini:
	default:
		return false
	}
	switch core.DescribeEndpoint(req.Method, req.URL.Path).BodyMode {
	case core.BodyModeMultipart, core.BodyModeOpaque:
		return false
	}
	return true
}

// isSystemOneForm reports whether the request is one the System One handler
// reads as a form. Every other handler reads its body as JSON whatever the
// Content-Type says, so that is how the body is checked.
func isSystemOneForm(req *http.Request, contentType string) bool {
	return isMultipartFormData(contentType) &&
		core.DescribeEndpoint(req.Method, req.URL.Path).Operation == core.OperationSystemOne
}

// checkFileReferences returns an error unless every provider file that data
// references is one scope may use. Data the gateway cannot read is refused:
// it cannot be shown to reference no file. A file named only by a URI in text
// is refused when the gateway tracks it outside scope; an ID it does not
// track may be prose, and is left to the provider.
func checkFileReferences(ctx context.Context, store filestore.Store, scope core.AccessScope, data []byte, what string) error {
	var cache fileRefCheckCache
	return checkFileReferencesSeen(ctx, store, scope, data, what, &cache)
}

// fileRefCheckCache deduplicates file-store reads across items and chained
// history hops while keeping structural file references distinct from prose
// mentions: verified[id] is true once scopedFile succeeds, and false when id
// was only allowed as an untracked fileid:// prose mention.
type fileRefCheckCache struct {
	verified map[string]bool
}

func checkFileReferencesSeen(
	ctx context.Context,
	store filestore.Store,
	scope core.AccessScope,
	data []byte,
	what string,
	cache *fileRefCheckCache,
) error {
	refs, mentions, err := core.FileReferences(data)
	if err != nil {
		return core.NewInvalidRequestError("invalid JSON in "+what, err)
	}
	if len(refs)+len(mentions) == 0 {
		return nil
	}
	if cache.verified == nil {
		cache.verified = make(map[string]bool, len(refs)+len(mentions))
	}
	checkOne := func(rawID string, mention bool) error {
		id := strings.TrimSpace(rawID)
		if id == "" {
			return nil
		}
		if verified, seen := cache.verified[id]; verified || (seen && mention) {
			return nil
		}
		if mention && untrackedFile(ctx, store, id) {
			cache.verified[id] = false
			return nil
		}
		if _, err := scopedFile(ctx, store, scope, id); err != nil {
			return err
		}
		cache.verified[id] = true
		return nil
	}
	for _, id := range refs {
		if err := checkOne(id, false); err != nil {
			return err
		}
	}
	for _, id := range mentions {
		if err := checkOne(id, true); err != nil {
			return err
		}
	}
	return nil
}

// checkStoredRawItemsFileReferences enforces the caller's file scope on stored
// conversation or previous-response items before they are replayed into an
// active request, so continuing a shared or delegated conversation cannot
// dereference files outside the caller's own scope. cache deduplicates file
// lookups across items and chained hops when non-nil.
func checkStoredRawItemsFileReferences(
	ctx context.Context,
	store filestore.Store,
	items []json.RawMessage,
	cache *fileRefCheckCache,
) error {
	scope := core.AccessScopeFromContext(ctx)
	if scope.Global() || len(items) == 0 {
		return nil
	}
	if cache == nil {
		cache = &fileRefCheckCache{}
	}
	for _, raw := range items {
		if err := checkFileReferencesSeen(ctx, store, scope, raw, "stored history", cache); err != nil {
			return err
		}
	}
	return nil
}

// untrackedFile reports whether the gateway holds no record of id.
func untrackedFile(ctx context.Context, store filestore.Store, id string) bool {
	if store == nil {
		return true
	}
	_, err := store.Get(ctx, id)
	return errors.Is(err, filestore.ErrNotFound)
}

// fileReferenceBatchPreparer checks the lines of a scoped caller's batch
// input file the way fileReferenceScope checks a request body, before any
// other preparer reads or rewrites the file.
type fileReferenceBatchPreparer struct {
	next      BatchRequestPreparer
	provider  core.RoutableProvider
	fileStore filestore.Store
}

func (p *fileReferenceBatchPreparer) PrepareBatchRequest(ctx context.Context, providerType string, req *core.BatchRequest) (*core.BatchRewriteResult, error) {
	if err := p.checkInputFile(ctx, providerType, req); err != nil {
		return nil, err
	}
	if p.next == nil {
		return nil, nil
	}
	return p.next.PrepareBatchRequest(ctx, providerType, req)
}

func (p *fileReferenceBatchPreparer) checkInputFile(ctx context.Context, providerType string, req *core.BatchRequest) error {
	scope := core.AccessScopeFromContext(ctx)
	if scope.Global() || req == nil || strings.TrimSpace(req.InputFileID) == "" {
		return nil
	}
	files, ok := p.provider.(core.NativeFileRoutableProvider)
	if !ok {
		return core.NewInvalidRequestError("file routing is not supported by the current provider router", nil)
	}
	content, err := files.GetFileContent(ctx, providerType, req.InputFileID)
	if err != nil {
		return err
	}
	if content == nil {
		return core.NewProviderError(providerType, http.StatusBadGateway, "provider returned empty file content response", nil)
	}
	return checkFileReferences(ctx, p.fileStore, scope, content.Data, "batch input file")
}
