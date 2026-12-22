# ADR-0019: Multi-Turn History Replay and Cross-Provider Failover

## Status

Accepted

## Context

GoModel routes multi-turn conversations across heterogeneous providers — either
explicitly when a caller switches models between turns, or automatically when a
rate limit, exhausted quota, budget gate, or upstream outage triggers
`ProviderAttempt` failover or virtual-model routing (ADR-0008).

In stateless `/v1/responses` workflows (such as Codex CLI, OpenAI Agents SDK,
and `store: false` callers) as well as gateway-expanded `conversation` and
`previous_response_id` chains, previous-turn `output` items are replayed verbatim
as next-turn `input` items. That creates a structural tension between three
existing gateway invariants:

1. **Readable reasoning round-trip for chat-translated providers.** Providers
   such as NVIDIA NIM, DeepSeek, and Kimi emit raw chain-of-thought
   (`reasoning_content`) and require it back on assistant tool-call turns. When
   serving `/v1/responses` over a chat-translated provider, GoModel synthesizes
   `type: "reasoning"` output items carrying
   `content: [{"type": "reasoning_text", "text": "..."}]` and empty `summary: []`
   so `ConvertResponsesInputToMessages` can reconstruct `reasoning_content` on
   the next turn.
2. **Strict input validation on native `/v1/responses` upstreams.** Native
   Responses upstreams (OpenAI Platform, ChatGPT Codex backend, Azure OpenAI,
   GitHub Copilot, xAI, OpenRouter, Kimi Code, vLLM, SGLang) validate input items
   more strictly than output items: `reasoning.content` is output-only (or
   capped at `maxLength: 0`), `extra_content` is rejected as an unknown member,
   and a `reasoning` item with neither `encrypted_content` nor a non-empty
   `summary` is rejected.
3. **Trust-domain-bound state (`encrypted_content` and `previous_response_id`).**
   `reasoning.encrypted_content` is encrypted with a provider- and
   organization-specific key, and `previous_response_id` names server-side state
   inside one upstream account. When Turn 1 runs on provider instance A and
   Turn 2 fails over to provider instance B (even if both speak native
   `/v1/responses`), forwarding instance A's `previous_response_id` causes a
   404, and forwarding instance A's `encrypted_content` causes HTTP 400
   `invalid_encrypted_content`.

ADR-0011's Rule 1 (*unknown to the gateway → forward untouched*) works for
current-turn request extensions, because the caller chose the target provider.
Applied blindly to replayed history items after a route change, it leaks one
provider's output artifacts into another provider's strict input validator.

## Decision

### 1. Three-class taxonomy for replayed history state

Every field carried inside replayed multi-turn history (`messages` and
`/v1/responses` `input` items, whether supplied by the client or expanded from
`responsestore`) falls into one of three classes:

| Class | Examples | Cross-provider behavior |
|---|---|---|
| **A. Portable conversation semantics** | user/assistant text, multimodal content, `function_call`, `function_call_output` | Preserved and translated across all providers. |
| **B. Portable or lossy reasoning hints** | `reasoning.summary` (`summary_text`), `reasoning.content` (`reasoning_text`) | Translated where the target consumes it (`reasoning_text`, falling back to `summary_text`, → chat `reasoning_content`; encrypted-only items omitted); stripped where the target's input schema forbids it (`reasoning.content` on native `/v1/responses`). Never fails a turn when omitted. |
| **C. Trust-domain-bound opaque state** | `extra_content.<vendor>` signatures, `reasoning.encrypted_content`, `previous_response_id` | Valid only within the issuing vendor or provider instance. Stripped or expanded locally whenever the route crosses trust domains. |

### 2. Two-stage outbound projection on `/v1/responses`

GoModel does **not** strip `reasoning_text` on output (which would break
subsequent turns on DeepSeek/NIM/Kimi and hide raw reasoning from clients) and
does **not** decode every streaming SSE chunk on native `/v1/responses` relays
(preserving ADR-0011's zero-copy streaming hot path). Instead, replayed input
items are projected outbound after route selection without mutating the caller's
`ResponsesRequest` (so a subsequent failover attempt still sees the full
unprojected history):

1. **Router vendor-envelope stripping (`adaptResponsesExtraContent`).** For
   every `/v1/responses` dispatch (native or chat-translated, live or inline
   batch), the router strips `extra_content` vendors not owned by the selected
   `providerType` across all input slice representations (`[]ResponsesInputElement`,
   `[]any`, `[]map[string]any`), covering both typed `ExtraFields` items and
   `Raw`-backed items (`reasoning`, `image_generation_call`, etc.).
2. **Shared native `/v1/responses` reasoning sanitizer
   (`providers.SanitizeResponsesReasoningInput`).** Invoked by the two native
   Responses transport engines (`openai.CompatibleProvider` and `chatgpt.Provider`)
   so chat-translated providers continue to read `reasoning_text` untouched:
   - Always strips `content` and `extra_content` from `type: "reasoning"` items.
   - Drops any `reasoning` item that carries neither usable `encrypted_content`
     nor a non-empty `summary` array (logging at `DEBUG`).
   - Uses copy-on-write slice adaptation and in-place `gjson` scanning so clean
     native multi-turn histories allocate **0 bytes**.

### 3. Cross-provider failover and `encrypted_content` self-healing

To handle `reasoning.encrypted_content` without tracking every encrypted blob in
gateway storage:

- **Proactive stripping on cross-provider failover.** When `InferenceOrchestrator`
  dispatches a failover attempt to a `providerName` (or `providerType`) different
  from the primary route, it marks the attempt context with
  `core.WithCrossProviderFailover(ctx, true)`. Native `/v1/responses` transports
  pass `stripEncrypted = true` to `SanitizeResponsesReasoningInput`, removing
  foreign `encrypted_content` before the failover call leaves the gateway.
- **Reactive one-shot self-healing on sticky turns and key rotation.** When a
  later turn (or a rotated organization credential) sends stale client-replayed
  `encrypted_content` on a primary attempt and the upstream returns HTTP 400
  `invalid_encrypted_content`, `CompatibleProvider` (`/responses`,
  `/responses/input_tokens`, and `/responses/compact`) and `chatgpt.Provider`
  clear any caller `Idempotency-Key` and retry once with `stripEncrypted = true`
  whenever the input actually carried encrypted reasoning.

### 4. Cross-provider `previous_response_id` expansion

`PatchResponsesAttempt` and `ResolveResponsesHistory` only forward
`previous_response_id` untouched when the stored predecessor was served by a
matching native provider type and configured provider instance
(`stored.ProviderName`), **and** the attempt is not a cross-provider failover
(`!core.IsCrossProviderFailover(ctx)`). When Turn 1 ran on OpenAI instance A and
Turn 2 routes or fails over to Azure, OpenRouter, ChatGPT, a second OpenAI
instance B (or returns to instance A on Turn 3 after instance B served Turn 2),
or a chat-translated provider, GoModel expands the stored chain from
`responsestore` into `input` and clears `previous_response_id`, after which the
outbound replay projection above sanitizes the expanded items for the target
provider. Stored turns served by a different provider or instance than the
target lose their `reasoning.encrypted_content` during expansion, because
GoModel knows their issuer and only that account can decrypt the blob; turns
the target served itself keep it on non-failover continuations (cross-provider
failover attempts always strip `encrypted_content` across every expanded turn).

When prompt guardrails run, `ResolveResponsesHistory` expands stored history
before the prompt phase whenever the prompt phase edits content or any
configured route it can see (primary or failover target) may require expansion;
an inspect-only guardrail on a same-instance native continuation with no
expanding failover target still forwards `previous_response_id` untouched. An
attempt that still needs to expand stored history at dispatch reached a route
added after inspection (for example by a virtual-model update), so
`PatchResponsesAttempt` refuses it with `409 previous_response_not_inspected`
instead of exporting unscreened turns, while still returning 404 when the ID is
not in the store.

## Consequences

- Sessions can start on any chat-translated reasoning provider (NVIDIA NIM,
  DeepSeek, Anthropic, Gemini) and fail over mid-conversation to any native
  `/v1/responses` provider (ChatGPT, OpenAI, Azure, xAI, GitHub Copilot,
  OpenRouter, Kimi Code), and vice versa, without HTTP 400 schema or signature
  rejections.
- Native single-provider multi-turn `/v1/responses` sessions pay zero extra heap
  allocations on clean history and keep full `encrypted_content` and
  `previous_response_id` fidelity.
- Provider packages share one tested `/v1/responses` replay sanitizer in
  `internal/providers` instead of maintaining duplicate JSON walkers.
