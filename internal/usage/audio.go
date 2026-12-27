package usage

import (
	"bytes"
	"time"

	"github.com/goccy/go-json"

	"github.com/google/uuid"

	"github.com/enterpilot/gomodel/internal/core"
)

const (
	endpointAudioSpeech         = "/v1/audio/speech"
	endpointAudioTranscriptions = "/v1/audio/transcriptions"
	endpointAudioTranslations   = "/v1/audio/translations"

	// rawKeyInputCharacters and rawKeyAudioSeconds are the RawData keys that carry
	// the non-token billable units audio providers do not report as tokens: input
	// characters for text-to-speech and input audio duration for transcription.
	// cost.go prices them via PerCharacterInput / PerSecondInput respectively.
	rawKeyInputCharacters = "input_characters"
	rawKeyAudioSeconds    = "audio_seconds"

	// rawKeyAudioOutputSeconds carries the synthesized speech duration the gateway
	// measures from the returned audio, priced via PerSecondOutput. rawKeyAudioOutputFormat
	// records the output codec so cost.go can flag a duration it could not measure
	// (opus/aac/flac) rather than reporting a silent zero.
	rawKeyAudioOutputSeconds = "audio_output_seconds"
	rawKeyAudioOutputFormat  = "audio_output_format"
)

// ExtractFromSpeechRequest builds a usage entry for a text-to-speech request.
// Speech responses are binary audio with no provider-reported usage, so the
// billable units are derived locally: the input character count (per-character
// models such as tts-1) and the synthesized audio duration (per-second-output
// models such as gpt-4o-mini-tts), both recorded in RawData so the interaction
// stays observable and pricing can apply. output is the returned audio and
// format its response_format/MIME type; duration is measured for wav/pcm/mp3
// (see measureSpeechDurationSeconds). model is the resolved route
// model (not the raw user input) so the row groups and prices consistently with
// the pricing lookup, mirroring the transcription extractor.
func ExtractFromSpeechRequest(input string, output []byte, format, requestID, model, provider string, pricing ...*core.ModelPricing) *UsageEntry {
	var seconds float64
	var measured bool
	if len(output) > 0 {
		seconds, measured = measureSpeechDurationSeconds(output, format)
	}
	return speechUsageEntry(input, seconds, measured, format, requestID, model, provider, pricing...)
}

// ExtractFromStreamedSpeechRequest builds the same entry for a relayed response,
// whose duration a SpeechDurationMeter measured as the audio streamed past
// instead of from a retained body.
func ExtractFromStreamedSpeechRequest(input string, meter *SpeechDurationMeter, format, requestID, model, provider string, pricing ...*core.ModelPricing) *UsageEntry {
	seconds, measured := meter.Seconds()
	return speechUsageEntry(input, seconds, measured, format, requestID, model, provider, pricing...)
}

func speechUsageEntry(input string, seconds float64, measured bool, format, requestID, model, provider string, pricing ...*core.ModelPricing) *UsageEntry {
	entry := &UsageEntry{
		ID:        uuid.New().String(),
		RequestID: requestID,
		Timestamp: time.Now().UTC(),
		Model:     model,
		Provider:  provider,
		Endpoint:  endpointAudioSpeech,
	}

	raw := map[string]any{}
	if chars := len([]rune(input)); chars > 0 {
		raw[rawKeyInputCharacters] = chars
	}
	// Record the output codec whenever it is known, even for an empty body, so an
	// unmeasurable format still surfaces a cost caveat in cost.go rather than a
	// silent zero. Record the measured duration only when the gateway can compute
	// it from the returned audio (wav/pcm/mp3).
	if codec := normalizeAudioFormat(format); codec != "" {
		raw[rawKeyAudioOutputFormat] = codec
	}
	if measured {
		raw[rawKeyAudioOutputSeconds] = seconds
	}
	if len(raw) > 0 {
		entry.RawData = raw
	}

	applyUsageCosts(entry, provider, endpointAudioSpeech, pricing...)

	return entry
}

// transcriptionUsage mirrors the optional usage object transcription providers
// return. Type names the provider's own billable unit ("tokens" or "duration");
// whisper omits the object entirely. Seconds carries the duration for OpenAI's
// gpt-4o transcription models, AudioDurationSeconds for providers such as
// Cortecs that report the audio length under that name.
type transcriptionUsage struct {
	Type                 string  `json:"type"`
	InputTokens          int     `json:"input_tokens"`
	OutputTokens         int     `json:"output_tokens"`
	TotalTokens          int     `json:"total_tokens"`
	Seconds              float64 `json:"seconds"`
	AudioDurationSeconds float64 `json:"audio_duration_seconds"`
}

// reportedSeconds returns the audio duration the usage object carries, under
// whichever member name the provider uses.
func (u *transcriptionUsage) reportedSeconds() float64 {
	if u == nil {
		return 0
	}
	if u.Seconds > 0 {
		return u.Seconds
	}
	return u.AudioDurationSeconds
}

// tokenBilled reports that the provider named tokens as the billable unit, so
// the audio duration must not be charged on top of (or instead of) them — even
// when it reported a zero count.
func (u *transcriptionUsage) tokenBilled() bool {
	if u == nil {
		return false
	}
	return u.Type == "tokens" || u.InputTokens+u.OutputTokens+u.TotalTokens > 0
}

// ExtractFromTranscriptionResponse builds a usage entry for a speech-to-text
// request. The response body is proxied verbatim; when it is JSON it may carry a
// usage object (token- or duration-based) or a verbose_json duration. Providers
// and response formats that report neither (whisper text/srt/vtt, Groq,
// ElevenLabs) are priced from the uploaded audio's own duration, so the same
// call costs the same whatever format it asked for.
func ExtractFromTranscriptionResponse(body, audio []byte, requestID, model, provider string, pricing ...*core.ModelPricing) *UsageEntry {
	return extractFromAudioTextResponse(body, audio, requestID, model, provider, endpointAudioTranscriptions, pricing...)
}

// sseDataPrefix opens a server-sent event payload line.
var sseDataPrefix = []byte("data:")

// TranscriptUsageBody returns the JSON object the transcription and translation
// extractors read a provider's reported usage from. A buffered transcript
// already is that object and passes through unchanged. A relayed transcript is
// a stream of server-sent events whose terminal transcript.text.done event
// carries the usage; its payload is returned so a streamed call is priced from
// the provider's own numbers instead of falling back to the upload duration.
// A body carrying no usage event is returned as-is, leaving that fallback in
// place.
func TranscriptUsageBody(body []byte) []byte {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] == '{' {
		return body
	}
	var usageEvent []byte
	for line := range bytes.Lines(trimmed) {
		payload := bytes.TrimSpace(line)
		if !bytes.HasPrefix(payload, sseDataPrefix) {
			continue
		}
		payload = bytes.TrimSpace(payload[len(sseDataPrefix):])
		if len(payload) == 0 || payload[0] != '{' {
			continue
		}
		// Later events win: the transcript closes with the usage-bearing one.
		var event struct {
			Usage json.RawMessage `json:"usage"`
		}
		if json.Unmarshal(payload, &event) == nil && len(event.Usage) > 0 {
			usageEvent = payload
		}
	}
	if usageEvent != nil {
		return usageEvent
	}
	return body
}

// ExtractFromTranslationResponse builds a usage entry for an audio translation
// request while preserving the translations endpoint in usage records.
func ExtractFromTranslationResponse(body, audio []byte, requestID, model, provider string, pricing ...*core.ModelPricing) *UsageEntry {
	return extractFromAudioTextResponse(body, audio, requestID, model, provider, endpointAudioTranslations, pricing...)
}

func extractFromAudioTextResponse(body, audio []byte, requestID, model, provider, endpoint string, pricing ...*core.ModelPricing) *UsageEntry {
	entry := &UsageEntry{
		ID:        uuid.New().String(),
		RequestID: requestID,
		Timestamp: time.Now().UTC(),
		Model:     model,
		Provider:  provider,
		Endpoint:  endpoint,
	}

	var parsed struct {
		Usage *transcriptionUsage `json:"usage"`
		// Duration is the verbose_json transcript length, which OpenAI and Groq
		// both report even when they report no usage object at all.
		Duration any `json:"duration"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		if u := parsed.Usage; u != nil {
			entry.InputTokens = u.InputTokens
			entry.OutputTokens = u.OutputTokens
			entry.TotalTokens = u.TotalTokens
			if entry.TotalTokens == 0 {
				entry.TotalTokens = u.InputTokens + u.OutputTokens
			}
		}
	}
	// A provider that reported tokens has named its own billable unit, so the
	// duration is not a second charge on the same audio (whisper-1 publishes
	// both a token rate and a per-second rate for it). Otherwise the duration is
	// the billable unit: the reported one, then the verbose_json duration, then
	// the upload the gateway already holds — so the same call costs the same
	// whether the transcript comes back as json, text, srt or vtt.
	var seconds float64
	tokenBilled := parsed.Usage.tokenBilled()
	if !tokenBilled {
		if reported := parsed.Usage.reportedSeconds(); reported > 0 {
			seconds = reported
		} else if duration, ok := numericFloat(parsed.Duration); ok && duration > 0 {
			seconds = duration
		} else if measured, ok := measureUploadDurationSeconds(audio); ok {
			seconds = measured
		}
	}
	if seconds > 0 {
		entry.RawData = map[string]any{rawKeyAudioSeconds: seconds}
	}

	applyUsageCosts(entry, provider, endpoint, pricing...)
	// Nothing billable was reported or measurable: a duration-priced model then
	// costs $0, which reads as a free call rather than an unrecorded one. A
	// provider that named tokens as the billable unit did report its usage, so a
	// zero-token response of that shape is an authoritative $0 — not a gap.
	if entry.CostsCalculationCaveat == "" && seconds <= 0 && entry.TotalTokens == 0 && !tokenBilled &&
		audioDurationAffectsCost(effectiveEndpointPricing(endpoint, entry.Timestamp, pricing...)) {
		entry.CostsCalculationCaveat = caveatAudioMissingUsage
	}

	return entry
}
