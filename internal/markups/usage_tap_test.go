package markups

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/usage"
)

type recordingLogger struct {
	entries []*usage.UsageEntry
	closed  bool
}

func (l *recordingLogger) Write(entry *usage.UsageEntry) { l.entries = append(l.entries, entry) }
func (l *recordingLogger) Config() usage.Config          { return usage.Config{Enabled: true} }
func (l *recordingLogger) Close() error                  { l.closed = true; return nil }

func TestUsageTapStampsBilledCostAndDelegates(t *testing.T) {
	svc, err := New(config.PricingConfig{Markups: map[string]float64{"openai/": 25}}, testCatalog, false)
	require.NoError(t, err)
	inner := &recordingLogger{}
	tap := NewUsageTap(inner, svc)

	tap.Write(&usage.UsageEntry{ProviderName: "openai", Provider: "openai", Model: "gpt-5", TotalCost: new(4.0)})
	tap.Write(nil)

	require.Len(t, inner.entries, 2)
	require.NotNil(t, inner.entries[0].BilledCost)
	require.InDelta(t, 5.0, *inner.entries[0].BilledCost, 1e-12)
	require.Nil(t, inner.entries[1])
	require.True(t, tap.Config().Enabled)
	require.NoError(t, tap.Close())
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
	svc, err := New(config.PricingConfig{Markups: map[string]float64{"openai/": 25}}, testCatalog, false)
	require.NoError(t, err)
	inner := &refusingLogger{}
	tap := NewUsageTap(inner, svc)

	entry := &usage.UsageEntry{ProviderName: "openai", Provider: "openai", Model: "gpt-5", TotalCost: new(4.0)}
	require.False(t, usage.WriteWait(tap, entry), "the wrapped logger's answer is returned")
	require.Len(t, inner.waited, 1)
	require.NotNil(t, inner.waited[0].BilledCost)
	require.InDelta(t, 5.0, *inner.waited[0].BilledCost, 1e-12)
	require.Empty(t, inner.entries)
}

func TestNewUsageTapWithoutServiceReturnsLogger(t *testing.T) {
	inner := &recordingLogger{}
	require.Same(t, inner, NewUsageTap(inner, nil))
}

type publishingLogger struct {
	recordingLogger
	publisher usage.LiveEventPublisher
}

func (l *publishingLogger) SetLivePublisher(p usage.LiveEventPublisher) { l.publisher = p }

type nopPublisher struct{}

func (nopPublisher) PublishUsageEvent(string, *usage.UsageEntry) {}

func TestUsageTapForwardsLivePublisher(t *testing.T) {
	svc, err := New(config.PricingConfig{}, testCatalog, false)
	require.NoError(t, err)
	inner := &publishingLogger{}
	tap := NewUsageTap(inner, svc)

	publisherSetter, ok := tap.(interface {
		SetLivePublisher(usage.LiveEventPublisher)
	})
	require.True(t, ok, "tap must expose SetLivePublisher so live dashboard events keep flowing")
	publisherSetter.SetLivePublisher(nopPublisher{})
	assert.Equal(t, nopPublisher{}, inner.publisher)

	// A wrapped logger without live support is left alone.
	NewUsageTap(&recordingLogger{}, svc).(*UsageTap).SetLivePublisher(nopPublisher{})
}

// Stamping gives an entry the billed cost Write would record, without
// recording it, for every tap of the chain: a provider the caller does not
// owe is billed at zero.
func TestUsageTapStampsBillingWithoutRecording(t *testing.T) {
	svc, err := New(config.PricingConfig{Markups: map[string]float64{"/": 25}}, testCatalog, false)
	require.NoError(t, err)
	inner := &recordingLogger{}
	logger := usage.NewBillableTap(NewUsageTap(inner, svc), func(providerName string) bool { return providerName != "anthropic" })
	owed := &usage.UsageEntry{ProviderName: "openai", Provider: "openai", Model: "gpt-5", TotalCost: new(4.0)}
	own := &usage.UsageEntry{ProviderName: "anthropic", Provider: "anthropic", Model: "claude", TotalCost: new(4.0)}

	usage.StampBilling(logger, owed)
	usage.StampBilling(logger, own)

	require.NotNil(t, owed.BilledCost)
	require.InDelta(t, 5.0, *owed.BilledCost, 1e-12)
	require.NotNil(t, own.BilledCost)
	require.Zero(t, *own.BilledCost)
	require.Empty(t, inner.entries)

	// Without the stamp, recording alone bills the entry.
	owed.BilledCost = nil
	logger.Write(owed)
	require.Len(t, inner.entries, 1)
	require.NotNil(t, inner.entries[0].BilledCost)
	require.InDelta(t, 5.0, *inner.entries[0].BilledCost, 1e-12, "recording stamps the same billed cost again")
}
