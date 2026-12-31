package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/apiaccess"
	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

// BearerTokenAuthenticator authenticates managed bearer tokens and returns
// their internal auth key metadata on success.
type BearerTokenAuthenticator interface {
	Enabled() bool
	Authenticate(ctx context.Context, token string) (authkeys.AuthenticationResult, error)
}

// AuthMiddlewareWithAuthenticator creates an Echo middleware that validates
// the legacy master key and, when configured, managed auth keys from the auth
// key service. If no auth mechanism is configured, no authentication is
// required. skipPaths is a list of paths that should bypass authentication.
func AuthMiddlewareWithAuthenticator(masterKey string, authenticator BearerTokenAuthenticator, skipPaths []string, userPathHeader ...string) echo.MiddlewareFunc {
	return AuthMiddlewareWithRequestAuthenticators(masterKey, authenticator, nil, skipPaths, userPathHeader...)
}

// AuthMiddlewareWithRequestAuthenticators additionally accepts extension
// authenticators such as OIDC sessions. Explicit bearer credentials always
// take precedence over ambient request credentials such as cookies.
func AuthMiddlewareWithRequestAuthenticators(masterKey string, authenticator BearerTokenAuthenticator, requestAuthenticators []ext.RequestAuthenticator, skipPaths []string, userPathHeader ...string) echo.MiddlewareFunc {
	return NewAuthMiddleware(AuthMiddlewareConfig{
		MasterKey:             masterKey,
		Authenticator:         authenticator,
		RequestAuthenticators: requestAuthenticators,
		SkipPaths:             skipPaths,
		UserPathHeader:        configuredUserPathHeaderName(userPathHeader...),
	})
}

// AuthMiddlewareConfig collects what the authentication middleware validates
// against.
type AuthMiddlewareConfig struct {
	MasterKey             string                     // Optional: master key accepted as a bearer credential
	Authenticator         BearerTokenAuthenticator   // Optional: managed API key authenticator
	RequestAuthenticators []ext.RequestAuthenticator // Optional: extension authenticators such as OIDC sessions
	SkipPaths             []string                   // Paths that bypass authentication; a "/*" suffix matches by prefix
	RequiredPaths         []string                   // Paths that always need a credential, even when SkipPaths covers them
	SkipRouteNames        []string                   // Names of routes that bypass authentication, whatever their path
	UserPathHeader        string                     // Header carrying the request user path
	// RequireCredential rejects requests that carry no valid credential even
	// when no auth mechanism is configured, instead of allowing them. It is
	// what keeps a gateway whose master key was turned off closed rather than
	// wide open once its managed keys are gone.
	RequireCredential bool
}

// escapedSkipPaths puts configured skip paths in the escaped form requests are
// compared in, so a non-ASCII entry such as /status/été still matches.
// Parsing keeps a "/*" suffix and an entry that is already escaped as written.
// An entry with a query or fragment stays as written and so matches nothing:
// parsing would cut /admin?view=public down to /admin and widen the exemption.
func escapedSkipPaths(paths []string) []string {
	escaped := make([]string, len(paths))
	for i, p := range paths {
		escaped[i] = p
		if strings.ContainsAny(p, "?#") {
			continue
		}
		if u, err := url.Parse(p); err == nil {
			escaped[i] = u.EscapedPath()
		}
	}
	return escaped
}

// NewAuthMiddleware creates the authentication middleware from cfg.
func NewAuthMiddleware(cfg AuthMiddlewareConfig) echo.MiddlewareFunc {
	masterKey := cfg.MasterKey
	authenticator := cfg.Authenticator
	requestAuthenticators := cfg.RequestAuthenticators
	skipPaths := escapedSkipPaths(cfg.SkipPaths)
	requiredPaths := escapedSkipPaths(cfg.RequiredPaths)
	skipRouteNames := cfg.SkipRouteNames
	userPathHeaderName := configuredUserPathHeaderName(cfg.UserPathHeader)
	hasRequestAuthenticator := hasRequestAuthenticators(requestAuthenticators)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			// If no auth mechanism is configured, allow all requests unless the
			// deployment asked for a credential regardless.
			if !cfg.RequireCredential && masterKey == "" && (authenticator == nil || !authenticator.Enabled()) && !hasRequestAuthenticator {
				requestlog.EnrichEntryWithAuthMethod(c, requestlog.AuthMethodNoKey)
				setInteractionContinuationAllowed(c, true)
				// A Gemini client sends its key whether or not the gateway
				// checks one, and it still must not travel on in the URL; the
				// same applies to a browser realtime subprotocol credential.
				stripGeminiQueryKey(c.Request())
				stripRealtimeSubprotocolKey(c.Request())
				return next(c)
			}

			// A route named to skip authentication is matched by the router,
			// so a handler registered at the same path under another name, or
			// for another method, is not exempt.
			if name := c.RouteInfo().Name; name != "" && slices.Contains(skipRouteNames, name) {
				requestlog.EnrichEntryWithAuthMethod(c, requestlog.AuthMethodNoKey)
				setUnlimitedAPIAccess(c)
				return next(c)
			}

			// Check if path should skip authentication.
			// Paths ending with "/*" are treated as prefix matches. The escaped
			// path is the one the router matches, so /%68ealth cannot reach a
			// catch-all route as /health.
			requestPath := c.Request().URL.EscapedPath()
			skippable := skipPaths
			if slices.Contains(requiredPaths, requestPath) {
				skippable = nil
			}
			for _, skipPath := range skippable {
				if strings.HasSuffix(skipPath, "/*") {
					prefix := strings.TrimSuffix(skipPath, "*")
					if strings.HasPrefix(requestPath, prefix) {
						requestlog.EnrichEntryWithAuthMethod(c, requestlog.AuthMethodNoKey)
						setUnlimitedAPIAccess(c)
						return next(c)
					}
				} else if requestPath == skipPath {
					requestlog.EnrichEntryWithAuthMethod(c, requestlog.AuthMethodNoKey)
					setUnlimitedAPIAccess(c)
					return next(c)
				}
			}

			wsSubprotocolToken, hasWSSubprotocolCredential, wsSubprotocolErr := realtimeWebSocketCredential(c.Request())
			token, tokenErr := requestAuthTokenWithRealtimeSubprotocol(c.Request(), wsSubprotocolToken, hasWSSubprotocolCredential, wsSubprotocolErr)
			hasExplicitCredential := c.Request().Header.Get("Authorization") != "" || c.Request().Header.Get("x-api-key") != "" ||
				geminiCredential(c.Request()) != "" || hasWSSubprotocolCredential
			// The key is consumed here; nothing later in the chain may read
			// it back out of the URL or WebSocket subprotocol header.
			stripGeminiQueryKey(c.Request())
			stripRealtimeSubprotocolKey(c.Request())
			if hasExplicitCredential {
				// Explicit credentials take precedence over ambient extension
				// sessions. Hide every identity value installed by outer extension
				// middleware before validating the selected credential; clearing only
				// the response header would leave downstream context consumers scoped
				// to the wrong principal. The caller's own user-path header is not
				// such an identity and is restored (see transportOwnedUserPath).
				setAuthenticationUserHeader(c, "")
				ctx := ext.WithoutAuthentication(c.Request().Context())
				ctx = core.WithEffectiveUserPath(ctx, transportOwnedUserPath(c.Request(), userPathHeaderName))
				ctx = core.WithCredentialAllowedModels(ctx, nil)
				ctx = core.WithAccessScope(ctx, core.AccessScope{})
				c.SetRequest(c.Request().WithContext(ctx))
				if tokenErr != "" {
					authErr := authenticationError(c, tokenErr)
					return writeGatewayError(c, authErr)
				}
				if masterKey != "" && subtle.ConstantTimeCompare([]byte(token), []byte(masterKey)) == 1 {
					requestlog.EnrichEntryWithAuthMethod(c, requestlog.AuthMethodMasterKey)
					setExplicitCredentialAuthenticated(c)
					setInteractionContinuationAllowed(c, true)
					setUnlimitedAPIAccess(c)
					return next(c)
				}

				if authenticator != nil && authenticator.Enabled() {
					requestlog.EnrichEntryWithAuthMethod(c, requestlog.AuthMethodAPIKey)
					authResult, err := authenticator.Authenticate(c.Request().Context(), token)
					if err == nil {
						applyAuthKeyResult(c, authResult, userPathHeaderName)
						setExplicitCredentialAuthenticated(c)
						restrictSecretReferences(c, masterKey)
						return next(c)
					}

					authErr := authenticationErrorWithRequestLog(c, authFailureMessage(err), "authentication failed")
					return writeGatewayError(c, authErr)
				}
				message := "invalid credentials"
				if masterKey != "" && (authenticator == nil || !authenticator.Enabled()) {
					message = "invalid master key"
				}
				return writeGatewayError(c, authenticationError(c, message))
			}

			for _, requestAuthenticator := range requestAuthenticators {
				if requestAuthenticatorIsNil(requestAuthenticator) {
					continue
				}
				result, err := requestAuthenticator.AuthenticateRequest(c.Request().Context(), c.Request())
				if err != nil {
					return writeGatewayError(c, extensionAuthenticationError(c))
				}
				if result == nil {
					continue
				}
				if err := applyExtensionAuthResult(c, result, userPathHeaderName); err != nil {
					return writeGatewayError(c, extensionAuthenticationError(c))
				}
				restrictSecretReferences(c, masterKey)
				return next(c)
			}

			authErr := authenticationError(c, tokenErr)
			return writeGatewayError(c, authErr)
		}
	}
}

// transportOwnedUserPath returns the request's user-path header for model
// endpoints that own their transport (MCP, realtime, audio uploads), and ""
// for every other endpoint. Those endpoints take no request snapshot, so
// RequestSnapshotCapture seeds the header path as the effective user path;
// without restoring it here, master-key and unbound-key callers lose their
// path there while ingress-managed endpoints keep it through the snapshot.
// Only this middleware and RequestSnapshotCapture write the header, so the
// value is the caller's own, never an outer extension session's. A key with
// a bound user path still overrides it in applyAuthKeyResult.
func transportOwnedUserPath(req *http.Request, headerName string) string {
	desc := core.DescribeEndpoint(req.Method, req.URL.Path)
	if desc.IngressManaged || !desc.ModelInteraction {
		return ""
	}
	userPath, err := core.NormalizeUserPath(req.Header.Get(headerName))
	if err != nil {
		return ""
	}
	return userPath
}

func hasRequestAuthenticators(authenticators []ext.RequestAuthenticator) bool {
	for _, authenticator := range authenticators {
		if !requestAuthenticatorIsNil(authenticator) {
			return true
		}
	}
	return false
}

func requestAuthenticatorIsNil(authenticator ext.RequestAuthenticator) bool {
	return isNilExtension(authenticator)
}

// isNilExtension reports whether an extension-provided interface value is nil,
// including a typed nil pointer, map, or func behind the interface.
func isNilExtension(v any) bool {
	if v == nil {
		return true
	}
	value := reflect.ValueOf(v)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func applyExtensionAuthResult(c *echo.Context, result *ext.Authentication, userPathHeaderName string) error {
	if result == nil {
		return errors.New("extension authenticator returned no identity")
	}
	principalID := strings.TrimSpace(result.PrincipalID)
	if principalID == "" {
		return errors.New("extension authenticator returned an empty principal id")
	}
	userPath, err := core.NormalizeUserPath(result.UserPath)
	if err != nil {
		return err
	}
	adminAccess, err := normalizeAdminAccess(result.AdminAccess)
	if err != nil {
		return err
	}
	normalized := *result
	normalized.PrincipalID = principalID
	normalized.UserPath = userPath
	normalized.AdminAccess = adminAccess
	normalized.Method = requestlog.NormalizeAuthMethod(result.Method)
	if normalized.Method == "" {
		normalized.Method = requestlog.AuthMethodExtension
	}
	access := extensionAPIAccess
	if normalized.DashboardAccess {
		access = extensionDashboardAPIAccess
	}
	ctx := withCredentialAPIAccess(c.Request().Context(), access)
	ctx = context.WithValue(ctx, interactionContinuationAllowedKey{}, normalized.DashboardAccess)
	ctx = ext.WithAuthentication(ctx, normalized)
	// The identity's bound user path is the subtree it may administer and
	// the objects it may address; the request header never widens it.
	ctx = core.WithAccessScope(ctx, core.AccessScope{UserPath: userPath})
	if len(normalized.Labels) > 0 {
		ctx = core.WithRequestLabels(ctx, core.MergeLabels(core.RequestLabelsFromContext(ctx), normalized.Labels))
	}
	if userPath != "" {
		ctx = core.WithEffectiveUserPath(ctx, userPath)
		ctx = core.WithUserPathHeaderName(ctx, userPathHeaderName)
		if snapshot := core.GetRequestSnapshot(ctx); snapshot != nil {
			ctx = core.WithRequestSnapshot(ctx, snapshot.WithUserPathHeader(userPath, userPathHeaderName))
		}
		c.Request().Header.Set(userPathHeaderName, userPath)
		requestlog.EnrichEntryWithUserPath(c, userPath)
	}
	c.SetRequest(c.Request().WithContext(ctx))
	setAuthenticationUserHeader(c, userPath)
	requestlog.EnrichEntryWithAuthMethod(c, normalized.Method)
	requestlog.EnrichEntryWithPrincipalID(c, normalized.PrincipalID)
	return nil
}

// normalizeAdminAccess canonicalizes the paths of an extension identity's
// admin grants. A grant on an empty or malformed path fails the
// authentication instead of being dropped or read as the global scope: the
// extension meant to grant something, and guessing what would be unsafe.
// A permission this build does not know is dropped, so an extension built
// against a newer Core loses that permission and nothing else.
func normalizeAdminAccess(access *ext.AdminAccess) (*ext.AdminAccess, error) {
	if access == nil {
		return nil, nil
	}
	normalized := &ext.AdminAccess{
		Role:   strings.TrimSpace(access.Role),
		Grants: make(map[ext.AdminPermission]string, len(access.Grants)),
	}
	for permission, raw := range access.Grants {
		if !permission.Known() {
			continue
		}
		userPath, err := core.NormalizeUserPath(raw)
		if err != nil {
			return nil, fmt.Errorf("extension authenticator returned an invalid path for admin permission %q: %w", permission, err)
		}
		if userPath == "" {
			return nil, fmt.Errorf("extension authenticator returned an empty path for admin permission %q", permission)
		}
		normalized.Grants[permission] = userPath
	}
	return normalized, nil
}

// restrictSecretReferences keeps a credential other than the master key from
// adding or changing secret references in admin-saved entities while a master
// key is configured (see config.RestrictSecretReferences). Without a master
// key, dashboard credentials are the gateway's top credentials and keep
// saving references.
func restrictSecretReferences(c *echo.Context, masterKey string) {
	if masterKey == "" {
		return
	}
	c.SetRequest(c.Request().WithContext(config.RestrictSecretReferences(c.Request().Context())))
}

func extensionAuthenticationError(c *echo.Context) *core.GatewayError {
	const (
		message = "authentication failed"
		code    = "extension_authentication_failed"
	)
	disownCallerClaims(c)
	requestlog.EnrichEntryWithError(c, string(core.ErrorTypeAuthentication), message, code)
	return core.NewAuthenticationError("", message).WithCode(code)
}

// requestAuthToken extracts the caller's credential from the request. The
// primary scheme is "Authorization: Bearer <token>"; the Anthropic-native
// "x-api-key: <token>" header is accepted as a fallback so Anthropic SDK
// clients work without switching their auth configuration, and so are the
// Gemini credentials on the Gemini API routes (see geminiCredential) and the
// OpenAI browser realtime subprotocol on realtime WebSocket upgrades. A
// non-empty errMessage describes why no token could be extracted.
func requestAuthToken(r *http.Request) (token, errMessage string) {
	wsToken, hasWS, wsErr := realtimeWebSocketCredential(r)
	return requestAuthTokenWithRealtimeSubprotocol(r, wsToken, hasWS, wsErr)
}

func requestAuthTokenWithRealtimeSubprotocol(r *http.Request, wsToken string, hasWS bool, wsErr string) (token, errMessage string) {
	if authHeader := r.Header.Get("Authorization"); authHeader != "" {
		const prefix = "Bearer "
		if !strings.HasPrefix(authHeader, prefix) {
			return "", "invalid authorization header format, expected 'Bearer <token>'"
		}
		return strings.TrimPrefix(authHeader, prefix), ""
	}
	if apiKey := r.Header.Get("x-api-key"); apiKey != "" {
		return apiKey, ""
	}
	if key := geminiCredential(r); key != "" {
		return key, ""
	}
	if hasWS {
		if wsErr != "" {
			return "", wsErr
		}
		return wsToken, ""
	}
	if core.IsGeminiAPIPath(r.URL.Path) {
		return "", "missing credentials: send 'x-goog-api-key: <token>' or 'Authorization: Bearer <token>'"
	}
	return "", "missing credentials: send 'Authorization: Bearer <token>' or 'x-api-key: <token>'"
}

// isRealtimeWebSocketUpgrade reports whether r is a GET WebSocket upgrade
// targeting a realtime endpoint (/v1/realtime, /v1/realtime/translations, or
// their /p/{provider}/... passthrough equivalents).
func isRealtimeWebSocketUpgrade(r *http.Request) bool {
	return r != nil && r.Method == http.MethodGet && isWebSocketUpgrade(r) && isRealtimeWebSocketPath(r.URL.Path)
}

func isRealtimeWebSocketPath(rawPath string) bool {
	path := strings.TrimRight(strings.TrimSpace(rawPath), "/")
	if path == "/v1/realtime" || path == "/v1/realtime/translations" {
		return true
	}
	_, endpoint, ok := core.ParseProviderPassthroughPath(path)
	if !ok {
		return false
	}
	endpoint = strings.Trim(endpoint, "/")
	endpoint = strings.TrimPrefix(endpoint, "v1/")
	return endpoint == "realtime" || endpoint == "realtime/translations"
}

// realtimeWebSocketCredential extracts an "openai-insecure-api-key.<token>"
// subprotocol credential from Sec-WebSocket-Protocol on realtime WebSocket
// upgrade requests. Browser WebSocket clients cannot send custom Authorization
// headers, so OpenAI's Realtime WebSocket protocol carries the bearer token as
// a subprotocol alongside "realtime".
func realtimeWebSocketCredential(r *http.Request) (token string, present bool, errMessage string) {
	if !isRealtimeWebSocketUpgrade(r) {
		return "", false, ""
	}
	const prefix = core.RealtimeAPIKeySubprotocolPrefix
	for _, raw := range r.Header.Values("Sec-WebSocket-Protocol") {
		for item := range strings.SplitSeq(raw, ",") {
			proto := strings.TrimSpace(item)
			if len(proto) >= len(prefix) && strings.EqualFold(proto[:len(prefix)], prefix) {
				if present {
					return "", true, "multiple API key subprotocols in Sec-WebSocket-Protocol"
				}
				token = proto[len(prefix):]
				present = true
			}
		}
	}
	return token, present, ""
}

// stripRealtimeSubprotocolKey removes any "openai-insecure-api-key.<token>"
// entry from Sec-WebSocket-Protocol on a realtime WebSocket upgrade, leaving
// non-credential subprotocols (such as "realtime") in place for handshake
// negotiation while keeping the secret away from downstream handlers.
func stripRealtimeSubprotocolKey(r *http.Request) {
	if !isRealtimeWebSocketUpgrade(r) {
		return
	}
	cleaned, changed := withoutRealtimeSubprotocolKey(r.Header.Values("Sec-WebSocket-Protocol"))
	if !changed {
		return
	}
	if len(cleaned) == 0 {
		r.Header.Del("Sec-WebSocket-Protocol")
		return
	}
	r.Header.Set("Sec-WebSocket-Protocol", strings.Join(cleaned, ", "))
}

// headerWithoutRealtimeSubprotocolKey returns r.Header, or a shallow copy with
// any realtime subprotocol credential stripped so pre-auth request snapshots
// do not retain the secret while leaving r.Header intact for authentication.
func headerWithoutRealtimeSubprotocolKey(r *http.Request) http.Header {
	if !isRealtimeWebSocketUpgrade(r) {
		return r.Header
	}
	cleaned, changed := withoutRealtimeSubprotocolKey(r.Header.Values("Sec-WebSocket-Protocol"))
	if !changed {
		return r.Header
	}
	cloned := r.Header.Clone()
	if len(cleaned) == 0 {
		cloned.Del("Sec-WebSocket-Protocol")
	} else {
		cloned.Set("Sec-WebSocket-Protocol", strings.Join(cleaned, ", "))
	}
	return cloned
}

func withoutRealtimeSubprotocolKey(values []string) (remaining []string, changed bool) {
	if len(values) == 0 {
		return nil, false
	}
	const prefix = core.RealtimeAPIKeySubprotocolPrefix
	for _, raw := range values {
		for item := range strings.SplitSeq(raw, ",") {
			proto := strings.TrimSpace(item)
			if proto == "" {
				continue
			}
			if len(proto) >= len(prefix) && strings.EqualFold(proto[:len(prefix)], prefix) {
				changed = true
				continue
			}
			remaining = append(remaining, proto)
		}
	}
	return remaining, changed
}

type explicitCredentialAuthenticatedKey struct{}

// setExplicitCredentialAuthenticated marks a request whose caller presented
// and passed verification of an explicit non-ambient credential (master key or
// managed API key via Authorization, x-api-key, Gemini key, or realtime
// WebSocket subprotocol), as opposed to ambient cookie/extension auth or
// unauthenticated access.
func setExplicitCredentialAuthenticated(c *echo.Context) {
	if c == nil {
		return
	}
	req := c.Request()
	c.SetRequest(req.WithContext(context.WithValue(req.Context(), explicitCredentialAuthenticatedKey{}, true)))
}

func explicitCredentialAuthenticated(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	authenticated, _ := ctx.Value(explicitCredentialAuthenticatedKey{}).(bool)
	return authenticated
}

// geminiQueryKeyParam is the query parameter Gemini REST clients put the API
// key in.
const geminiQueryKeyParam = "key"

// geminiCredential returns the credential a Gemini client sent the way the
// Gemini API takes it: the "x-goog-api-key" header the SDKs use, or the
// "?key=" query parameter of plain REST calls. Both are read on the Gemini
// API routes only, so no other route starts accepting a credential in its
// URL.
func geminiCredential(r *http.Request) string {
	if !core.IsGeminiAPIPath(r.URL.Path) {
		return ""
	}
	if key := r.Header.Get("x-goog-api-key"); key != "" {
		return key
	}
	if r.URL.RawQuery == "" {
		return ""
	}
	return r.URL.Query().Get(geminiQueryKeyParam)
}

// stripGeminiQueryKey removes the "?key=" credential from the request URL of
// a Gemini API route, leaving every other parameter (alt=sse) in place. The
// access log already sees a redacted RequestURI; this keeps the key away from
// handlers, plugins and anything else that reads the URL after authentication.
func stripGeminiQueryKey(r *http.Request) {
	if r.URL.RawQuery == "" || !core.IsGeminiAPIPath(r.URL.Path) {
		return
	}
	query := r.URL.Query()
	if !query.Has(geminiQueryKeyParam) {
		return
	}
	query.Del(geminiQueryKeyParam)
	r.URL.RawQuery = query.Encode()
}

type interactionContinuationAllowedKey struct{}

func setInteractionContinuationAllowed(c *echo.Context, allowed bool) {
	if c == nil {
		return
	}
	req := c.Request()
	c.SetRequest(req.WithContext(context.WithValue(req.Context(), interactionContinuationAllowedKey{}, allowed)))
}

func interactionContinuationAllowed(ctx context.Context) bool {
	allowed, _ := ctx.Value(interactionContinuationAllowedKey{}).(bool)
	return allowed
}

// applyAuthKeyResult enriches the request context and request log entry with the
// authenticated managed key's identity, labels, and bound user path.
func applyAuthKeyResult(c *echo.Context, authResult authkeys.AuthenticationResult, userPathHeaderName string) {
	ctx := core.WithAuthKeyID(c.Request().Context(), authResult.ID)
	// The key's bound user path is the subtree it may administer and the
	// objects it may address; a key without one stays global.
	ctx = core.WithAccessScope(ctx, core.AccessScope{UserPath: strings.TrimSpace(authResult.UserPath)})
	ctx = withCredentialAPIAccess(ctx, authResult.APIAccess)
	dashboardAccess, _ := apiaccess.Flags(authResult.APIAccess)
	ctx = context.WithValue(ctx, interactionContinuationAllowedKey{}, dashboardAccess)
	if len(authResult.AllowedModels) > 0 {
		ctx = core.WithCredentialAllowedModels(ctx, authResult.AllowedModels)
	}
	if len(authResult.Labels) > 0 {
		// Key labels join any labels the tagging middleware already
		// extracted from request headers; duplicates collapse.
		ctx = core.WithRequestLabels(ctx, core.MergeLabels(core.RequestLabelsFromContext(ctx), authResult.Labels))
	}
	if userPath := strings.TrimSpace(authResult.UserPath); userPath != "" {
		ctx = core.WithEffectiveUserPath(ctx, userPath)
		ctx = core.WithUserPathHeaderName(ctx, userPathHeaderName)
		if snapshot := core.GetRequestSnapshot(ctx); snapshot != nil {
			ctx = core.WithRequestSnapshot(ctx, snapshot.WithUserPathHeader(userPath, userPathHeaderName))
		}
		c.Request().Header.Set(userPathHeaderName, userPath)
		requestlog.EnrichEntryWithUserPath(c, userPath)
	}
	c.SetRequest(c.Request().WithContext(ctx))
	setAuthenticationUserHeader(c, strings.TrimSpace(authResult.UserPath))
	requestlog.EnrichEntryWithAuthKeyID(c, authResult.ID)
}

// setAuthenticationUserHeader publishes the authenticated identity's user path
// on the response. An empty path means the request has no identity to report,
// so the header is removed rather than sent empty: that both keeps the header
// off responses that never had a user path and hides an identity installed by
// outer middleware.
func setAuthenticationUserHeader(c *echo.Context, userPath string) {
	if c == nil {
		return
	}
	header := c.Response().Header()
	trimmed := strings.TrimSpace(userPath)
	if trimmed == "" {
		header.Del(ext.AuthenticationUserHeader)
		return
	}
	header.Set(ext.AuthenticationUserHeader, trimmed)
}

// unauthenticatedUserPath is the user path of a request whose caller was not
// identified.
const unauthenticatedUserPath = "/"

// disownCallerClaims resets the user path and drops the labels of a request
// that failed authentication. Until a caller is identified both are only
// what its headers claimed, and a rejected request must not be recorded
// under a path or with labels its caller merely named. A deployment without
// authentication never rejects a request, so the headers stay their source
// there.
func disownCallerClaims(c *echo.Context) {
	ctx := core.WithEffectiveUserPath(c.Request().Context(), unauthenticatedUserPath)
	ctx = core.WithoutRequestLabels(ctx)
	c.SetRequest(c.Request().WithContext(ctx))
	requestlog.EnrichEntryWithUserPath(c, unauthenticatedUserPath)
	requestlog.ClearEntryLabels(c)
}

func authFailureMessage(err error) string {
	if err == nil {
		return "invalid API key"
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "authentication unavailable"
	}
	message := strings.TrimSpace(err.Error())
	if message == "" {
		return "invalid API key"
	}
	return message
}

func authenticationError(c *echo.Context, message string) *core.GatewayError {
	disownCallerClaims(c)
	requestlog.EnrichEntryWithError(c, string(core.ErrorTypeAuthentication), message)
	return core.NewAuthenticationError("", message)
}

func authenticationErrorWithRequestLog(c *echo.Context, requestLogMessage, responseMessage string) *core.GatewayError {
	disownCallerClaims(c)
	requestlog.EnrichEntryWithError(c, string(core.ErrorTypeAuthentication), requestLogMessage)
	return core.NewAuthenticationError("", responseMessage)
}
