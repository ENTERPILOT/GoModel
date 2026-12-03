package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRawProviderConfigHasProxy(t *testing.T) {
	tests := []struct {
		name string
		cfg  RawProviderConfig
		want bool
	}{
		{name: "none", cfg: RawProviderConfig{}},
		{name: "proxy_url", cfg: RawProviderConfig{ProxyURL: "http://proxy:3128"}, want: true},
		{name: "blank proxy_url", cfg: RawProviderConfig{ProxyURL: "  "}},
		{name: "a key proxy", cfg: RawProviderConfig{APIKeyProxyURLs: []string{"", "http://proxy:3128"}}, want: true},
		{name: "blank key proxies", cfg: RawProviderConfig{APIKeyProxyURLs: []string{"", " "}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.cfg.HasProxy())
		})
	}
}
