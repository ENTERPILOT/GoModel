package bedrock

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrock"
	bedrocktypes "github.com/aws/aws-sdk-go-v2/service/bedrock/types"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListingDeniedIsNotAProviderFailure covers a principal that may invoke
// models but lacks bedrock:ListFoundationModels: the probe and the listing
// report "does not list models", so configured models keep the provider
// healthy. Rejected credentials share the 403 status and must stay a failure.
func TestListingDeniedIsNotAProviderFailure(t *testing.T) {
	tests := []struct {
		name            string
		errorType       string
		message         string
		wantUnsupported bool
	}{
		{
			name:            "missing list grant",
			errorType:       "AccessDeniedException",
			message:         "User: arn:aws:iam::123456789012:user/gateway is not authorized to perform: bedrock:ListFoundationModels",
			wantUnsupported: true,
		},
		{name: "expired key", errorType: "AccessDeniedException", message: "Bearer Token has expired"},
		{name: "rejected credentials", errorType: "UnrecognizedClientException", message: "The security token included in the request is invalid."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, _ := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Amzn-Errortype", tt.errorType)
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": tt.message})
			})
			p := &Provider{control: bedrock.New(bedrock.Options{
				Region:       "us-east-1",
				BaseEndpoint: awssdk.String(server.URL),
				Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
			})}

			_, listErr := p.ListModels(t.Context())
			for _, err := range []error{p.CheckAvailability(t.Context()), listErr} {
				require.Error(t, err)
				assert.Equal(t, tt.wantUnsupported, errors.Is(err, core.ErrModelListingUnsupported))
				gatewayErr, ok := errors.AsType[*core.GatewayError](err)
				require.True(t, ok)
				assert.Equal(t, http.StatusUnauthorized, gatewayErr.HTTPStatusCode())
				assert.Contains(t, err.Error(), tt.message)
			}
		})
	}
}

func TestFoundationModelMetadata(t *testing.T) {
	streaming := true
	noStreaming := false
	tests := []struct {
		name    string
		summary bedrocktypes.FoundationModelSummary
		want    *core.ModelMetadata
	}{
		{
			name: "vision model that streams",
			summary: bedrocktypes.FoundationModelSummary{
				ModelName:                  new(" Claude Sonnet 4.5 "),
				InputModalities:            []bedrocktypes.ModelModality{bedrocktypes.ModelModalityText, bedrocktypes.ModelModalityImage},
				OutputModalities:           []bedrocktypes.ModelModality{bedrocktypes.ModelModalityText},
				ResponseStreamingSupported: &streaming,
			},
			want: &core.ModelMetadata{
				DisplayName:  "Claude Sonnet 4.5",
				Modes:        []string{"chat"},
				Categories:   []core.ModelCategory{core.CategoryTextGeneration},
				Capabilities: map[string]bool{"vision": true, "streaming": true},
			},
		},
		{
			name: "text-only model without streaming",
			summary: bedrocktypes.FoundationModelSummary{
				InputModalities:            []bedrocktypes.ModelModality{bedrocktypes.ModelModalityText},
				ResponseStreamingSupported: &noStreaming,
			},
			want: &core.ModelMetadata{
				Modes:        []string{"chat"},
				Categories:   []core.ModelCategory{core.CategoryTextGeneration},
				Capabilities: map[string]bool{"streaming": false},
			},
		},
		{
			name:    "summary that reports nothing",
			summary: bedrocktypes.FoundationModelSummary{},
			want: &core.ModelMetadata{
				Modes:      []string{"chat"},
				Categories: []core.ModelCategory{core.CategoryTextGeneration},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := foundationModelMetadata(tt.summary)
			require.NotNil(t, got)
			assert.Equal(t, tt.want, got)
		})
	}
}
