package version

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestChannelFor(t *testing.T) {
	tests := []struct {
		app  string
		want string
	}{
		{AppCore, "core"},
		{AppPro, "pro"},
		{"gomodel pro", "pro"},
		{"  GoModel Pro  ", "pro"},
		{"Acme Gateway", "core"},
		{"", "core"},
	}
	for _, tt := range tests {
		t.Run(tt.app, func(t *testing.T) {
			got := ChannelFor(tt.app)
			require.Equal(t, tt.want, got, "ChannelFor(%q) = %q, want %q", tt.app, got, tt.want)
		})
	}
}

// The running distribution's channel is ChannelFor(App), so the update check
// and anything else reading the distribution name agree about the manifest.
func TestChannelFollowsApp(t *testing.T) {
	original := App
	t.Cleanup(func() { App = original })

	App = AppPro
	require.Equal(t, "pro", ChannelFor(App))

	App = AppCore
	require.Equal(t, "core", ChannelFor(App))
}
