package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

// newCountingConnectProxy starts a local HTTP CONNECT proxy and returns its URL
// and the number of tunnels it has opened.
func newCountingConnectProxy(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	var connects atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, "dial failed", http.StatusBadGateway)
			return
		}
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		connects.Add(1)
		_, _ = client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close() }()
		go func() { _, _ = io.Copy(client, upstream); _ = client.Close() }()
	}))
	t.Cleanup(server.Close)
	return server.URL, &connects
}

// WebRTC signaling carries the provider's key, so it must leave through the
// proxy that key, or the provider, is configured with.
func TestRealtimeCalls_SignalingUsesTheProviderProxy(t *testing.T) {
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/sdp")
		w.Header().Set("Location", "/v1/realtime/calls/rtc_proxied")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("v=0 answer"))
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	t.Cleanup(upstream.Close)
	require.NoError(t, httpclient.SetConfiguredTLS(httpclient.TLSSettings{InsecureSkipVerify: true}))
	t.Cleanup(func() { _ = httpclient.SetConfiguredTLS(httpclient.TLSSettings{}) })

	tests := []struct {
		name string
		cfg  func(proxyURL string) providers.ProviderConfig
	}{
		{"provider proxy_url", func(proxyURL string) providers.ProviderConfig {
			return providers.ProviderConfig{APIKeys: []string{"sk-a"}, ProxyURL: proxyURL}
		}},
		{"API key proxy", func(proxyURL string) providers.ProviderConfig {
			return providers.ProviderConfig{APIKeys: []string{"sk-a"}, APIKeyProxyURLs: []string{proxyURL}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proxyURL, connects := newCountingConnectProxy(t)
			cfg := tt.cfg(proxyURL)
			cfg.Name, cfg.Type, cfg.BaseURL = "openai", "openai", upstream.URL+"/v1"

			factory := providers.NewProviderFactory()
			factory.Add(openai.Registration)
			provider, err := factory.Create(cfg)
			require.NoError(t, err)
			callProvider, ok := provider.(core.RealtimeCallProvider)
			require.True(t, ok)
			target, err := callProvider.RealtimeCallTarget(context.Background(), &core.RealtimeRequest{Model: "gpt-realtime"})
			require.NoError(t, err)

			mock := &realtimeWebRTCMock{
				mockProvider: &mockProvider{supportedModels: []string{"gpt-realtime"}},
				callTarget:   target,
			}
			handler := newRealtimeTestHandler(mock, nil)
			c, rec := echotest.Post(t, "/v1/realtime/calls?model=gpt-realtime", "v=0 offer", echotest.WithContentType("application/sdp"))
			require.NoError(t, handler.RealtimeCalls(c))
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			assert.EqualValues(t, 1, connects.Load(), "signaling must tunnel through the configured proxy")
		})
	}
}
