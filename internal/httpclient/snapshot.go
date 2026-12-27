package httpclient

// SettingsSnapshot is an opaque handle to every process-wide setting this
// package holds: TLS trust, the request timeouts, the stream idle timeout and
// the idle pool size. A reload that fails after installing replacement
// settings uses it to put the serving generation's values back. A new
// process-wide setting belongs here too, so a rejected reload cannot leak it.
type SettingsSnapshot struct {
	tls                          TLSSnapshot
	timeoutSeconds               int64
	responseHeaderTimeoutSeconds int64
	streamIdleTimeoutConfigured  bool
	streamIdleTimeoutSeconds     int64
	maxIdleConnsPerHost          int64
}

// SnapshotSettings captures the currently installed settings. It holds the
// configured values, not the resolved ones, so env var overrides keep applying
// on top of whatever is restored.
func SnapshotSettings() SettingsSnapshot {
	return SettingsSnapshot{
		tls:                          SnapshotTLS(),
		timeoutSeconds:               configuredTimeoutSeconds.Load(),
		responseHeaderTimeoutSeconds: configuredResponseHeaderTimeoutSeconds.Load(),
		streamIdleTimeoutConfigured:  streamIdleTimeoutConfigured.Load(),
		streamIdleTimeoutSeconds:     configuredStreamIdleTimeoutSeconds.Load(),
		maxIdleConnsPerHost:          configuredMaxIdleConnsPerHost.Load(),
	}
}

// RestoreSettings reinstalls settings captured by SnapshotSettings.
func RestoreSettings(s SettingsSnapshot) {
	RestoreTLS(s.tls)
	configuredTimeoutSeconds.Store(s.timeoutSeconds)
	configuredResponseHeaderTimeoutSeconds.Store(s.responseHeaderTimeoutSeconds)
	configuredStreamIdleTimeoutSeconds.Store(s.streamIdleTimeoutSeconds)
	streamIdleTimeoutConfigured.Store(s.streamIdleTimeoutConfigured)
	configuredMaxIdleConnsPerHost.Store(s.maxIdleConnsPerHost)
}
