package gateway

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

// trackedInputFiles resolves every input file to openai and counts lookups.
type trackedInputFiles struct {
	lookups int
}

func (f *trackedInputFiles) ResolveBatchInputFileProvider(context.Context, string) (string, bool, error) {
	f.lookups++
	return "openai", true, nil
}

// A global caller may name the provider that holds its input file. A scoped
// caller's file always goes through the resolver, which checks ownership, and
// is hidden when there is no resolver to check it.
func TestBatchInputFileProviderType(t *testing.T) {
	global := context.Background()
	scoped := core.WithAccessScope(global, core.AccessScope{UserPath: "/team/alpha"})
	tests := []struct {
		name         string
		ctx          context.Context
		hint         string
		noResolver   bool
		want         string
		wantLookups  int
		wantNotFound bool
	}{
		{name: "global caller names the provider", ctx: global, hint: "anthropic", want: "anthropic"},
		{name: "global caller without a hint", ctx: global, want: "openai", wantLookups: 1},
		{name: "global caller without a resolver", ctx: global, noResolver: true},
		{name: "scoped caller's hint is ignored", ctx: scoped, hint: "anthropic", want: "openai", wantLookups: 1},
		{name: "scoped caller without a resolver", ctx: scoped, hint: "anthropic", noResolver: true, wantNotFound: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := &trackedInputFiles{}
			var resolver BatchInputFileProviderResolver
			if !tt.noResolver {
				resolver = files
			}
			req := &core.BatchRequest{InputFileID: "file_alpha"}
			if tt.hint != "" {
				req.Metadata = map[string]string{"provider": tt.hint}
			}

			got, err := batchInputFileProviderType(tt.ctx, resolver, req)

			assert.Equal(t, tt.wantLookups, files.lookups)
			if tt.wantNotFound {
				var gatewayErr *core.GatewayError
				require.ErrorAs(t, err, &gatewayErr)
				assert.Equal(t, http.StatusNotFound, gatewayErr.HTTPStatusCode())
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
