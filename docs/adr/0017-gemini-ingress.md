# ADR-0017: Native Gemini API Ingress

## Status

Accepted

## Context

GoModel exposes OpenAI-compatible (`/v1/chat/completions`, `/v1/responses`, `/v1/embeddings`)
and Anthropic-compatible (`/v1/messages`, `/v1/messages/count_tokens`, `/v1/messages/batches`)
public ingress surfaces. Clients and SDKs built on Google's `@google/genai` SDK speak the
**Gemini Generative Language API** dialect under `/v1beta/models` instead:

- `POST /v1beta/models/<model>:generateContent`
- `POST /v1beta/models/<model>:streamGenerateContent?alt=sse`
- `POST /v1beta/models/<model>:countTokens`
- `GET /v1beta/models`
- `GET /v1beta/models/<model>`

Today those clients can only reach GoModel through the opaque passthrough route
`/p/gemini/...`, which forwards bytes verbatim to a Gemini upstream only and bypasses
managed gateway capabilities: virtual model aliases, failover, budgets, rate limits,
workflow policies, guardrails, model allowlists, and exact/semantic response caching.

Following ADR-0002 (ingress frame and semantic envelope) and ADR-0007 (Anthropic Messages
API ingress), dialect translation belongs strictly at the ingress boundary while keeping
the gateway's internal pipeline canonical on `core.ChatRequest` and `core.ChatResponse`.

## Decision

### Lock the v1 Gemini ingress surface

GoModel adds a managed Gemini ingress surface with five endpoints:

- `POST /v1beta/models/<model>:generateContent` — non-streaming chat completion.
- `POST /v1beta/models/<model>:streamGenerateContent?alt=sse` — Server-Sent Events streaming chat completion.
- `POST /v1beta/models/<model>:countTokens` — authorized heuristic token estimation.
- `GET /v1beta/models` — list models authorized for the caller (`UserPath` + `AllowedModels`).
- `GET /v1beta/models/<model>` — fetch metadata for a single authorized model.

Model IDs are encoded in the URL path and may contain slashes (`tokenharbor/deepseek-v4.1-flash-1017`)
and colons (`deepseek-v4.1-flash:free`). `core.ParseGeminiModelActionPath` always splits on the
**last** colon (`strings.LastIndex`) so colons inside model identifiers remain intact. It reads
the path `net/http` already decoded (`URL.Path`) and never decodes it again: a URL-escaped colon
before the action (`%3AgenerateContent`) works, while a doubly escaped one (`%253A`) stays a
literal `%3A` inside the model ID instead of becoming an action separator.

The model list names each model `models/<id>`, the Gemini resource name. SDKs accept that
resource name as the model value; REST callers append it to `/v1beta/`, so the path holds one
`/models/` segment (`/v1beta/models/<id>:generateContent`), never two.

`supportedGenerationMethods` lists the three actions for models that serve chat (modes `chat`
or `responses`, or no recorded mode) and is empty for embedding-only, completion-only, and
utility models, which the ingress cannot serve.

### Translate at the ingress boundary; keep the gateway canonical

Like `/v1/messages`, Gemini ingress translates once at the HTTP edge into `core.ChatRequest`,
runs through the unchanged chat-completions pipeline (workflow resolution, model authorization,
budgets, rate limits, failover, response cache for non-streaming requests), and converts the
provider's canonical `core.ChatResponse` or OpenAI chat SSE stream back into Gemini wire JSON
before writing to the client.

```mermaid
flowchart TD
  Req(["POST /v1beta/models/&lt;model&gt;:generateContent | :streamGenerateContent?alt=sse"])
  Req --> decode[geminiapi.ToChatRequest]
  decode --> chat[*core.ChatRequest]
  chat --> pipeline[chat-completions pipeline:\nworkflow, budgets, cache non-stream, failover]
  pipeline --> provider[any provider .ChatCompletion / .StreamChatCompletion]
  provider --> resp[*core.ChatResponse / OpenAI chat SSE]
  resp --> encode[geminiapi.FromChatResponse /\ngeminiapi.NewStreamConverter]
  encode --> Out(["GenerateContentResponse JSON / Gemini SSE without DONE"])
```

### Package layout and strict import boundary

A dedicated, isolated package `internal/geminiapi` owns the Gemini ingress dialect:

- `internal/geminiapi` imports **only** `internal/core`, `internal/streaming`, the Go
  standard library, and `github.com/goccy/go-json`.
- `internal/geminiapi` **must never** import `internal/providers/*` (including
  `internal/providers/gemini` or `internal/providers/geminicodec`). Egress provider adapters
  and ingress dialect codecs translate in opposite directions and remain decoupled.

### Streaming observer order and SSE contract

Streaming responses follow the ADR-0007 inner-observer order:

```text
provider chat SSE
  -> ObservedSSEStream(audit + usage observers)   # observers see canonical OpenAI chat chunks
    -> geminiapi.NewStreamConverter               # outermost: chat SSE -> Gemini SSE
      -> HTTP response
```

Because `ObservedSSEStream` wraps the canonical OpenAI-style stream inside `geminiapi.NewStreamConverter`,
audit logging, usage accounting, and pricing work with zero Gemini-specific parser paths.

### Part-driven function call & response normalization

`geminiapi.ToChatRequest` normalizes `contents` turns by part semantics:

- `functionResponse` parts map to canonical `role: "tool"` messages when the caller wraps them in a `"user"`, `"tool"`, `"function"`, or role-less turn. A `functionResponse` inside a `"model"` / `"assistant"` turn is rejected with `400 INVALID_ARGUMENT` (`contents[i].parts[j].functionResponse belongs in a user turn, not a model turn`): a tool result is the caller's answer to the model, and normalizing it would present a tool message the model wrote itself.
- `functionCall` parts map to canonical `role: "assistant"` `tool_calls` (preserving `thoughtSignature` in `extra_content.google.thought_signature`), and payload parts (`text`, `inlineData`, `fileData`) inherit the enclosing turn role while skipping `thought: true` parts.
- A `functionCall` without an `id` gets a generated one (`call_gemini_<turn>_<part>`) that never repeats an ID the caller supplied elsewhere in the request, so tool results always correlate with exactly one call.
- `functionCallingConfig.allowedFunctionNames` with several names becomes an `allowed_tools` tool choice, which every provider either supports or narrows the declared tools for, so a function outside the subset is never callable.
- `nullable: true` in a Gemini schema becomes a JSON Schema null alternative (`"type": ["string", "null"]`, a `{"type": "null"}` `anyOf` member, a `null` enum value). Supplying both `parameters` and `parametersJsonSchema`, or both `responseSchema` and `responseJsonSchema`, is rejected with `400` rather than silently picking one.
- `thinkingBudget: 0` maps to reasoning effort `none` (thinking off); an omitted budget or `-1` leaves the model's default.
- `cachedContent` is rejected with `400`: the resource lives at Google and cannot be resolved for another provider.

Gemini SSE clients (`@google/genai`) expect each frame to be valid JSON (`data: <JSON>\n\n`)
and fail when `data: [DONE]` is emitted. Therefore:

- `geminiapi.NewStreamConverter` consumes upstream `data: [DONE]` internally and **never** emits `data: [DONE]`.
- Pre-stream dispatch errors run through `handleStreamingDispatchError` before headers commit and render the standard Gemini JSON error envelope (`{"error":{"code":...,"message":...,"status":...}}`).
- A stream ends with a `finishReason` only when the upstream signalled completion (a finish reason or `[DONE]`). An upstream read failure, a connection that closes early, or an in-band upstream error ends the stream with a Gemini error event instead, and the converter then fails with `streaming.ErrStreamIncomplete` so the request log records a `stream_error`. A truncated answer is never presented as a `STOP` or `MAX_TOKENS` completion. The shared `guardStreamCompletion` does not cover Gemini paths, so, as on `/v1/messages`, the converter reports truncation itself.
- `candidatesTokenCount` excludes reasoning tokens, which `thoughtsTokenCount` reports, so `totalTokenCount = promptTokenCount + candidatesTokenCount + thoughtsTokenCount`.

### Header-only authentication and query redaction

Gemini ingress enforces header-only authentication across one unified token extractor:

- Accepted headers (in precedence order): `Authorization: Bearer <token>`, `x-api-key`, and `x-goog-api-key`.
- `x-goog-api-key` is read on `/v1beta` routes only. On every other route it is not a gateway
  credential: provider passthrough (`/p/gemini/...`) forwards it upstream, so accepting a
  gateway key in it there would hand that key to the provider.
- Query-string credentials (`?key=` or `?api_key=`) are **never** read for authentication and are
  redacted to `REDACTED` by `core.RedactSensitiveURLQuery` before access logging. When
  authentication is enforced, a request carrying only a query key has no credential and gets
  HTTP `401`; when no master key or managed key is configured, the gateway is open and the
  query key is simply ignored.
- `x-goog-api-key` is in `core.IsCredentialHeader`, so header redaction and tagging guards
  treat it identically to `Authorization` and `x-api-key`.

### Path-derived model and stream hints

Unlike OpenAI and Anthropic requests, Gemini JSON bodies (`{"contents":[...]}`) carry no
top-level `"model"` or `"stream"` fields. Furthermore, agentic payloads exceeding the 64KB
inline snapshot limit skip inline body capture:

- `core.DeriveWhiteBoxPrompt` seeds `RouteHints.Model` and `StreamRequested` from
  `core.ParseGeminiModelActionPath` before the inline-body check.
- `core.ApplyBodySelectorHints` preserves path-derived `RouteHints.Model` and `StreamRequested`
  for `RouteType == "gemini"` when the JSON body omits `"model"` or `"stream"`.
- `selectorHintsForValidation` falls back to path-derived hints before peeking or reading
  live request bodies so both `<64KB` and `>64KB` Gemini requests resolve without full-body reads.

### Errors

All pre-commit HTTP errors, unknown `/v1beta/` 404s, and post-commit SSE errors on Gemini
requests render in the Google Gemini error envelope (`{"error":{"code":<httpStatus>,"message":<msg>,"status":<grpcStatus>}}`)
via `geminiapi.ErrorFromGateway`. The request path alone selects the envelope: an
`x-goog-api-key` header on another route (`/v1/models`) keeps that route's own envelope.

- `400 / 413 / 422 -> INVALID_ARGUMENT`
- `401 -> UNAUTHENTICATED`
- `403 -> PERMISSION_DENIED`
- `404 -> NOT_FOUND`
- `408 / 504 -> DEADLINE_EXCEEDED`
- `409 -> ABORTED`
- `429 -> RESOURCE_EXHAUSTED`
- `499 -> CANCELLED`
- `500 -> INTERNAL`
- `501 -> UNIMPLEMENTED`
- `502 / 503 -> UNAVAILABLE`

Any other status falls back to the gateway error type, then to `INVALID_ARGUMENT` (4xx) or
`INTERNAL` (5xx). An error that is not a gateway error renders a generic `500 INTERNAL`
message; its own text is never sent to the client.

### Recorded route template

The request path names the model, so recording it verbatim would split one endpoint into one
per model that no operation filter could match. The request log and usage data record Gemini
actions under their route template (`core.RecordedEndpoint`), for example
`/v1beta/models/{model}:generateContent`; the model stays in its own field. The templates are
part of the `chat_completions` operation paths, so request-log and usage operation filters and
the dashboard's request types include them.

### Explicit v1 non-goals

- **Non-SSE `:streamGenerateContent`**: Requests to `:streamGenerateContent` without `?alt=sse`
  are rejected with Gemini `400 INVALID_ARGUMENT` (`"alt=sse query parameter is required"`)
  before any streaming headers commit; JSON-array chunked streaming is not implemented in v1.
- **Response caching for streaming `:streamGenerateContent`**: Response caching applies to
  non-streaming `:generateContent` only and bypasses `:streamGenerateContent`, because the
  gateway's SSE cache validator requires `data: [DONE]` and would otherwise reject or log warnings
  for Gemini SSE payloads and collide keys across streaming vs non-streaming modes.
- **Tokenizer-exact `:countTokens`**: `:countTokens` accepts both bare `contents` and the
  wrapped `{"generateContentRequest": {...}}` body, enforces model authorization (returning
  `400 INVALID_ARGUMENT` `model_access_denied` / `403 PERMISSION_DENIED` or `404 NOT_FOUND` for
  disallowed or unknown models, matching `:generateContent` and `/v1/chat/completions`) and uses
  a deterministic universal heuristic estimate rather than calling an upstream counting endpoint.
- **Long-running operations, batch jobs, tuned models, and Live/WebSocket BidiGenerateContent**:
  Out of scope for v1.

## Consequences

### Positive

- `@google/genai` and Gemini-wire clients gain managed routing, aliases, failover, budgets,
  rate limits, access scopes, and audit/usage observability across all configured providers.
- `internal/gateway`, `internal/providers`, and `internal/usage` require zero Gemini-specific
  changes; `internal/requestlog` only records the route template instead of the raw path.

### Negative / Mitigations

- **Lossy Gemini -> Canonical -> Gemini round-trip**: Gemini-specific request knobs without a
  canonical chat equivalent (such as `topK`, safety settings, or built-in tools like
  `googleSearch`) are ignored or approximated when routing cross-provider. Mitigation: callers requiring verbatim Gemini wire semantics can
  continue using `/p/gemini/...` passthrough.
- **Streaming requests bypass the response cache**: Repeated identical streaming calls do not
  hit the response cache in v1. Mitigation: non-streaming `:generateContent` retains full
  exact/semantic caching; Gemini-aware SSE cache validation can be added later if needed.
- **Heuristic `:countTokens`**: Counts are approximate rather than model-tokenizer-exact.
  Mitigation: authorization is still enforced identically to inference endpoints, and an
  optional provider interface can be introduced later without changing the public route.

## Alternatives Considered

- **Query-string `?key=` compatibility**: Rejected — URL query credentials frequently leak into
  proxies, browser history, and access logs. Header-only `x-goog-api-key` (plus `Authorization`
  and `x-api-key`) matches GoModel's security posture: query keys are never read as a
  credential (so a request with only a query key gets `401` whenever authentication is
  enforced) and are redacted from the access log.
- **Translating inside `internal/providers/geminicodec`**: Rejected — couples ingress wire
  contracts to upstream provider egress and violates ADR-0007's boundary.
- **Streaming JSON-array `:streamGenerateContent` without `?alt=sse`**: Rejected for v1 —
  `@google/genai` uses `?alt=sse` for SSE streaming; rejecting non-SSE upfront with `400 INVALID_ARGUMENT`
  prevents silent framing mismatches.
