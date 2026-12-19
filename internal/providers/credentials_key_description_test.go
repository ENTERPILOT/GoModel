package providers

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
)

func TestCredentialsService_APIKeyDescriptions(t *testing.T) {
	tests := []struct {
		name         string
		keys         []string
		descriptions []string
		wantErr      string
	}{
		{
			name:         "each key keeps the description at its position",
			keys:         []string{"sk-a", "sk-b", "sk-c"},
			descriptions: []string{"Primary — chat", "", "Backup — team account"},
		},
		{
			// A description is a label: it is stored as written, not resolved
			// as a secret reference and not used as a key.
			name:         "a description that reads like a secret reference or a key is only a label",
			keys:         []string{"sk-a"},
			descriptions: []string{"${env:GOMODEL_TEST_UNSET_DESCRIPTION} sk-not-a-key"},
		},
		{
			name:         "a description of the longest length",
			keys:         []string{"sk-a"},
			descriptions: []string{strings.Repeat("ż", maxAPIKeyDescriptionLength)},
		},
		{
			name:         "a description that is too long",
			keys:         []string{"sk-a", "sk-b"},
			descriptions: []string{"", strings.Repeat("x", maxAPIKeyDescriptionLength+1)},
			wantErr:      "description of API key 2 is longer than 200 characters",
		},
		{
			name:         "more descriptions than keys",
			keys:         []string{"sk-a"},
			descriptions: []string{"Primary", "Backup"},
			wantErr:      "2 descriptions for 1 API keys; each description belongs to the API key at the same position",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			store := newFakeCredentialStore()
			svc, err := NewCredentialsService(ctx, newCredentialsTestFactory(t), NewModelRegistry(), store, nil, config.ResilienceConfig{}, nil)
			require.NoError(t, err)

			err = svc.Upsert(ctx, ManagedProviderCredential{Name: "accounts", Type: "test", APIKeys: tt.keys, APIKeyDescriptions: tt.descriptions, Enabled: true})
			if tt.wantErr != "" {
				fieldErr, ok := errors.AsType[*CredentialFieldError](err)
				require.True(t, ok, "error = %v", err)
				assert.Equal(t, CredentialFieldAPIKeyDescriptions, fieldErr.Field)
				assert.Equal(t, tt.wantErr, fieldErr.Message)
				_, getErr := store.Get(ctx, "accounts")
				require.ErrorIs(t, getErr, ErrCredentialNotFound, "a rejected save stores nothing")
				return
			}
			require.NoError(t, err)

			svc.mu.Lock()
			cfg := svc.configs["accounts"]
			svc.mu.Unlock()
			assert.Equal(t, tt.keys, cfg.APIKeys, "the provider is built from the keys alone")

			stored, err := store.Get(ctx, "accounts")
			require.NoError(t, err)
			assert.Equal(t, tt.descriptions, stored.APIKeyDescriptions)
		})
	}
}
