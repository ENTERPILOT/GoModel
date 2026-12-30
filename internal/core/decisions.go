package core

import (
	"context"

	"github.com/goccy/go-json"
)

// DecisionRequest is the part of an OpenAI Decisions request the gateway
// reads: the model it routes on and the input guardrails inspect. The
// questions and every other member reach the provider unchanged.
type DecisionRequest struct {
	Model string `json:"model"`
	// Input is the text or user messages the questions are asked about, as
	// sent: a string, or messages of input_text and input_image parts.
	Input json.RawMessage `json:"input,omitempty"`
}

// DecisionsProvider answers OpenAI Decisions requests (POST /v1/decisions).
// The request and response bodies are OpenAI's wire format: a provider whose
// upstream has another decision API translates both, so callers always see
// OpenAI's shapes.
type DecisionsProvider interface {
	Decisions(ctx context.Context, req *PassthroughRequest) (*PassthroughResponse, error)
}

// DecisionsSystemOneEndpoint is the Endpoint the gateway sets on a Decisions
// request whose model answers System One, sent to a provider that serves both
// that and OpenAI's Decisions API (azure: Microsoft-Decision-1 and
// gpt-6-luna). Such a provider translates the request to System One instead
// of forwarding it; every other Decisions request carries "decisions".
const DecisionsSystemOneEndpoint = "systemone"

// GeminiDecisionRequest is the part of a Gemini Decisions request the gateway
// reads: the model it routes on and the input guardrails inspect. The
// questions reach the provider unchanged.
type GeminiDecisionRequest struct {
	Model string `json:"model"`
	// Input is the content the questions are asked about, as sent: a string,
	// a content block, or a list of content blocks.
	Input json.RawMessage `json:"input,omitempty"`
}

// GeminiDecisionsProvider serves Google's Gemini Decisions API (POST
// /v1beta/decisions). A request whose Endpoint is DecisionsSystemOneEndpoint
// carries a System One request instead: Gemini asks System One's questions
// under the same names, so the provider translates that request and the
// answer, and the caller sees System One's shapes. Every other request is
// Gemini's own and is forwarded as sent.
type GeminiDecisionsProvider interface {
	GeminiDecisions(ctx context.Context, req *PassthroughRequest) (*PassthroughResponse, error)
}

// RoutableGeminiDecisions routes a GeminiDecisionsProvider request by
// provider type, preferring req.ProviderName when set.
type RoutableGeminiDecisions interface {
	GeminiDecisions(ctx context.Context, providerType string, req *PassthroughRequest) (*PassthroughResponse, error)
}

// DecisionImageReader is an optional DecisionsProvider capability: whether
// the provider can answer a Decisions request whose input holds images. A
// provider that does not implement it is assumed to read them.
type DecisionImageReader interface {
	DecisionsReadImages() bool
}

// RoutableDecisions routes a Decisions request by provider type, preferring
// req.ProviderName when set, and lists the provider types that serve it.
type RoutableDecisions interface {
	Decisions(ctx context.Context, providerType string, req *PassthroughRequest) (*PassthroughResponse, error)
	DecisionsProviderTypes() []string
}
