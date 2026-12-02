package gemini

import (
	"strings"
	"sync"

	"github.com/goccy/go-json"
	"github.com/google/uuid"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/realtime"
)

// OpenAI realtime translation events the translator reads and writes.
const (
	liveEventSessionUpdate   = "session.update"
	liveEventAudioAppend     = "session.input_audio_buffer.append"
	liveEventBareAudioAppend = "input_audio_buffer.append"
	liveEventSessionClose    = "session.close"
	liveEventOutputAudio     = "session.output_audio.delta"
	liveEventOutputText      = "session.output_transcript.delta"
	liveEventInputText       = "session.input_transcript.delta"
)

// Both directions carry PCM16 mono at 24 kHz, the only format an OpenAI
// translation session takes. Gemini resamples the input it is told the rate of
// and answers at 24 kHz natively.
const (
	liveSampleRate    = 24000
	liveInputMIMEType = "audio/pcm;rate=24000"
	// liveDefaultLanguage is the target language Gemini translates into when
	// the client names none.
	liveDefaultLanguage = "en"
)

// liveTranslator converts one Gemini Live Translate session to and from the
// OpenAI realtime translation events. The client updates the session, appends
// audio, and receives translated audio and transcript deltas; Gemini takes a
// setup message followed by realtimeInput audio and answers with serverContent.
//
// Gemini fixes the target language in the setup message, which must be the
// first one on the socket, while an OpenAI client names the language in a
// session.update after connecting. So the setup is held back until the first
// audio arrives, and the language cannot change after that.
type liveTranslator struct {
	model     string
	sessionID string

	// mu guards the fields below: client events and provider messages arrive on
	// different goroutines.
	mu            sync.Mutex
	language      string
	transcription map[string]any // input transcription config; nil when off
	started       bool           // the setup message was sent
	closed        bool           // the client closed the session
	usage         core.RealtimeUsage
}

func newLiveTranslator(model string) *liveTranslator {
	return &liveTranslator{
		model:     model,
		sessionID: newLiveID("sess"),
		language:  liveDefaultLanguage,
	}
}

// Open implements realtime.SessionOpener. Gemini is silent until it gets
// its setup message, so the session.created a client waits for comes from here.
func (t *liveTranslator) Open() [][]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return liveFrames(t.sessionEventLocked("session.created"))
}

// ClientEvent implements core.RealtimeTranslator.
func (t *liveTranslator) ClientEvent(frame []byte) (upstream, replies [][]byte) {
	var event struct {
		Type    string          `json:"type"`
		EventID string          `json:"event_id"`
		Audio   string          `json:"audio"`
		Session json.RawMessage `json:"session"`
	}
	if err := json.Unmarshal(frame, &event); err != nil {
		return nil, liveFrames(liveErrorEvent("invalid_event", "event is not valid JSON", "", ""))
	}
	switch event.Type {
	case liveEventAudioAppend, liveEventBareAudioAppend:
		return t.appendAudio(event.Audio, event.EventID)
	case liveEventSessionUpdate:
		return nil, liveFrames(t.updateSession(event.Session, event.EventID))
	case liveEventSessionClose:
		return t.closeSession()
	default:
		// The message names what is supported rather than echoing the type back.
		return nil, liveFrames(liveErrorEvent("invalid_value",
			"gemini realtime translation sessions support only the session.update, session.input_audio_buffer.append, and session.close events",
			"type", event.EventID))
	}
}

// appendAudio forwards one audio chunk, preceded by the setup message when it
// is the session's first.
func (t *liveTranslator) appendAudio(audio, eventID string) (upstream, replies [][]byte) {
	if audio == "" {
		return nil, liveFrames(liveErrorEvent("missing_audio", "audio is required", "audio", eventID))
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, liveFrames(liveErrorEvent("session_closed", "the session is closed", "", eventID))
	}
	if !t.started {
		t.started = true
		upstream = append(upstream, t.setupLocked())
	}
	return append(upstream, liveMarshal(map[string]any{
		"realtimeInput": map[string]any{
			"audio": map[string]any{"data": audio, "mimeType": liveInputMIMEType},
		},
	})), nil
}

// setupLocked builds the Gemini setup message. Both transcripts are always
// requested: the output transcript is part of every translation session, and
// asking for the input transcript up front lets the client switch it on later.
// The caller holds mu.
func (t *liveTranslator) setupLocked() []byte {
	return liveMarshal(map[string]any{
		"setup": map[string]any{
			"model": "models/" + t.model,
			"generationConfig": map[string]any{
				"responseModalities": []string{"AUDIO"},
				"translationConfig":  map[string]any{"targetLanguageCode": t.language},
			},
			"inputAudioTranscription":  map[string]any{},
			"outputAudioTranscription": map[string]any{},
		},
	})
}

// updateSession applies a session.update and answers it with the session in
// effect. The audio format is fixed, and audio in another format would be
// decoded as noise, so asking for one is an error.
func (t *liveTranslator) updateSession(session json.RawMessage, eventID string) []byte {
	type format struct {
		Type string `json:"type"`
		Rate int    `json:"rate"`
	}
	var update struct {
		Audio struct {
			Input struct {
				Format        *format         `json:"format"`
				Transcription json.RawMessage `json:"transcription"`
			} `json:"input"`
			Output struct {
				Format   *format `json:"format"`
				Language string  `json:"language"`
			} `json:"output"`
		} `json:"audio"`
	}
	if len(session) > 0 {
		if err := json.Unmarshal(session, &update); err != nil {
			return liveErrorEvent("invalid_session", "session is not a valid session object", "session", eventID)
		}
	}
	for _, f := range []*format{update.Audio.Input.Format, update.Audio.Output.Format} {
		if f != nil && ((f.Type != "" && f.Type != "audio/pcm") || (f.Rate != 0 && f.Rate != liveSampleRate)) {
			return liveErrorEvent("unsupported_audio_format",
				"gemini realtime translation sessions take and return PCM16 audio at 24 kHz only", "session.audio", eventID)
		}
	}
	// Absent keeps the current setting, null switches the transcript off, and
	// an object switches it on. Gemini transcribes with the translation model
	// itself, so the object is kept only to be reported back.
	var transcription map[string]any
	rawTranscription := update.Audio.Input.Transcription
	if len(rawTranscription) > 0 && string(rawTranscription) != "null" {
		if err := json.Unmarshal(rawTranscription, &transcription); err != nil || transcription == nil {
			return liveErrorEvent("invalid_session", "session.audio.input.transcription is not an object",
				"session.audio.input.transcription", eventID)
		}
	}
	language := strings.TrimSpace(update.Audio.Output.Language)

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return liveErrorEvent("session_closed", "the session is closed", "", eventID)
	}
	if language != "" && !strings.EqualFold(language, t.language) {
		if t.started {
			return liveErrorEvent("language_locked",
				"gemini fixes the target language when the first audio is sent: open a new session to translate into another language",
				"session.audio.output.language", eventID)
		}
		t.language = language
	}
	if len(rawTranscription) > 0 {
		t.transcription = transcription
	}
	return t.sessionEventLocked("session.updated")
}

// closeSession ends the client's audio. Gemini has no way to report that the
// remaining translation was flushed, so the session is confirmed closed at
// once; output still in flight keeps arriving until the client disconnects.
func (t *liveTranslator) closeSession() (upstream, replies [][]byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.started && !t.closed {
		upstream = liveFrames(liveMarshal(map[string]any{
			"realtimeInput": map[string]any{"audioStreamEnd": true},
		}))
	}
	t.closed = true
	return upstream, liveFrames(liveMarshal(map[string]any{
		"type":     "session.closed",
		"event_id": newLiveID("event"),
	}))
}

// sessionEventLocked builds a session.created or session.updated event in the
// OpenAI translation session shape. The caller holds mu.
func (t *liveTranslator) sessionEventLocked(eventType string) []byte {
	var transcription any
	if t.transcription != nil {
		transcription = t.transcription
	}
	return liveMarshal(map[string]any{
		"type":     eventType,
		"event_id": newLiveID("event"),
		"session": map[string]any{
			"id":    t.sessionID,
			"type":  "translation",
			"model": t.model,
			"audio": map[string]any{
				"input":  map[string]any{"noise_reduction": nil, "transcription": transcription},
				"output": map[string]any{"language": t.language},
			},
			"include": nil,
		},
	})
}

// ProviderEvent implements core.RealtimeTranslator. Translated audio and both
// transcripts become deltas. Usage has no event in the translation schema and
// is added up for Usage instead. Everything else Gemini sends is dropped: the
// setup acknowledgement and session resumption handles. Gemini reports an error
// by closing the socket with a reason, which the relay passes on.
func (t *liveTranslator) ProviderEvent(frame []byte) [][]byte {
	type transcript struct {
		Text string `json:"text"`
	}
	var message struct {
		UsageMetadata *liveUsageMetadata `json:"usageMetadata"`
		ServerContent *struct {
			ModelTurn *struct {
				Parts []struct {
					InlineData *struct {
						Data string `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"modelTurn"`
			InputTranscription  *transcript `json:"inputTranscription"`
			OutputTranscription *transcript `json:"outputTranscription"`
		} `json:"serverContent"`
	}
	if err := json.Unmarshal(frame, &message); err != nil {
		return nil
	}
	if message.UsageMetadata != nil {
		t.addUsage(message.UsageMetadata)
	}
	if message.ServerContent == nil {
		return nil
	}
	content := message.ServerContent
	var events [][]byte
	if in := content.InputTranscription; in != nil && in.Text != "" && t.wantsInputTranscript() {
		events = append(events, liveDelta(liveEventInputText, in.Text))
	}
	if out := content.OutputTranscription; out != nil && out.Text != "" {
		events = append(events, liveDelta(liveEventOutputText, out.Text))
	}
	if content.ModelTurn != nil {
		for _, part := range content.ModelTurn.Parts {
			if part.InlineData == nil || part.InlineData.Data == "" {
				continue
			}
			events = append(events, liveMarshal(map[string]any{
				"type":        liveEventOutputAudio,
				"event_id":    newLiveID("event"),
				"delta":       part.InlineData.Data,
				"sample_rate": liveSampleRate,
				"channels":    1,
				"format":      "pcm16",
			}))
		}
	}
	return events
}

// liveUsageMetadata is the usage Gemini attaches to a server message. Each one
// covers what was processed since the one before it, about a second of audio.
type liveUsageMetadata struct {
	PromptTokenCount      int                 `json:"promptTokenCount"`
	ResponseTokenCount    int                 `json:"responseTokenCount"`
	PromptTokensDetails   []liveModalityCount `json:"promptTokensDetails"`
	ResponseTokensDetails []liveModalityCount `json:"responseTokensDetails"`
}

type liveModalityCount struct {
	Modality   string `json:"modality"`
	TokenCount int    `json:"tokenCount"`
}

func liveAudioTokens(details []liveModalityCount) int {
	total := 0
	for _, detail := range details {
		if strings.EqualFold(detail.Modality, "AUDIO") {
			total += detail.TokenCount
		}
	}
	return total
}

func (t *liveTranslator) addUsage(u *liveUsageMetadata) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.usage.InputTokens += u.PromptTokenCount
	t.usage.OutputTokens += u.ResponseTokenCount
	t.usage.InputAudioTokens += liveAudioTokens(u.PromptTokensDetails)
	t.usage.OutputAudioTokens += liveAudioTokens(u.ResponseTokensDetails)
}

// Usage implements core.RealtimeUsageReporter: the tokens Gemini has reported
// for the session so far.
func (t *liveTranslator) Usage() core.RealtimeUsage {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.usage
}

func (t *liveTranslator) wantsInputTranscript() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.transcription != nil
}

func liveDelta(eventType, text string) []byte {
	return liveMarshal(map[string]any{
		"type":     eventType,
		"event_id": newLiveID("event"),
		"delta":    text,
	})
}

// liveErrorEvent builds an OpenAI realtime error event for an event the client
// got wrong. param names the offending field and clientEventID the event that
// caused it, when there is one.
func liveErrorEvent(code, message, param, clientEventID string) []byte {
	optional := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	return liveMarshal(map[string]any{
		"type":     "error",
		"event_id": newLiveID("event"),
		"error": map[string]any{
			"type":     string(core.ErrorTypeInvalidRequest),
			"code":     code,
			"message":  message,
			"param":    optional(param),
			"event_id": optional(clientEventID),
		},
	})
}

func newLiveID(prefix string) string {
	return prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")
}

// liveMarshal encodes a value that cannot fail to encode: only strings,
// numbers, booleans, nil, and maps and slices of them reach it.
func liveMarshal(v any) []byte {
	encoded, _ := json.Marshal(v)
	return encoded
}

func liveFrames(f ...[]byte) [][]byte {
	return f
}

var (
	_ core.RealtimeTranslator    = (*liveTranslator)(nil)
	_ realtime.SessionOpener     = (*liveTranslator)(nil)
	_ core.RealtimeUsageReporter = (*liveTranslator)(nil)
)
