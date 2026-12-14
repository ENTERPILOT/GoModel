package usage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/enterpilot/gomodel/config"
)

func TestBuildLoggerConfigStreamDisconnectGrace(t *testing.T) {
	tests := []struct {
		name    string
		seconds int
		want    time.Duration
	}{
		{name: "off by default"},
		{name: "seconds", seconds: 120, want: 2 * time.Minute},
		{name: "a negative value is off", seconds: -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := buildLoggerConfig(config.UsageConfig{Enabled: true, StreamDisconnectGrace: tt.seconds})

			assert.Equal(t, tt.want, cfg.StreamDisconnectGrace)
		})
	}
}
