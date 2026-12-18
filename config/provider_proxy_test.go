package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestProviderProxyReadsAURLOrAList(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		json    string
		want    ProviderProxy
		wantErr bool
	}{
		{name: "one proxy", yaml: `"http://proxy:3128"`, json: `"http://proxy:3128"`, want: ProviderProxy{URL: "http://proxy:3128"}},
		{name: "one per key", yaml: `["http://a:3128", "", "socks5://c:1080"]`, json: `["http://a:3128", "", "socks5://c:1080"]`, want: ProviderProxy{KeyURLs: []string{"http://a:3128", "", "socks5://c:1080"}}},
		{name: "a null entry is a key without a proxy", yaml: `[~, "http://b:3128"]`, json: `[null, "http://b:3128"]`, want: ProviderProxy{KeyURLs: []string{"", "http://b:3128"}}},
		{name: "unset", yaml: `~`, json: `null`},
		{name: "a mapping is rejected", yaml: `{url: "http://proxy:3128"}`, json: `{"url": "http://proxy:3128"}`, wantErr: true},
		{name: "a list of lists is rejected", yaml: `[["http://proxy:3128"]]`, json: `[["http://proxy:3128"]]`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fromYAML, fromJSON struct {
				Proxy ProviderProxy `yaml:"proxy_url" json:"proxy_url"`
			}
			yamlErr := yaml.Unmarshal([]byte("proxy_url: "+tt.yaml), &fromYAML)
			jsonErr := json.Unmarshal([]byte(`{"proxy_url": `+tt.json+`}`), &fromJSON)
			if tt.wantErr {
				require.Error(t, yamlErr)
				require.Error(t, jsonErr)
				return
			}
			require.NoError(t, yamlErr)
			require.NoError(t, jsonErr)
			assert.Equal(t, tt.want, fromYAML.Proxy)
			assert.Equal(t, tt.want, fromJSON.Proxy)
		})
	}
}

func TestProviderProxyWritesAURLOrAList(t *testing.T) {
	tests := []struct {
		name     string
		proxy    ProviderProxy
		wantYAML string
		wantJSON string
	}{
		{name: "one proxy", proxy: ProviderProxy{URL: "http://proxy:3128"}, wantYAML: "http://proxy:3128\n", wantJSON: `"http://proxy:3128"`},
		{name: "one per key", proxy: ProviderProxy{KeyURLs: []string{"", "http://b:3128"}}, wantYAML: "- \"\"\n- http://b:3128\n", wantJSON: `["","http://b:3128"]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotYAML, err := yaml.Marshal(tt.proxy)
			require.NoError(t, err)
			assert.Equal(t, tt.wantYAML, string(gotYAML))
			gotJSON, err := json.Marshal(tt.proxy)
			require.NoError(t, err)
			assert.JSONEq(t, tt.wantJSON, string(gotJSON))
		})
	}
	omitted, err := json.Marshal(struct {
		Proxy ProviderProxy `json:"proxy_url,omitzero"`
	}{})
	require.NoError(t, err)
	assert.JSONEq(t, `{}`, string(omitted))
}
