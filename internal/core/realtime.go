package core

import (
	"context"
	"net/http"
	"strings"
)

// Realtime session intents. An empty intent opens a conversation
// (speech-to-speech) session; the named intents select a provider's specialized
// realtime surface, which differs in endpoint, session config, and event
// namespace. The model routes the request inside the gateway either way.
const (
	RealtimeIntentTranscription = "transcription"
	RealtimeIntentTranslation   = "translation"
)

// RealtimeRequest carries the resolved parameters for opening a realtime
// (speech-to-speech) websocket session. The model selects the provider; the
// optional Provider hint mirrors the audio endpoints. CallID, when set, attaches
// to an existing WebRTC/SIP call as a sideband websocket instead of opening a
// fresh model session. Intent, when set, asks the provider for one of the
// specialized session types above.
type RealtimeRequest struct {
	Model    string
	Provider string
	CallID   string
	Intent   string
}

// HasIntent reports whether the request asks for the given session intent.
func (r *RealtimeRequest) HasIntent(intent string) bool {
	if r == nil {
		return false
	}
	return EqualRealtimeIntent(r.Intent, intent)
}

// EqualRealtimeIntent compares two session intents, accepting padded and
// differently cased input (Postel) so every provider compares intents the same
// way.
func EqualRealtimeIntent(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// RealtimeTarget describes the upstream websocket a provider exposes for realtime
// sessions. For providers that speak the OpenAI realtime event schema, realtime
// is a transport concern, not a translation concern: the provider's schema is
// the wire format, so the gateway only needs the dial URL and the credential
// headers to inject. A provider with its own websocket protocol adds a
// Translator. Headers must never be logged.
type RealtimeTarget struct {
	URL          string
	Headers      http.Header
	Subprotocols []string
	// HTTPClient is the provider's outbound client. The websocket is dialed
	// through it so the provider's proxy_url, an extension's proxy selection,
	// and the gateway's TLS trust apply as they do to its HTTP calls. Nil
	// dials through the shared default client.
	HTTPClient *http.Client
	// PinSessionModel, when non-empty, names the model the gateway must force
	// into the client's session.update frames. Providers set it when the
	// upstream URL carries no model — as in OpenAI transcription sessions —
	// so the session payload, not the URL, selects the model; pinning keeps
	// that selection on the model the caller was authorized for. Providers
	// whose URL fixes the model leave it empty and no frame mapping happens.
	PinSessionModel string
	// MeterInputAudio asks the gateway to bill the session from the input audio
	// it relays, at the model's per-second input rate, when the session reports
	// no usage of its own. Providers set it for session types that may report
	// nothing: OpenAI translation sessions emit only transcript and audio
	// deltas and never a usage event, and a transcription session whose model
	// omits usage from its completed event reports nothing either. Such a
	// session is then recorded with its real duration instead of as free.
	//
	// It is a fallback, not a second meter: a session that recorded even one
	// usage entry of its own is already billed, and metering the same audio on
	// top of it would double-count the session. Session types that always
	// report their own usage leave it false and are never metered.
	MeterInputAudio bool
	// Translator, when set, converts the session between the OpenAI realtime
	// event schema the client speaks and the provider's own websocket protocol.
	// It holds the state of one session, so a provider returns a fresh one with
	// every target. Nil relays frames verbatim.
	Translator RealtimeTranslator
}

// RealtimeTranslator converts one realtime session between the OpenAI realtime
// event schema and a provider's native websocket protocol, so a client written
// against the OpenAI schema reaches a provider that does not speak it. The
// relay calls ClientEvent and ProviderEvent from different goroutines, so an
// implementation guards the state the two share.
type RealtimeTranslator interface {
	// ClientEvent translates one client event. It returns the provider messages
	// to send upstream and the events to answer the client with directly:
	// acknowledgements and errors for events the provider has no counterpart
	// for. Either may be empty.
	ClientEvent(frame []byte) (upstream, replies [][]byte)
	// ProviderEvent translates one provider message into the events the client
	// receives. It returns none for a message the client has no use for.
	ProviderEvent(frame []byte) [][]byte
}

// RealtimeSessionOpener is an optional RealtimeTranslator capability for a
// provider whose websocket says nothing when a session opens. Open returns the
// events the client receives before any frame is relayed, such as the
// session.created an OpenAI realtime client expects first.
type RealtimeSessionOpener interface {
	Open() [][]byte
}

// RealtimeUsage is the token usage of one translated realtime session. The
// audio counts are the part of each total that was audio, which is priced at
// the model's audio rates.
type RealtimeUsage struct {
	InputTokens       int
	OutputTokens      int
	InputAudioTokens  int
	OutputAudioTokens int
}

// RealtimeUsageReporter is an optional RealtimeTranslator capability for a
// provider that reports usage in its own protocol, where the gateway's usage
// tap, which reads OpenAI realtime events, cannot see it. The translator adds
// the usage up and the gateway records it once, when the session ends.
type RealtimeUsageReporter interface {
	Usage() RealtimeUsage
}

// RealtimeProvider is implemented by providers that expose a realtime websocket
// endpoint: an OpenAI-compatible one, or a native one behind a Translator. It is
// optional, like AudioProvider, so providers without realtime support simply
// omit it.
type RealtimeProvider interface {
	RealtimeTarget(ctx context.Context, req *RealtimeRequest) (*RealtimeTarget, error)
}

// RealtimeIntentProvider is implemented by realtime providers that serve one or
// more specialized session intents. It is optional: a provider that omits it
// serves conversation sessions only, and the gateway rejects a specialized
// intent for its models instead of silently opening a conversation session in
// its place. A provider reports an intent only when every realtime surface it
// exposes honors it — websocket, WebRTC calls, and client secrets alike.
type RealtimeIntentProvider interface {
	SupportsRealtimeIntent(intent string) bool
}

// RealtimeRouter resolves a realtime target for a request. The Router implements
// it by routing on the model (optionally constrained by a provider hint), so it
// backs both the typed /v1/realtime route and the /p/{provider}/v1/realtime
// passthrough upgrade.
type RealtimeRouter interface {
	RealtimeTarget(ctx context.Context, req *RealtimeRequest) (*RealtimeTarget, error)
}

// RealtimeHTTPTarget describes an upstream HTTPS endpoint for realtime call
// signaling (WebRTC SDP exchange, ephemeral client secrets). Like the websocket
// target, it carries only the dial URL and the credential headers to inject;
// headers must never be logged.
type RealtimeHTTPTarget struct {
	URL     string
	Headers http.Header
}

// RealtimeCallProvider is implemented by providers that expose OpenAI-compatible
// realtime HTTP signaling endpoints: SDP exchange for WebRTC calls and ephemeral
// client secrets for browser clients. It is optional, like RealtimeProvider;
// websocket-only realtime providers simply omit it.
type RealtimeCallProvider interface {
	RealtimeCallTarget(ctx context.Context, req *RealtimeRequest) (*RealtimeHTTPTarget, error)
	RealtimeClientSecretTarget(ctx context.Context, req *RealtimeRequest) (*RealtimeHTTPTarget, error)
}

// RealtimeCallRouter resolves realtime HTTP signaling targets for a request. The
// Router implements it by routing on the model, mirroring RealtimeRouter.
type RealtimeCallRouter interface {
	RealtimeCallTarget(ctx context.Context, req *RealtimeRequest) (*RealtimeHTTPTarget, error)
	RealtimeClientSecretTarget(ctx context.Context, req *RealtimeRequest) (*RealtimeHTTPTarget, error)
}
