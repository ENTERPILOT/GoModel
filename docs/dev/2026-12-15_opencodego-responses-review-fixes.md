# OpenCode Go Responses review fixes (PR #1300)

Status: completed (2026-12-15). The three CodeRabbit threads on the OpenCode Go
Responses routing work are resolved.

## Impact surfaces

- `internal/providers/opencodego/routes.go`, `routes_test.go` (discovery waits)
- `internal/providers/openai/chat_via_responses.go`,
  `chat_via_responses_export.go`, `chat_via_responses_test.go` (translation
  options)
- `internal/providers/opencodego/opencodego.go`, `responses_test.go` (call sites
  and provider-level coverage)
- `docs/providers/opencode-go.mdx` already documents the expected behavior
  (summary forwarded, reasoning policy) and needs no edit.
- No truth-map exists in this repository.

## 1. Cancellable discovery waits

Cause: `modelRoutes.lookup` waits on `sync.Mutex` with no context awareness and
runs the listing fetch synchronously under `context.WithoutCancel(ctx)` with a
10s timeout. A request with a short deadline can stay blocked in discovery for
up to `routesFetchTimeout` on chat, streaming chat, and both Responses entries.

Fix: replace `fetchMu` with a single-flight leader/follower. Under `mu`, return
a known model immediately; take the in-flight `done` channel when a fetch is
running; otherwise claim a refetch (the existing 1-minute throttle) and become
the leader, launching the fetch in a goroutine with
`context.WithoutCancel(ctx)` and `routesFetchTimeout`. The goroutine stores the
result and closes `done`. Every caller waits with `select` over `done` and
`ctx.Done()`, returning `nil` (unknown model -> `/chat/completions`) when its own
context ends. At most one fetch is in flight.

Tests in `routes_test.go`:

- `lookup` returns as soon as its context ends while another caller's fetch is
  blocked.
- concurrent lookups for an unknown model share one fetch.
- existing routing tests keep covering the unchanged behavior (caching, failed
  listing fallback).

## 2. Preserve the provider effort policy when translating chat to Responses

Cause: for a Responses-only model such as `gpt-5.6-luna`, the OpenCode Go
adapter already normalizes the effort to `max`, but the OpenAI chat-to-Responses
translation applies `supportedEffort(req.Model, "max")` -> `xhigh`, the
model-name policy for OpenAI. The native `/responses` route keeps `max`, so
buffered and streaming chat diverge from it.

Fix: add `ChatViaResponsesOptions{ProviderName, DisableModelPolicy}` and
`ChatViaResponsesWithOptions` / `StreamChatViaResponsesWithOptions` to
`internal/providers/openai/chat_via_responses_export.go`. The existing
`ChatViaResponses` / `StreamChatViaResponses` delegate with zero options, so
githubcopilot/chatgpt behavior is unchanged. Pass the option through
`responsesOnlyRequest` -> `chatToResponsesRequestWithOptions` ->
`applyMappedChatFields` and `samplingForResponses`: with `DisableModelPolicy`
the effort is forwarded without `supportedEffort` and temperature/top_p are not
filtered by OpenAI model-name heuristics. OpenCode Go calls the option-aware
variants with `DisableModelPolicy: true` on both buffered and streaming routes.

Tests:

- `opencodego`: chat request to `gpt-5.6-luna` with effort `max` sends
  `reasoning.effort: "max"` (buffered and streaming), matching the native route.
- `openai`: translation with `DisableModelPolicy` keeps `max` and sampling
  fields; existing tests stay green.

## 3. Preserve summary-only requests when default reasoning is off

Cause: with `OPENCODE_GO_DEFAULT_REASONING_EFFORT=none` (`defaultEffort == ""`),
a chat request for `muse-spark-1.3-contributor` with
`reasoning: {summary: "detailed"}` and no effort reaches
`applyMappedChatFields` with a summary but no effort. The branch
`else if summary != "" && isReasoningChatModel(req.Model)` only accepts OpenAI
model names, dropping the summary; the native `/responses` route keeps it.

Fix: with `DisableModelPolicy`, emit an explicit summary (`reasoning.summary`
set, no injected effort) regardless of the model name. Applies to buffered and
streaming routes.

Tests:

- `opencodego`: summary-only request for `muse-spark-1.3-contributor` with
  `OPENCODE_GO_DEFAULT_REASONING_EFFORT=none` keeps `summary: "detailed"` and
  sends no effort (buffered and streaming).
- `openai`: translation with `DisableModelPolicy` keeps the summary-only
  reasoning object for any model name.

## Verification

`PATH=/usr/local/go/bin:$PATH go test ./internal/providers/opencodego/... ./internal/providers/openai/...`
