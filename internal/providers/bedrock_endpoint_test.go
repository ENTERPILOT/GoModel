package providers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsBedrockDestination(t *testing.T) {
	tests := []struct {
		baseURL string
		want    bool
	}{
		// No endpoint, or a bare region: the adapter builds the AWS hostname.
		{baseURL: "", want: true},
		{baseURL: "  ", want: true},
		{baseURL: "us-east-1", want: true},
		{baseURL: " eu-central-1 ", want: true},
		{baseURL: "us-gov-west-1", want: true},
		{baseURL: "cn-north-1", want: true},
		{baseURL: "eusc-de-east-1", want: true},

		{baseURL: "https://bedrock-runtime.us-east-1.amazonaws.com", want: true},
		{baseURL: "https://bedrock.us-east-1.amazonaws.com/", want: true},
		{baseURL: "https://bedrock-mantle.us-east-2.api.aws/openai/v1/responses", want: true},
		{baseURL: "https://bedrock-runtime.eu-west-1.api.aws", want: true},
		{baseURL: "https://bedrock-runtime-fips.us-east-1.amazonaws.com", want: true},
		{baseURL: "https://bedrock-fips.us-gov-west-1.amazonaws.com", want: true},
		{baseURL: "https://bedrock-runtime.us-gov-west-1.amazonaws.com", want: true},
		{baseURL: "https://bedrock-runtime.cn-north-1.amazonaws.com.cn", want: true},
		{baseURL: "https://bedrock-runtime.cn-northwest-1.api.amazonwebservices.com.cn", want: true},
		{baseURL: "https://bedrock-runtime.eusc-de-east-1.amazonaws.eu", want: true},
		{baseURL: "https://vpce-0a1b2c3d4e5f-abcdefgh.bedrock-runtime.us-east-1.vpce.amazonaws.com", want: true},
		{baseURL: "https://vpce-0a1b2c3d4e5f-abcdefgh-us-east-1a.bedrock.us-east-1.vpce.amazonaws.com", want: true},
		{baseURL: "https://vpce-0a1b2c3d4e5f-abcdefgh.bedrock-runtime.cn-north-1.vpce.amazonaws.com.cn", want: true},
		{baseURL: "HTTPS://Bedrock-Runtime.US-East-1.AmazonAWS.com.", want: true},
		{baseURL: " https://bedrock-runtime.us-east-1.amazonaws.com:443 ", want: true},

		{baseURL: "http://127.0.0.1:18082", want: false},
		{baseURL: "https://proxy.example/bedrock", want: false},
		{baseURL: "http://bedrock-runtime.us-east-1.amazonaws.com", want: false},
		{baseURL: "https://bedrock-runtime.us-east-1.amazonaws.com:8443", want: false},
		{baseURL: "https://bedrock-runtime.us-east-1.amazonaws.com:bad", want: false},
		{baseURL: "https://bedrock-runtime.us-east-1.amazonaws.com.evil.example", want: false},
		{baseURL: "https://bedrock-runtime.us-east-1.amazonaws.com@evil.example", want: false},
		{baseURL: "https://user:pass@bedrock-runtime.us-east-1.amazonaws.com", want: false},
		{baseURL: "https://evil.example/bedrock-runtime.us-east-1.amazonaws.com", want: false},
		{baseURL: "https://evil.example?x=://bedrock-runtime.us-east-1.amazonaws.com", want: false},
		{baseURL: "https://evilbedrock-runtime.us-east-1.amazonaws.com", want: false},
		{baseURL: "https://bedrock-runtime.us-east-1.evilamazonaws.com", want: false},
		{baseURL: "https://x.bedrock-runtime.us-east-1.amazonaws.com", want: false},
		// Other names under AWS domains are not Bedrock: a bucket, a region
		// label that is really another service, a customer's endpoint service.
		// Non-ASCII letters that lowercase to ASCII: dialed as punycode.
		{baseURL: "https://bedrock-runtime.eusc-de-east-1.api.amazonwebserv\u0130ces.eu", want: false},
		{baseURL: "https://bedrock-runtime.eusc-de-east-1.api.amazonwebserv%C4%B0ces.eu", want: false},
		{baseURL: "https://bedroc\u212a-runtime.us-east-1.amazonaws.com", want: false},
		{baseURL: "https://bedrock-runtime.s3.amazonaws.com", want: false},
		{baseURL: "https://bedrock.s3.us-east-1.amazonaws.com", want: false},
		{baseURL: "https://s3.us-east-1.amazonaws.com", want: false},
		{baseURL: "https://vpce-0a1b.vpce-svc-0c1d.us-east-1.vpce.amazonaws.com", want: false},
		{baseURL: "https://bedrock-runtime.us-east-1.vpce.amazonaws.com", want: false},
		// A bare value is used as the region in the hostname, so it has to be
		// one.
		{baseURL: "evil.example", want: false},
		{baseURL: "s3", want: false},
		{baseURL: "us-east-1.evil.example", want: false},
		{baseURL: "bedrock-runtime.us-east-1.amazonaws.com", want: false},
		{baseURL: "https:bedrock-runtime.us-east-1.amazonaws.com", want: false},
		{baseURL: "://", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.baseURL, func(t *testing.T) {
			assert.Equal(t, tt.want, IsBedrockDestination(tt.baseURL))
		})
	}
}

func TestHostAWSCredentialsWithheld(t *testing.T) {
	const custom = "https://proxy.example/bedrock"
	tests := []struct {
		name string
		cfg  ProviderConfig
		keys *Keyring
		want bool
	}{
		{name: "managed, keyless, custom endpoint", cfg: ProviderConfig{Managed: true, BaseURL: custom}, keys: NewKeyring(), want: true},
		{name: "managed, own key, custom endpoint", cfg: ProviderConfig{Managed: true, BaseURL: custom}, keys: NewKeyring("own")},
		{name: "managed, keyless, AWS endpoint", cfg: ProviderConfig{Managed: true, BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com"}, keys: NewKeyring()},
		{name: "managed, keyless, region", cfg: ProviderConfig{Managed: true, BaseURL: "us-east-1"}, keys: NewKeyring()},
		{name: "managed, keyless, default endpoint", cfg: ProviderConfig{Managed: true}, keys: NewKeyring()},
		{name: "declared, keyless, custom endpoint", cfg: ProviderConfig{BaseURL: custom}, keys: NewKeyring()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, HostAWSCredentialsWithheld(tt.cfg, tt.keys))
		})
	}
}
