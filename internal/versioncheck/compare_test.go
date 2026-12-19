package versioncheck

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsNewer(t *testing.T) {
	tests := []struct {
		name    string
		current string
		latest  string
		want    bool
	}{
		{"patch bump", "0.1.81", "0.1.82", true},
		{"minor bump", "0.1.81", "0.2.0", true},
		{"major bump", "0.9.9", "1.0.0", true},
		{"same version", "0.1.81", "0.1.81", false},
		{"older manifest", "0.1.82", "0.1.81", false},
		{"double digit patch beats single", "0.1.9", "0.1.10", true},
		{"v prefix on both sides", "v0.1.81", "v0.1.82", true},
		{"pro release bump", "1.0.0-pro", "1.1.0-pro", true},
		{"same pro release", "1.0.0-pro", "1.0.0-pro", false},
		{"prerelease superseded by final", "1.0.0-rc1", "1.0.0", true},
		{"final not superseded by prerelease", "1.0.0", "1.0.0-rc1", false},
		{"build metadata ignored", "1.0.0+core.0.1.81", "1.0.0", false},
		{"build metadata does not mask a bump", "1.0.0+core.0.1.81", "1.0.1", true},
		{"shorter current padded with zeroes", "1.0", "1.0.1", true},
		{"dev build never reports an update", "dev", "0.1.82", false},
		{"edge newer build", "edge.100.abc1234", "edge.101.def5678", true},
		{"edge same build", "edge.100.abc1234", "edge.100.abc1234", false},
		{"edge older build", "edge.101.def5678", "edge.100.abc1234", false},
		{"edge never compares with release", "edge.100.abc1234", "0.2.14", false},
		{"release never compares with edge", "0.2.14", "edge.101.def5678", false},
		{"empty current", "", "0.1.82", false},
		{"empty latest", "0.1.81", "", false},
		{"garbage manifest", "0.1.81", "<!doctype html>", false},
		{"later numeric prerelease", "1.0.0-rc1", "1.0.0-rc2", true},
		{"earlier numeric prerelease", "1.0.0-rc2", "1.0.0-rc1", false},
		{"dotted prerelease counts up", "1.0.0-rc.1", "1.0.0-rc.2", true},
		{"numeric prerelease field ranks below alphanumeric", "1.0.0-1", "1.0.0-alpha", true},
		{"longer prerelease supersedes its prefix", "1.0.0-rc", "1.0.0-rc.1", true},
		{"double digit prerelease beats single", "1.0.0-rc.9", "1.0.0-rc.10", true},
		{"identical pro suffix", "1.0.0-pro", "1.0.0-pro", false},
		// A distribution marker belongs in build metadata, which is excluded
		// from precedence, so a gateway never reports an update to itself.
		{"build metadata marker on the manifest", "1.0.0+core.0.1.83", "1.0.0+pro", false},
		{"build metadata marker on a prerelease", "1.2.3-beta.1+core.0.1.83", "1.2.3-beta.1+pro", false},
		{"build metadata does not mask a real bump", "1.2.3-beta.1+core.0.1.83", "1.2.4+pro", true},
		// The same marker as a prerelease suffix silently extends the
		// identifier and outranks the release it annotates.
		{"prerelease suffix would outrank its own release", "1.2.3-beta.1+core.0.1.83", "1.2.3-beta.1-pro", true},
		// A numeric identifier larger than an int must still rank below an
		// alphanumeric one rather than falling back to a lexical comparison.
		{"oversized numeric prerelease ranks below alphanumeric", "1.0.0-999999999999999999999", "1.0.0-2foo", true},
		{"oversized numeric prereleases compare by magnitude", "1.0.0-999999999999999999998", "1.0.0-999999999999999999999", true},
		{"longer numeric prerelease is the larger number", "1.0.0-9", "1.0.0-10", true},
		// Leading zeroes are invalid in a numeric identifier, so such a field
		// is alphanumeric and must not be length-compared as a number.
		{"zero padded field is not treated as a number", "1.0.0-007", "1.0.0-10", false},
		{"zero padded fields compare lexically", "1.0.0-007", "1.0.0-008", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsNewer(tt.current, tt.latest)
			require.Equal(t, tt.want, got, "IsNewer(%q, %q) = %v, want %v", tt.current, tt.latest, got, tt.want)
		})
	}
}

func TestParseEdgeCount(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want int
		ok   bool
	}{
		{"valid edge build", "edge.100.abc1234", 100, true},
		{"release version", "1.2.3", 0, false},
		{"legacy edge metadata", "1.2.3+edge.100.abc1234", 0, false},
		{"missing short sha", "edge.100", 0, false},
		{"nonnumeric count", "edge.two.abc1234", 0, false},
		{"zero count", "edge.0.abc1234", 0, false},
		{"negative count", "edge.-1.abc1234", 0, false},
		{"bad short sha", "edge.100.zzzzzzz", 0, false},
		{"short sha too short", "edge.100.abc123", 0, false},
		{"short sha too long", "edge.100.abc12345", 0, false},
		{"extra field", "edge.100.abc1234.extra", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseEdgeCount(tt.raw)
			require.Equal(t, tt.ok, ok, "parseEdgeCount(%q) ok", tt.raw)
			require.Equal(t, tt.want, got, "parseEdgeCount(%q) count", tt.raw)
		})
	}
}
