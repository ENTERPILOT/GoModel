package ratelimit

import (
	"testing"
	"time"

	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/stretchr/testify/require"
)

type recordingLogger struct {
	entries []*usage.UsageEntry
	closed  bool
}

func (l *recordingLogger) Write(entry *usage.UsageEntry) { l.entries = append(l.entries, entry) }
func (l *recordingLogger) Config() usage.Config          { return usage.Config{Enabled: true} }
func (l *recordingLogger) Close() error                  { l.closed = true; return nil }

func TestUsageTapFeedsTokenWindowsAndDelegates(t *testing.T) {
	service := newTestService(t, Rule{
		Subject:       "/team",
		PeriodSeconds: PeriodMinuteSeconds,
		MaxTokens:     new(int64(1000)),
	})
	inner := &recordingLogger{}
	tap := NewUsageTap(inner, service)

	tap.Write(&usage.UsageEntry{UserPath: "/team/alice", TotalTokens: 40})
	tap.Write(&usage.UsageEntry{UserPath: "/team/alice", TotalTokens: 60, CacheType: "exact"}) // cache hit: skipped
	tap.Write(&usage.UsageEntry{UserPath: "/other", TotalTokens: 500})                         // unmatched path
	tap.Write(nil)

	status := service.Statuses(time.Now().UTC())[0]
	require.Equal(t, int64(40), status.TokensUsed)
	require.Len(t, inner.entries, 4)
	require.True(t, tap.Config().Enabled)
	err := tap.Close()
	require.NoError(t, err)
	require.True(t, inner.closed)
}

// refusingLogger records the entries written with WriteWait and refuses them.
type refusingLogger struct {
	recordingLogger
	waited []*usage.UsageEntry
}

func (l *refusingLogger) WriteWait(entry *usage.UsageEntry) bool {
	l.waited = append(l.waited, entry)
	return false
}

func TestUsageTapForwardsWriteWait(t *testing.T) {
	service := newTestService(t, Rule{
		Subject:       "/team",
		PeriodSeconds: PeriodMinuteSeconds,
		MaxTokens:     new(int64(1000)),
	})
	inner := &refusingLogger{}
	tap := NewUsageTap(inner, service)

	require.False(t, usage.WriteWait(tap, &usage.UsageEntry{UserPath: "/team/alice", TotalTokens: 40}), "the wrapped logger's answer is returned")
	require.Equal(t, int64(40), service.Statuses(time.Now().UTC())[0].TokensUsed)
	require.Len(t, inner.waited, 1)
	require.Empty(t, inner.entries)
}

func TestUsageTapChargesExecutedProviderAndModel(t *testing.T) {
	service := newTestService(t,
		Rule{Scope: ScopeProvider, Subject: "openai-eu", PeriodSeconds: PeriodMinuteSeconds, MaxTokens: new(int64(1000))},
		Rule{Scope: ScopeModel, Subject: "gpt-4o", PeriodSeconds: PeriodMinuteSeconds, MaxTokens: new(int64(1000))},
	)
	tap := NewUsageTap(&recordingLogger{}, service)

	// Entries record the executed instance name (falls back to type when absent).
	tap.Write(&usage.UsageEntry{UserPath: "/team", Provider: "openai", ProviderName: "openai-eu", Model: "gpt-4o", TotalTokens: 30})
	tap.Write(&usage.UsageEntry{UserPath: "/team", Provider: "openai-eu", Model: "gpt-4o-mini", TotalTokens: 20})

	byScope := map[RuleScope]Status{}
	for _, status := range service.Statuses(time.Now().UTC()) {
		byScope[status.Rule.Scope] = status
	}
	require.Equal(t, int64(50), byScope[ScopeProvider].TokensUsed)
	require.Equal(t, int64(30), byScope[ScopeModel].TokensUsed)
}

func TestNewUsageTapWithoutServiceReturnsInner(t *testing.T) {
	inner := &recordingLogger{}
	got := NewUsageTap(inner, nil)
	require.Equal(t, usage.LoggerInterface(inner), got)
	got = NewUsageTap(nil, nil)
	require.Nil(t, got)
}

type stampingLogger struct {
	recordingLogger
	stamped []*usage.UsageEntry
}

func (l *stampingLogger) StampBilling(entry *usage.UsageEntry) { l.stamped = append(l.stamped, entry) }

// Stamping an entry's billing fields reaches the taps beneath this one and
// charges no token window: the entry is not recorded yet.
func TestUsageTapForwardsBillingStampWithoutChargingTokens(t *testing.T) {
	service := newTestService(t, Rule{
		Subject:       "/team",
		PeriodSeconds: PeriodMinuteSeconds,
		MaxTokens:     new(int64(1000)),
	})
	inner := &stampingLogger{}
	entry := &usage.UsageEntry{UserPath: "/team/alice", TotalTokens: 40}

	usage.StampBilling(NewUsageTap(inner, service), entry)

	require.Equal(t, []*usage.UsageEntry{entry}, inner.stamped)
	require.Empty(t, inner.entries)
	require.Zero(t, service.Statuses(time.Now().UTC())[0].TokensUsed)
}
