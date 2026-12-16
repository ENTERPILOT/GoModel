<p align="center">
  <img alt="GoModel logo" src="docs/logo.svg" width="96">
</p>

<h1 align="center">
  GoModel - The AI gateway for agents
</h1>

<p align="center">
  <a href="https://github.com/ENTERPILOT/GoModel/actions/workflows/test.yml"><img alt="CI" src="https://github.com/ENTERPILOT/GoModel/actions/workflows/test.yml/badge.svg"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/ENTERPILOT/GoModel"><img alt="OpenSSF Scorecard" src="https://api.scorecard.dev/projects/github.com/ENTERPILOT/GoModel/badge"></a>
  <a href="https://github.com/ENTERPILOT/GoModel/blob/main/go.mod"><img alt="GO Version" src="https://img.shields.io/github/go-mod/go-version/ENTERPILOT/GoModel?label=GO"></a>
  <a href="https://hub.docker.com/r/enterpilot/gomodel"><img alt="Docker Pulls" src="https://img.shields.io/docker/pulls/enterpilot/gomodel?label=Docker%20Pulls"></a>
  <a href="https://discord.gg/gaEB9BQSPH"><img alt="Discord" src="https://img.shields.io/badge/Discord-Join-5865F2?logo=discord&logoColor=white"></a>
  <a href="https://github.com/sponsors/ENTERPILOT"><img alt="Sponsor GoModel" src="https://img.shields.io/badge/Sponsor-%E2%9D%A4-EA4AAA?logo=githubsponsors&logoColor=white"></a>
</p>

<p align="center">
  <a href="https://news.ycombinator.com/item?id=50715415"><img alt="Hacker News" src="https://img.shields.io/badge/Hacker%20News-Dec%201%20%2726-brightgreen?logo=ycombinator&logoColor=white"></a>
  <a href="https://gomodel.enterpilot.io/docs?utm_source=readme"><img alt="docs GoModel" src="https://img.shields.io/badge/Docs-GoModel-blue"></a>
</p>

<p align="center">
  <a href="https://news.ycombinator.com/item?id=50715415"><img alt="GoModel on Hacker News" src="https://hackerbadge.vercel.app/api?id=50715415"></a>
</p>

<p align="center">
  Run coding agents like Claude Code, Codex, and T3 Code - and the agents you build yourself - through one self-hosted gateway, with per-developer keys, budgets, usage tracking, and failover. Your apps and official SDKs work through the same endpoint.
</p>

<p align="center">
  GoModel is the fastest and the most resource-efficient AI Gateway (<a href="https://gomodel.enterpilot.io/docs/about/benchmarks?utm_source=readme">the self-reproducible benchmarks</a>). It's an alternative to LiteLLM (which was hacked recently) and Portkey (which is no longer maintained on GitHub).
</p>

<a href="https://demo.enterpilot.io/admin/dashboard?utm_source=readme">
  <img src="docs/2026-07-07_demo.gif" alt="GoModel AI gateway dashboard showing AI usage analytics, observability panel, token and costs tracking, and estimated cost monitoring" width="100%">
</a>
<p align="center">
  (click on the animation ↑ to see the live demo)
</p>

## Why a gateway for agents

This year, enterprises use AI through agents more than through plain SDK calls. Developers run coding agents like Claude Code or Codex for hours a day, and teams ship their own agents on the OpenAI Agents SDK, n8n, or OpenClaw. That traffic is where most of the spend, the risk, and the outages are. GoModel puts it behind one endpoint you control:

- **One key per developer or agent** - hand out GoModel keys instead of sharing provider keys, and revoke them in one place
- **Budgets and rate limits** - cap spend and throughput per user path, so each developer, team, or agent gets its own limit
- **Usage and cost per developer** - see who spends what, on which model, in which session
- **Model access control** - choose which models each team's agents may use
- **Warm prompt caches** - session keeping pins a long agent session to one provider and key
- **Failover** - agents keep working when a provider has an outage
- **Request logs and an MCP gateway** - model requests are logged with their usage and cost, and agent tools sit behind the same auth

<p>
  GoModel saves you money and nerves.
</p>
<p>
  <strong>Money</strong> - because you can remember the responses on this layer (caching), track your spending and do tricks like prompt compression and intelligent routing.
</p>
<p>
  <strong>Nerves</strong> - because we strive to achieve good quality and reliability. Our ambition is to be the last AI gateway you will need - the most reliable, resource-optimal, feature-rich and fast.
</p>

## Quick Start

**Step 1:** Install and start GoModel

**Docker**

```bash
docker run --rm -p 8080:8080 \
  -v gomodel_data:/app/data \
  enterpilot/gomodel
```

**macOS / Linux**

```bash
curl -fsSL https://gomodel.enterpilot.io/install.sh | sh
# OPENAI_API_KEY="your-openai-key" # (optional)
gomodel
```

**Windows (PowerShell)**

```powershell
irm https://gomodel.enterpilot.io/install.ps1 | iex
# $env:OPENAI_API_KEY = "your-openai-key" # (optional)
gomodel
```

ℹ️ Configure GoModel with `.env`, a `config.yaml` file, or manage the most important settings directly in the dashboard.

ℹ️ See [`.env.template`](./.env.template) for the complete list of environment variables, including all available providers.

**Step 2:** Open the dashboard and add a provider

```text
http://localhost:8080/admin/dashboard
```

**Step 3:** Point your agent at GoModel (Claude Code and Codex shown)

Use your `GOMODEL_MASTER_KEY` or a key created in the dashboard as `your-gomodel-key`. Without a master key, GoModel accepts any request, which is fine for a local test but not for a shared gateway.

**Claude Code** (requests Claude models, so add an Anthropic provider in step 2 or map those model names with [virtual models](https://gomodel.enterpilot.io/docs/features/virtual-models?utm_source=readme))

```bash
export ANTHROPIC_BASE_URL=http://localhost:8080
export ANTHROPIC_AUTH_TOKEN=your-gomodel-key
claude
```

**Codex** (`~/.codex/config.toml`, then `export GOMODEL_API_KEY=your-gomodel-key`)

```toml
model_provider = "gomodel"
model = "gpt-5.6-sol" # or any model your GoModel serves

[model_providers.gomodel]
name = "GoModel"
base_url = "http://localhost:8080/v1"
env_key = "GOMODEL_API_KEY"
wire_api = "responses"
```

**T3 Code** runs Claude Code and Codex under the hood. Codex reads `config.toml` as usual. For Claude Code, start T3 Code from the shell where you exported the variables, or put them in the `env` block of `~/.claude/settings.json` so every launch picks them up.

**Or call the API directly**

```bash
curl http://localhost:8080/v1/responses \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gpt-5-chat-latest",
    "input": "Hello!"
  }'
```

## Supported agents

Step-by-step guides for coding agents:

- [Claude Code](https://gomodel.enterpilot.io/docs/guides/claude-code?utm_source=readme)
- [Codex](https://gomodel.enterpilot.io/docs/guides/codex?utm_source=readme) (T3 Code uses the same Claude Code and Codex setup)
- [Cursor](https://gomodel.enterpilot.io/docs/guides/cursor?utm_source=readme)
- [OpenCode](https://gomodel.enterpilot.io/docs/guides/opencode?utm_source=readme)
- [Kimi Code CLI](https://gomodel.enterpilot.io/docs/guides/kimi-code-cli?utm_source=readme)
- [Oh My Pi](https://gomodel.enterpilot.io/docs/guides/oh-my-pi?utm_source=readme)
- [Cline, Roo Code, Kilo Code, and other OpenAI-compatible agents](https://gomodel.enterpilot.io/docs/guides/other-coding-agents?utm_source=readme)

And for agent frameworks and platforms:

- [OpenAI Agents SDK](https://gomodel.enterpilot.io/docs/guides/openai-agents-sdk?utm_source=readme)
- [OpenClaw](https://gomodel.enterpilot.io/docs/guides/openclaw?utm_source=readme)
- [n8n](https://gomodel.enterpilot.io/docs/guides/n8n?utm_source=readme)

## Apps and official SDKs

Agents are not the only clients. GoModel accepts requests in three compatible formats:

- OpenAI-compatible at `/v1`
- Anthropic-compatible at `/v1/messages`
- Gemini-compatible at `/v1beta/models/{model}:generateContent` (beta)

The official SDKs therefore work unchanged. Configure their base URLs as follows:

- OpenAI SDK: `http://localhost:8080/v1`
- Anthropic SDK: `http://localhost:8080` (the SDK appends `/v1/messages`)
- Google Gen AI SDK: `http://localhost:8080` with the API version set to `v1beta` (recent SDKs default to `v1`)

## List of Supported LLM Providers

- OpenAI
- Anthropic
- xAI (Grok)
- Google Gemini
- Cohere
- Vertex AI
- DeepSeek
- Groq
- Fireworks AI
- Together AI
- Meta (Muse Spark)
- OpenRouter
- TrustedRouter
- AI/ML API
- Atlara
- Chutes
- CoreWeave
- AssetFeed
- Z.ai
- Alibaba Cloud Model Studio (Bailian)
- Kilo AI
- Eden AI
- MiniMax
- Mistral AI
- Xiaomi MiMo
- OpenCode Go
- Azure OpenAI
- Oracle
- Ollama
- SGLang
- vLLM
- llm-d
- Amazon Bedrock Runtime and Bedrock Mantle
- ChatGPT (the Codex backend) and Claude
- GitHub Copilot
- ElevenLabs (text-to-speech, speech-to-text, and realtime transcription)
- Jev (TypeSafe System One decision API) and self-hosted Kev, also behind OpenAI's Decisions API
- All OpenAI-compatible providers

See the [Providers Overview](https://gomodel.enterpilot.io/docs/providers/overview?utm_source=readme) for the full
per-provider feature matrix.

---

## Docker Compose

**Infrastructure only** (Redis, PostgreSQL, MongoDB, Adminer - no image build):

```bash
cp .env.template .env
# Add your API keys to .env
docker compose up -d
# or: make infra
```

**Full stack** (adds GoModel + Prometheus; builds the app image):

```bash
docker compose --profile app up -d
# or: make image
```

---

## API docs

- [API Endpoints](https://gomodel.enterpilot.io/docs/advanced/api-endpoints?utm_source=readme)
- [Admin API Endpoints](https://gomodel.enterpilot.io/docs/advanced/admin-endpoints?utm_source=readme)

---

## Gateway Configuration

GoModel resolves configuration in the following order, with each source
overriding those to its left:

[Good defaults](https://gomodel.enterpilot.io/docs/about/technical-philosophy#good-defaults) → [`config.yaml`](./config/config.example.yaml) → [`.env`](./.env.template) → exported environment variables

See the [Configuration reference](https://gomodel.enterpilot.io/docs/advanced/configuration?utm_source=readme)
for the full list of settings.

---

## Features

- [Caching](https://gomodel.enterpilot.io/docs/features/cache?utm_source=readme) - exact and semantic response caching, so repeated prompts cost nothing
- [Cost tracking](https://gomodel.enterpilot.io/docs/features/cost-tracking?utm_source=readme) - per-request cost estimates, usage analytics, and spending breakdowns in the dashboard
- [Response cost](https://gomodel.enterpilot.io/docs/features/response-cost?utm_source=readme) - return each request's cost to the client that made it, as `usage.cost` in the response (OpenRouter's shape)
- [Budgets](https://gomodel.enterpilot.io/docs/features/budgets?utm_source=readme) - soft spend limits per user, team, or key: new requests are blocked once a limit is spent, but concurrent and in-flight requests can overshoot it
- [Rate limits](https://gomodel.enterpilot.io/docs/features/rate-limits?utm_source=readme) - requests, tokens, and concurrency caps per user path, provider, or model
- [Usage API](https://gomodel.enterpilot.io/docs/advanced/usage-api?utm_source=readme) - clients check their own usage, remaining budget, and rate-limit headroom with the key they already use for inference
- [Virtual models](https://gomodel.enterpilot.io/docs/features/virtual-models?utm_source=readme) - aliases and load balancing (round-robin or cost-based) behind stable model names
- [Session keeping](https://gomodel.enterpilot.io/docs/features/session-keeping?utm_source=readme) - detect a client session and pin it to one target and provider key, so provider prompt caches stay warm and request logs read as threads
- [Failover](https://gomodel.enterpilot.io/docs/features/failover?utm_source=readme) - automatic rerouting to backup providers, with [retries and circuit breakers](https://gomodel.enterpilot.io/docs/advanced/resilience?utm_source=readme)
- [Labelling](https://gomodel.enterpilot.io/docs/features/labelling?utm_source=readme) - tag requests from HTTP headers or API keys and break down usage by label
- [User paths](https://gomodel.enterpilot.io/docs/features/user-path?utm_source=readme) - hierarchical scoping of keys, model access, budgets, usage, and request logs
- [Model access control](https://gomodel.enterpilot.io/docs/features/users?utm_source=readme) - per-group, per-user, and per-key model allowlists that intersect down the user-path tree
- [MCP gateway](https://gomodel.enterpilot.io/docs/features/mcp-gateway?utm_source=readme) - aggregate your MCP servers behind one authenticated endpoint
- [Passthrough API](https://gomodel.enterpilot.io/docs/features/passthrough-api?utm_source=readme) - provider-native APIs under `/p/{provider}/...`, with GoModel auth and tracking
- [Audio and image APIs](https://gomodel.enterpilot.io/docs/advanced/audio-api?utm_source=readme) - OpenAI-compatible text-to-speech, transcription, and [image generation and editing](https://gomodel.enterpilot.io/docs/advanced/images-api?utm_source=readme) with the same access rules, budgets, and cost tracking as chat
- [Provider replay state](https://gomodel.enterpilot.io/docs/advanced/extra-content?utm_source=readme) - preserves Gemini thought signatures and Anthropic thinking blocks across turns, APIs, and providers
- [Guardrails](https://gomodel.enterpilot.io/docs/advanced/guardrails?utm_source=readme) - request and response policies enforced at the gateway
- [Plugins](https://gomodel.enterpilot.io/docs/advanced/plugins?utm_source=readme) - one contract for guardrails, response and stream filters, header edits, and routing strategies; built in, compiled in, or loaded from a `.so` at startup
- [Workflows](https://gomodel.enterpilot.io/docs/advanced/workflows?utm_source=readme) - versioned per-request policies that scope cache, budgets, request logging, guardrail phases, and failover by user path, provider, or model
- [Provider key rotation](https://gomodel.enterpilot.io/docs/providers/key-rotation?utm_source=readme) - round-robin over multiple API keys to lift per-key rate limits
- [Observability](https://gomodel.enterpilot.io/docs/guides/prometheus-metrics?utm_source=readme) - Prometheus metrics, [OpenTelemetry](https://gomodel.enterpilot.io/docs/guides/opentelemetry?utm_source=readme) traces, request logs, and live request streaming in the dashboard
- [Playground](https://gomodel.enterpilot.io/docs/features/playground?utm_source=readme) - try any model or virtual model from the dashboard and inspect the exact request and response JSON

## GoModel Pro

[GoModel Pro](https://gomodel.enterpilot.io/docs/pro/overview?utm_source=readme) is the commercial build: the same gateway, configuration, and dashboard, with licensed extensions.

- [Prompt compression](https://gomodel.enterpilot.io/docs/pro/compression?utm_source=readme) - remove repeated and structural context before it reaches the provider, without changing the request shape
- [Intelligent routing](https://gomodel.enterpilot.io/docs/pro/intelligent-routing?utm_source=readme) - classify each request as easy or hard, then pick the healthiest and cheapest provider in that tier
- [OIDC single sign-on](https://gomodel.enterpilot.io/docs/pro/sso?utm_source=readme) - protect the dashboard with your identity provider using Authorization Code flow with PKCE

More in the documentation...

Not ready for Pro? [Sponsor GoModel](https://github.com/sponsors/ENTERPILOT) to keep the open-source gateway moving.

## Roadmap

See the [roadmap](https://gomodel.enterpilot.io/docs/about/roadmap?utm_source=readme) for GoModel Pro and the upcoming 0.3.0 release.

## Featured Sponsors

<a href="https://github.com/Neiko2002"><img src="https://github.com/Neiko2002.png" alt="Neiko2002" width="64"></a>
<a href="https://github.com/ajboainain"><img src="https://github.com/ajboainain.png" alt="ajboainain" width="64"></a>

**Goal: $1K/month** - [~15% achieved!](https://github.com/sponsors/ENTERPILOT)

If GoModel saves you money or time, [become a sponsor](https://github.com/sponsors/ENTERPILOT) or try [GoModel Pro](https://gomodel.enterpilot.io/docs/pro/overview?utm_source=readme).

## Community

We are on [Discord](https://discord.gg/gaEB9BQSPH). Feel free to stop by and tell us what you think about GoModel.
