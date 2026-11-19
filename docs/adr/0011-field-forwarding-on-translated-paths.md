# ADR-0011: Field Forwarding on Translated Paths

## Status

Accepted

## Context

GoModel exposes an OpenAI-compatible API (`/v1/*`) and an Anthropic Messages
ingress, and routes each request to a provider whose native API may differ
from what the client sent. ADR-0002 already decided that unknown JSON fields
are preserved rather than dropped, and `ExtraFields` on the request types
implements that for requests.

What happens to a field the gateway *does* know about, when the selected
provider or model cannot take it, was never written down. The adapters answer
the same question three different ways today:

- The OpenAI adapter maps `max_tokens` to `max_completion_tokens` and drops
  `temperature` for reasoning models (o-series, GPT-5).
- The shared cache-control helper strips Anthropic `cache_control` directives
  before a request goes to a provider that does not accept them.
- The Anthropic adapter rejects `verbosity` and any `response_format` other
  than type `text` with a 400, and silently accepts a `text` format because it
  changes nothing.

Each answer is reasonable on its own. Without a shared rule the next adapter
picks one at random, and clients cannot predict whether a field will be
honored, ignored, or refused.

## Decision

On translated paths, a field the client sends is handled by the first rule
that matches, in this order:

1. **Unknown to the gateway.** Forward untouched, in both directions, for
   current-turn request parameters and response payloads. This is the ADR-0002
   forward-compatibility promise and is how clients reach provider-native
   extras (for example OpenRouter routing preferences) without waiting for a
   GoModel release. Replayed multi-turn history items (`messages` assistant/tool
   replay state and `/v1/responses` `input` history items) are carved out of
   blind Rule 1 forwarding whenever they carry vendor-bound or output-only
   replay members — see ADR-0019.
2. **Known, and the target accepts it.** Forward as-is.
3. **Known, and the target needs a different shape.** Translate. The client
   asked for something the provider can do; only the spelling differs.
4. **Known, the target cannot honor it, and ignoring it does not change what
   the client asked for.** Drop it. A hint the provider would not have acted
   on anyway is not worth a failed request.
5. **Known, the target cannot honor it, and dropping it would change the
   result.** Reject with a 400 that names the field and the provider. A
   silent drop here returns a wrong answer under a 200.

"Known" means the gateway has a rule for the field, not that the field has a
typed struct member. `cache_control` travels in `ExtraFields` and is still a
known field.

A known field with no rule for the selected target is forwarded as-is (rule 2
is the default). The provider is the authority on what it accepts and answers
with its own error when it does not. Add a rule for a target only when that
answer is wrong or unhelpful: the provider silently ignores the field, needs
another spelling, or returns an error a client cannot act on.

Gateway-reserved fields are outside the ladder. Members the gateway itself
sets or interprets, such as `provider` on requests and responses, `extra_content`
vendor replay envelopes on messages, tool calls, and Responses items, and the
usage options it injects into streams, are never forwarded to an upstream that
does not own them.

### Scope

The ladder applies to translated paths only: `/v1/*` and the Anthropic
Messages ingress, where the client speaks the gateway's dialect and the
gateway promises to adapt it.

Passthrough routes (`/p/{provider}/...`) are exempt. The client speaks the
provider's dialect and chose the provider by name, so the body reaches the
provider byte for byte. The gateway substitutes credentials and records audit
and usage, and it does not edit the body. The reverse also holds: a translated
endpoint must not be served with passthrough semantics, because every gateway
invariant then has to be re-implemented on the shortcut.

### Where the rules live

Each provider adapter owns its own field decisions, table-driven and tested
per field, as the OpenAI adapter does today. There is no central
field-capability registry; provider capabilities are discovered by
type-asserting optional interfaces in `internal/core`. Revisit if three
adapters end up with the same table shape.

Replayed `/v1/responses` history items crossed that three-adapter threshold
(OpenAI Platform, ChatGPT Codex, Azure, GitHub Copilot, xAI, OpenRouter, and
Kimi Code all reject output-only `reasoning.content` and foreign replay state
on `input` items), so `/v1/responses` replay sanitization lives in shared
helpers in `internal/providers` rather than being duplicated per adapter
(ADR-0019).

A rule that translates or drops a field should log the decision at debug
level so operators can see why an outbound request differs from the inbound
one. The adapters that already translate or drop (OpenAI reasoning models,
cache-control stripping) do not log today; adding that is a follow-up, not a
prerequisite for this ADR. Nothing is added to the response.

### Example ladder for `/v1/chat/completions`

This table records the current decisions so they can be reviewed and updated
as providers change. Add a row when an adapter gains a rule; change a row when
a provider starts accepting a field.

| Field | Target | Rule | Treatment |
|---|---|---|---|
| any unknown member | any | 1 | forwarded untouched |
| `max_tokens` | OpenAI reasoning models | 3 | sent as `max_completion_tokens` |
| `temperature` | OpenAI reasoning models | 4 | dropped |
| `reasoning.effort` | Gemini, DeepSeek, NVIDIA NIM | 3 | sent as flat `reasoning_effort` |
| `reasoning.budget_tokens` | Gemini, DeepSeek, NVIDIA NIM | 4 | dropped |
| `client_metadata` | NVIDIA NIM (Chat Completions) | 4 | dropped; it is request metadata, not model input |
| `cache_control` | providers without Anthropic request shapes | 4 | dropped |
| `response_format` of type `text` | Anthropic | 4 | dropped |
| `response_format` of type `json_schema` | Anthropic | 3 | sent as `output_config.format` |
| `response_format` of type `json_object` | Anthropic | 3 | sent as a system-prompt instruction |
| `response_format` of type `text` | Bedrock | 4 | dropped |
| `response_format` of type `json_schema` | Bedrock | 3 | sent as `outputConfig.textFormat`; an absent or empty schema becomes a system-prompt instruction |
| `response_format` of type `json_object` | Bedrock | 3 | sent as a system-prompt instruction |
| `image_url` part with a valid base64 `data:` URL for PNG, JPEG, GIF or WebP (user and tool messages) | Bedrock | 3 | sent as a Converse image block |
| `image_url` with a remote URL, malformed or non-base64 data URL, or unsupported image media type (user and tool messages) | Bedrock | 5 | rejected with a 400 |
| other non-text parts, including `file`, `input_audio` and `video_url` (user and tool messages) | Bedrock | 5 | rejected with a 400 |
| non-text content parts (assistant, system and developer messages) | Bedrock | — | known gap: the adapter extracts text and drops non-text parts |
| `verbosity` | Anthropic | 4 | dropped |
| `temperature` together with `top_p` | Anthropic | 4 | `top_p` dropped, `temperature` kept |
| `metadata` | xAI `/responses` | 4 | dropped |
| `extra_content.<vendor>` | providers that do not own `<vendor>` (including raw-backed `/v1/responses` items) | reserved | dropped by the router |
| `refusal`, `annotations`, `audio` on an assistant message | Groq | 4 | dropped |
| `function_call: null` on an assistant message | Groq | 4 | dropped; a legacy function call keeps the member |
| `reasoning_content` on an assistant message | Groq | 3 | sent as `reasoning` on the gpt-oss and qwen3 families, dropped on other models |
| `annotations`, `audio`, `function_call` on an assistant message | Fireworks | 4 | dropped |
| `refusal`, `audio`, `function_call` on an assistant message, when null | Gemini, OpenAI-compatible mode | 4 | dropped |
| any message member outside Mistral's schema for the role | Mistral | 4 | dropped |
| `reasoning_content` on an assistant message | Mistral | 3 | sent as a `thinking` chunk in `content` |
| `name` on a system or developer message | xAI | 4 | dropped |
| `stream_options.include_usage` | any | reserved | set by the gateway when usage tracking is on |
| `provider` | any | reserved | set by the gateway |

Two request rows deserve a note. Anthropic rejects a request that carries both
`temperature` and `top_p` on every current model, and xAI rejects `metadata` on
its native `/responses` endpoint; both are rule 4 because the dropped half does
not change what the caller asked for, and rule 5 would lock OpenAI SDKs that
fill in both sampling defaults out of Anthropic entirely. The dropped value is
logged. `metadata` is removed only from the outbound provider request, so the
gateway can still echo the member back to the client.

### Replayed `/v1/responses` `input` history items

Clients and gateway-managed chains echo prior `/v1/responses` `output` items
back in `input` on subsequent turns. Because a session can fail over across
chat-translated and native `/v1/responses` providers mid-conversation
(ADR-0019), replayed `reasoning` items are projected for the target route:

| Field | Target | Rule | Treatment |
|---|---|---|---|
| `reasoning.content` (`reasoning_text`, falling back to `reasoning.summary` `summary_text`) | Chat-translated providers (`ConvertResponsesInputToMessages`) | 3 | attached as assistant `reasoning_content` on tool-call turns; `reasoning` items carrying only `encrypted_content` are omitted |
| `reasoning.content` (`reasoning_text`) | Native `/v1/responses` providers (`CompatibleProvider`, `chatgpt`) | 4 | dropped (output-only in the Responses input schema); items left with neither `encrypted_content` nor non-empty `summary` are omitted |
| `reasoning.encrypted_content` | Native `/v1/responses` provider on cross-provider failover or after `400 invalid_encrypted_content` | 4 | dropped; items left without non-empty `summary` are omitted |
| `extra_content.<vendor>` on any Responses input item (`message`, `function_call`, `reasoning`, `image_generation_call`, etc.) | providers that do not own `<vendor>` | reserved | dropped before dispatch |

### Replayed assistant messages

An assistant message reaches the gateway as the client copied it out of an
earlier response, so it carries members the client never chose to send:
`refusal`, `annotations`, `audio` and `function_call` from OpenAI, and
`reasoning_content`, the gateway's own name for a reasoning trace. Most
upstreams ignore what they do not read. Some validate each message against a
closed schema and fail the whole request. Checked in November 2026 by sending
such a message to each upstream; the Mistral row comes from its published
OpenAPI schema:

| Upstream | Answer |
|---|---|
| OpenAI, DeepSeek, DeepInfra, Chutes | accept every member above |
| Groq | 400 `property 'refusal' is unsupported`, the same for `annotations`, `audio`, `reasoning_content` and any member it does not define; 400 `Value is not nullable` for `function_call: null` |
| Fireworks | 400 `Extra inputs are not permitted` for `annotations`, `audio`, `function_call` and any member it does not define; accepts `refusal` and `reasoning_content` |
| Gemini, OpenAI-compatible mode | 400 `Value is not a string: null` for a null `refusal`, `Value is not a struct: null` for a null `audio` or `function_call` |
| Mistral | closed: the schema sets `additionalProperties: false` on every message |
| xAI | accepts every member above; 400 ``Only message of role `user` can have a name`` for `name` on a system or developer message |

The failure does not need a second provider. Groq returns its trace as
`reasoning`, the gateway hands it to the client as `reasoning_content`, and
Groq then rejects that member on the next turn. A `/v1/responses` tool loop
hits the same 400, because the translation attaches a replayed reasoning item
to the tool-call turn under that name.

These members are known fields, so the ladder applies:

- An echo the target cannot read is rule 4. Dropping it does not change what
  the client asked for.
- `reasoning_content` on Groq is rule 3. Groq reads the trace as `reasoning`
  on its reasoning models; the other models reject that member too, so there
  the trace is dropped.
- A member the gateway has no rule for stays rule 1, also on a closed-schema
  upstream. The provider's 400 names the member, and a silent drop could hide
  one that meant something to the request (rule 5). Mistral's adapter goes
  further and keeps only the members its published schema lists for the role.

There is no gateway-wide list of members to remove. The upstreams disagree
about every one of them, and a blanket removal would withhold a member from
the upstreams that define it: `refusal` on OpenAI, a legacy `function_call` on
Groq. Each adapter lists what its own upstream was seen to reject, next to the
error text and the date, and `providers.DropMessageMembers` and
`providers.DropNullMessageMembers` do the removal. That settles the "three
adapters" question from "Where the rules live" for this case: the operation is
shared, the lists are not.

Add an upstream to this section only after reproducing the rejection. A strict
upstream that was not tested keeps receiving the members and answers for
itself.

### Response direction

Rule 1 applies in both directions, so a member the gateway has no rule for
comes back to the client exactly as the provider sent it. That is deliberate:
it is how a client reads provider-native extras, and it is why vendor members
such as Groq's `x_groq` and its `queue_time`/`prompt_time` usage timings, or
DeepSeek's `prompt_cache_hit_tokens`/`prompt_cache_miss_tokens`, are relayed
rather than stripped.

| Field | Source | Rule | Treatment |
|---|---|---|---|
| any unknown member | any | 1 | forwarded untouched |
| `message.reasoning` / `delta.reasoning` | Groq | 3 | returned as `reasoning_content` |
| reasoning output item `summary` / `response.reasoning_summary_text.delta` | Responses-only upstreams via chat (`ChatViaResponses`) | 3 | returned as `reasoning_content`; summary parts join with `\n\n`, an advancing `summary_index` emits the separator on the stream |
| `reasoning.summary` | Responses-only upstreams via chat (`ChatViaResponses`) | reserved | set to `auto` by the gateway whenever the request asks for reasoning with a non-off effort, so a summary exists to render |
| `x_groq`, `queue_time`, `prompt_time`, `completion_time` | Groq | 1 | forwarded untouched |
| `prompt_cache_hit_tokens`, `prompt_cache_miss_tokens` | DeepSeek | 1 | forwarded untouched (`prompt_tokens_details.cached_tokens` carries the same count) |

`reasoning` is rule 3 rather than rule 1 because the gateway does have a rule
for the field: `reasoning_content` is the spelling every other adapter emits
and the one the Responses and Messages translation layers and the dashboard
read, so relaying Groq's spelling would make identical client code work on
DeepSeek and silently lose the reasoning on Groq. It is renamed rather than
duplicated: two copies of the same chain of thought would double the payload
of every reasoning response.

On the streaming path the rename is gated on a byte scan for `"reasoning"`, so
only the reasoning deltas of a reasoning model are decoded and re-encoded;
every other line keeps the upstream bytes. Anything that would force a decode
of *every* chunk needs the same justification, because the verbatim relay of
chat SSE is a deliberate hot-path property.

## Consequences

- Clients get one predictable answer per field and provider, and a 400 only
  when honoring the request is impossible.
- Adapters gain an explicit place to record their decisions, and reviewers
  have a rule to check a new mapping against.
- Response types need the same `ExtraFields` treatment requests already have,
  so rule 1 holds in both directions. `ChatResponse` and `Choice` gain it in
  #859; `Usage` already keeps extras in `raw_usage`.
- Some existing behavior may move between rungs once reviewed against the
  ladder; each move is a behavior change and gets its own PR and changelog
  entry.
