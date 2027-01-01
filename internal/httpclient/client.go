// Package httpclient provides a centralized HTTP client factory with unified configuration.
package httpclient

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/enterpilot/gomodel/egress"
)

// ClientConfig holds configuration options for creating HTTP clients
type ClientConfig struct {
	// MaxIdleConns controls the maximum number of idle (keep-alive) connections across all hosts
	MaxIdleConns int

	// MaxIdleConnsPerHost controls the maximum idle (keep-alive) connections to keep per-host
	MaxIdleConnsPerHost int

	// IdleConnTimeout is the maximum amount of time an idle (keep-alive) connection will remain idle before closing itself
	IdleConnTimeout time.Duration

	// Timeout specifies a time limit for requests made by the client
	Timeout time.Duration

	// DialTimeout is the maximum amount of time a dial will wait for a connect to complete
	DialTimeout time.Duration

	// KeepAlive specifies the interval between keep-alive probes for an active network connection
	KeepAlive time.Duration

	// TLSHandshakeTimeout specifies the maximum amount of time to wait for a TLS handshake
	TLSHandshakeTimeout time.Duration

	// ResponseHeaderTimeout specifies the amount of time to wait for a server's response headers
	ResponseHeaderTimeout time.Duration

	// HTTP2SendPingTimeout is how long an HTTP/2 connection may stay silent
	// before the transport pings it to check it is still alive. Zero disables
	// the health check.
	HTTP2SendPingTimeout time.Duration

	// HTTP2PingTimeout is how long the transport waits for a ping reply before
	// closing the connection, so requests multiplexed on a connection that died
	// silently fail instead of hanging. Zero uses net/http's default (15s).
	HTTP2PingTimeout time.Duration

	// Proxy selects the outbound proxy for each request. Nil keeps the
	// process-wide HTTP_PROXY / HTTPS_PROXY / NO_PROXY behaviour; a function
	// returning nil sends that request directly.
	Proxy func(*http.Request) (*url.URL, error)

	// DialGuard, when non-nil, checks every resolved peer and proxy target
	// address before opening a connection.
	DialGuard *DialGuardPolicy
}

// getEnvDuration reads a duration from an environment variable, returning the default if not set or invalid.
// Accepts either plain integers (interpreted as seconds) or Go duration strings (e.g., "10m", "1h30m").
func getEnvDuration(key string, defaultVal time.Duration) time.Duration {
	val := os.Getenv(key)
	if val == "" {
		return defaultVal
	}
	// Try parsing as integer seconds first (simpler for env config)
	if secs, err := strconv.Atoi(val); err == nil {
		return time.Duration(secs) * time.Second
	}
	// Fall back to Go duration format (e.g., "10m", "1h30m")
	if d, err := time.ParseDuration(val); err == nil {
		return d
	}
	return defaultVal
}

// configuredTimeoutSeconds hold config-file timeout defaults installed by
// SetConfiguredTimeouts at startup. Zero means "not configured" and falls back
// to the built-in default.
var (
	configuredTimeoutSeconds               atomic.Int64
	configuredResponseHeaderTimeoutSeconds atomic.Int64
)

// DefaultMaxIdleConnsPerHost is the built-in idle (keep-alive) pool size per
// upstream host. Each provider has its own transport, so this is effectively
// the provider's pool; it is sized for HTTP/1.1 self-hosted backends serving
// hundreds of concurrent requests.
const DefaultMaxIdleConnsPerHost = 512

// configuredMaxIdleConnsPerHost holds the pool size installed by
// SetConfiguredMaxIdleConnsPerHost. Zero means "not configured" and falls back
// to DefaultMaxIdleConnsPerHost.
var configuredMaxIdleConnsPerHost atomic.Int64

// defaultHTTP2HealthCheckTimeout bounds both how long an HTTP/2 connection may
// stay silent before it is pinged and how long the ping may go unanswered.
const defaultHTTP2HealthCheckTimeout = 15 * time.Second

// SetConfiguredMaxIdleConnsPerHost installs the config-file (`http:` block)
// idle pool size per upstream host, already overlaid with the
// HTTP_MAX_IDLE_CONNS_PER_HOST env var. Non-positive values clear it back to
// DefaultMaxIdleConnsPerHost, because net/http reads zero as a pool of two.
func SetConfiguredMaxIdleConnsPerHost(n int) {
	configuredMaxIdleConnsPerHost.Store(int64(max(n, 0)))
}

// ConfiguredMaxIdleConnsPerHost returns the value installed by
// SetConfiguredMaxIdleConnsPerHost, or 0 when none is.
func ConfiguredMaxIdleConnsPerHost() int {
	return int(configuredMaxIdleConnsPerHost.Load())
}

func maxIdleConnsPerHost() int {
	if n := configuredMaxIdleConnsPerHost.Load(); n > 0 {
		return int(n)
	}
	return DefaultMaxIdleConnsPerHost
}

// SetConfiguredTimeouts installs the config-file (`http:` block) timeout
// defaults, in seconds. App startup calls this once before providers are
// constructed. The HTTP_TIMEOUT / HTTP_RESPONSE_HEADER_TIMEOUT env vars still
// take precedence, matching the project-wide env-over-YAML convention.
// Non-positive values clear the configured default.
func SetConfiguredTimeouts(timeoutSeconds, responseHeaderTimeoutSeconds int) {
	configuredTimeoutSeconds.Store(int64(max(timeoutSeconds, 0)))
	configuredResponseHeaderTimeoutSeconds.Store(int64(max(responseHeaderTimeoutSeconds, 0)))
}

func configuredOrDefault(configured *atomic.Int64, fallback time.Duration) time.Duration {
	if secs := configured.Load(); secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return fallback
}

// DefaultConfig returns a ClientConfig with sensible defaults for API clients.
// Timeout values match OpenAI/Anthropic SDK defaults (10 minutes).
// Precedence for the two request timeouts, highest first:
//   - HTTP_TIMEOUT / HTTP_RESPONSE_HEADER_TIMEOUT env vars (seconds, or Go
//     duration format)
//   - the config-file `http:` block installed via SetConfiguredTimeouts
//   - the built-in 600s default
func DefaultConfig() ClientConfig {
	defaultLongTimeout := 600 * time.Second
	idlePerHost := maxIdleConnsPerHost()
	return ClientConfig{
		MaxIdleConns:          idlePerHost,
		MaxIdleConnsPerHost:   idlePerHost,
		IdleConnTimeout:       90 * time.Second,
		Timeout:               getEnvDuration("HTTP_TIMEOUT", configuredOrDefault(&configuredTimeoutSeconds, defaultLongTimeout)),
		DialTimeout:           30 * time.Second,
		KeepAlive:             30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: getEnvDuration("HTTP_RESPONSE_HEADER_TIMEOUT", configuredOrDefault(&configuredResponseHeaderTimeoutSeconds, defaultLongTimeout)),
		HTTP2SendPingTimeout:  defaultHTTP2HealthCheckTimeout,
		HTTP2PingTimeout:      defaultHTTP2HealthCheckTimeout,
	}
}

// NewHTTPClient creates a new HTTP client with the provided configuration.
// If config is nil, DefaultConfig() is used.
//
// The client's transport follows the process-wide TLS trust installed with
// SetConfiguredTLS: a change or rollback applies to the next request on every
// client, so a client created while a later-rejected reload had its settings
// installed does not keep them.
func NewHTTPClient(config *ClientConfig) *http.Client {
	if config == nil {
		cfg := DefaultConfig()
		config = &cfg
	}

	dt := &dynamicTransport{config: *config}
	dt.current()
	return &http.Client{
		Transport:     dt,
		Timeout:       config.Timeout,
		CheckRedirect: stopCrossOriginRedirects,
	}
}

// dynamicTransport is the RoundTripper behind every client this package
// creates. It owns one *http.Transport bound to the trust configuration that
// was installed when it was built, and swaps in a fresh one when the
// installed configuration changes. Pooled connections opened under the old
// trust are closed with it.
type dynamicTransport struct {
	config ClientConfig
	active atomic.Pointer[boundTransport]
}

type boundTransport struct {
	trust *trustState
	rt    *http.Transport
	// headerVariants holds pooled transports for per-attempt response-header
	// timeout overrides (see WithAttemptTimeouts), keyed by duration.
	headerVariants headerTimeoutVariants
}

// current returns the transport for the installed trust configuration,
// building it first if the configuration changed since the last request.
func (d *dynamicTransport) current() *http.Transport {
	b := d.bound(trust.Load())
	return b.rt
}

// bound returns the transport set for the installed trust configuration,
// rebuilding it when the configuration changed since the last request.
func (d *dynamicTransport) bound(state *trustState) *boundTransport {
	if b := d.active.Load(); b != nil && b.trust == state {
		return b
	}
	fresh := &boundTransport{trust: state, rt: newTransport(&d.config, state)}
	for {
		old := d.active.Load()
		if old != nil && old.trust == state {
			// Another request rebuilt it first.
			return old
		}
		if d.active.CompareAndSwap(old, fresh) {
			if old != nil {
				old.closeIdleConnections()
			}
			return fresh
		}
	}
}

func (d *dynamicTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	state := trust.Load()
	b := d.bound(state)
	if headerTimeout, ok := responseHeaderTimeoutOverride(req.Context(), d.config.ResponseHeaderTimeout); ok {
		return b.headerVariants.get(headerTimeout, func() *http.Transport {
			cfg := d.config
			cfg.ResponseHeaderTimeout = headerTimeout
			return newTransport(&cfg, state)
		}).RoundTrip(req)
	}
	return b.rt.RoundTrip(req)
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach the pool.
func (d *dynamicTransport) CloseIdleConnections() {
	if b := d.active.Load(); b != nil {
		b.closeIdleConnections()
	}
}

func (b *boundTransport) closeIdleConnections() {
	b.rt.CloseIdleConnections()
	b.headerVariants.closeIdleConnections()
}

// CurrentTransport returns the *http.Transport a client created by this
// package currently sends through, so callers can inspect its settings such
// as the proxy function. It reports false for any other client, including one
// whose transport a caller wrapped.
func CurrentTransport(client *http.Client) (*http.Transport, bool) {
	if client == nil {
		return nil, false
	}
	dt, ok := client.Transport.(*dynamicTransport)
	if !ok {
		return nil, false
	}
	return dt.current(), true
}

func newTransport(config *ClientConfig, state *trustState) *http.Transport {
	proxy := config.Proxy
	if proxy == nil {
		proxy = http.ProxyFromEnvironment
	}
	dialContext := egress.DialWith((&net.Dialer{
		Timeout:   config.DialTimeout,
		KeepAlive: config.KeepAlive,
	}).DialContext)
	if config.DialGuard != nil {
		guard := newDialGuard(*config.DialGuard, config.DialTimeout, config.KeepAlive)
		dialContext = guard.dial
		proxy = guard.proxy(proxy)
	}
	return &http.Transport{
		Proxy:                 proxy,
		DialContext:           dialContext,
		MaxIdleConns:          config.MaxIdleConns,
		MaxIdleConnsPerHost:   config.MaxIdleConnsPerHost,
		IdleConnTimeout:       config.IdleConnTimeout,
		TLSHandshakeTimeout:   config.TLSHandshakeTimeout,
		ResponseHeaderTimeout: config.ResponseHeaderTimeout,
		ForceAttemptHTTP2:     true,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: config.HTTP2SendPingTimeout,
			PingTimeout:     config.HTTP2PingTimeout,
		},
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       state.tlsConfig(),
	}
}

// stopCrossOriginRedirects follows redirects like net/http's default policy
// while they stay on the original scheme, host, and port, and hands any other
// redirect back to the caller unfollowed. Following one would resend the
// request to another host: provider credentials that net/http does not strip
// (X-Api-Key, Api-Key, X-Goog-Api-Key, xi-api-key, ...), tokens a wrapping
// transport adds on every hop (Google OAuth), and, for 307 and 308, the
// request body.
func stopCrossOriginRedirects(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	origin := via[0].URL
	if req.URL.Scheme != origin.Scheme || !strings.EqualFold(req.URL.Host, origin.Host) {
		return http.ErrUseLastResponse
	}
	return nil
}

// maxRedirects matches net/http's default redirect limit.
const maxRedirects = 10

// NewDefaultHTTPClient creates a new HTTP client with default configuration.
// This is a convenience function equivalent to NewHTTPClient(nil).
func NewDefaultHTTPClient() *http.Client {
	return NewHTTPClient(nil)
}

// NewAWSSDKClient returns a client for aws-sdk-go-v2's WithHTTPClient on
// base's transport, or on the shared default transport when base is nil, so
// a provider's outbound proxy and the gateway's TLS trust both apply. The
// SDK's own client follows only 307 and 308 redirects, because a 301/302
// would replay a signed request; this client does the same, and like every
// client here it never follows a redirect to another origin.
func NewAWSSDKClient(base *http.Client) *http.Client {
	if base == nil {
		base = NewDefaultHTTPClient()
	}
	client := *base
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.Response == nil {
			return http.ErrUseLastResponse
		}
		switch req.Response.StatusCode {
		case http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			return stopCrossOriginRedirects(req, via)
		}
		return http.ErrUseLastResponse
	}
	return &client
}

// NewClientWithTimeout returns a client on the shared transport settings
// (proxy, TLS trust, dial and keep-alive tuning) whose overall request and
// response-header timeouts are both bound to timeout. Auxiliary callers that
// send credentials, such as vector stores and embedding endpoints, use it so
// they inherit operator trust settings instead of building bare clients; like
// every client here it never follows a redirect to another origin.
func NewClientWithTimeout(timeout time.Duration) *http.Client {
	cfg := DefaultConfig()
	if timeout > 0 {
		cfg.Timeout = timeout
		cfg.ResponseHeaderTimeout = timeout
	}
	return NewHTTPClient(&cfg)
}

// NewDownloadClient is NewClientWithTimeout with net/http's standard redirect
// policy: up to 10 hops, to any origin. Unauthenticated downloads such as the
// model catalog and the update check use it, because their hosts may redirect
// from http to https or to a separate file host. net/http still drops the
// Authorization and Cookie headers on a hop to another host.
func NewDownloadClient(timeout time.Duration) *http.Client {
	client := NewClientWithTimeout(timeout)
	client.CheckRedirect = nil
	return client
}
