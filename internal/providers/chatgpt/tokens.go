package chatgpt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

// defaultRefreshTokenURL is the OAuth token endpoint the Codex CLI uses for
// ChatGPT sign-ins.
const defaultRefreshTokenURL = "https://auth.openai.com/oauth/token" //nolint:gosec // G101: a public endpoint URL, not a credential.

// codexOAuthClientID is the public OAuth client Codex CLI presents when
// refreshing a ChatGPT session.
const codexOAuthClientID = "app_EMoamEEZ73f0CkXaXp7hrann"

// refreshTokenLeadTime refreshes before the access token's exp claim, so an
// in-flight request is not sent with a token that expires while it runs.
const refreshTokenLeadTime = 5 * time.Minute

// refreshTokenTimeout bounds the OAuth refresh-token grant.
const refreshTokenTimeout = 45 * time.Second

// maxRefreshResponseSize bounds the OAuth response read into memory. Token
// responses are small; a larger body is malformed or hostile.
const maxRefreshResponseSize = 64 * 1024

// refreshTokenResponse is the subset of the OAuth grant response GoModel needs.
type refreshTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// tokenSource owns the current ChatGPT access token and refreshes it from the
// configured refresh token. The refresh token can rotate on every grant, so
// managed credentials persist the pair after each successful refresh.
type tokenSource struct {
	mu          sync.Mutex
	client      *http.Client
	endpoint    string
	name        string
	access      string
	refresh     string
	tokenUpdate providers.CredentialTokenUpdater
}

func newTokenSource(cfg providers.ProviderConfig, opts providers.ProviderOptions) *tokenSource {
	access := cfg.APIKey
	if len(cfg.APIKeys) > 0 {
		access = cfg.APIKeys[0]
	}
	source := &tokenSource{
		endpoint:    defaultRefreshTokenURL,
		name:        opts.ClientName("chatgpt"),
		access:      access,
		refresh:     cfg.RefreshToken,
		tokenUpdate: opts.TokenUpdater,
		client:      opts.HTTPClient,
	}
	if source.client == nil {
		source.client = &http.Client{Timeout: refreshTokenTimeout}
	}
	return source
}

func (s *tokenSource) Token(ctx context.Context, force bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !force && s.access != "" && tokenUsable(s.access) {
		return s.access, nil
	}
	if s.refresh == "" {
		if s.access != "" {
			return s.access, nil
		}
		return "", core.NewAuthenticationError("chatgpt",
			"missing ChatGPT access token; set CHATGPT_API_KEY or refresh_token")
	}
	response, err := s.request(ctx, s.refresh)
	if err != nil {
		return "", err
	}
	if response.AccessToken == "" {
		return "", core.NewAuthenticationError("chatgpt", "ChatGPT token refresh returned no access token")
	}
	s.access = response.AccessToken
	if response.RefreshToken != "" {
		s.refresh = response.RefreshToken
	}
	if s.tokenUpdate != nil {
		persistCtx := context.WithoutCancel(ctx)
		if err := s.tokenUpdate(persistCtx, s.name, s.access, s.refresh); err != nil {
			return "", fmt.Errorf("persist refreshed ChatGPT tokens: %w", err)
		}
	}
	return s.access, nil
}

func (s *tokenSource) request(ctx context.Context, refreshToken string) (*refreshTokenResponse, error) {
	body := fmt.Sprintf(`{"client_id":%q,"grant_type":"refresh_token","refresh_token":%q}`, codexOAuthClientID, refreshToken)
	//nolint:gosec // G704: the endpoint is provider configuration, not request-controlled.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	//nolint:gosec // G704: the request targets the configured OAuth endpoint.
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, core.NewProviderError("chatgpt", http.StatusBadGateway, "failed to refresh ChatGPT token", err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxRefreshResponseSize))
	if err != nil {
		return nil, core.NewProviderError("chatgpt", http.StatusBadGateway, "failed to read ChatGPT token refresh response", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, core.NewAuthenticationError("chatgpt", "ChatGPT token refresh failed")
	}
	var response refreshTokenResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return nil, core.NewProviderError("chatgpt", http.StatusBadGateway, "invalid ChatGPT token refresh response", err)
	}
	return &response, nil
}

// Refreshable reports whether the source can mint a new access token.
func (s *tokenSource) Refreshable() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refresh != ""
}

func tokenUsable(token string) bool {
	exp := expFromToken(token)
	return exp.IsZero() || time.Now().Before(exp.Add(-refreshTokenLeadTime))
}

func isAuthenticationError(err error) bool {
	var gatewayErr *core.GatewayError
	return errors.As(err, &gatewayErr) && gatewayErr.StatusCode == http.StatusUnauthorized
}
