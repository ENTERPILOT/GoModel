package run

import (
	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/observability"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/aimlapi"
	"github.com/enterpilot/gomodel/internal/providers/anthropic"
	"github.com/enterpilot/gomodel/internal/providers/assetfeed"
	"github.com/enterpilot/gomodel/internal/providers/atlara"
	"github.com/enterpilot/gomodel/internal/providers/audiocpp"
	"github.com/enterpilot/gomodel/internal/providers/azure"
	"github.com/enterpilot/gomodel/internal/providers/bailian"
	"github.com/enterpilot/gomodel/internal/providers/bedrock"
	"github.com/enterpilot/gomodel/internal/providers/bedrockmantle"
	"github.com/enterpilot/gomodel/internal/providers/chatgpt"
	"github.com/enterpilot/gomodel/internal/providers/chutes"
	"github.com/enterpilot/gomodel/internal/providers/cohere"
	"github.com/enterpilot/gomodel/internal/providers/commandcode"
	"github.com/enterpilot/gomodel/internal/providers/coreweave"
	"github.com/enterpilot/gomodel/internal/providers/cortecs"
	"github.com/enterpilot/gomodel/internal/providers/deepinfra"
	"github.com/enterpilot/gomodel/internal/providers/deepseek"
	"github.com/enterpilot/gomodel/internal/providers/edenai"
	"github.com/enterpilot/gomodel/internal/providers/elevenlabs"
	"github.com/enterpilot/gomodel/internal/providers/entrim"
	"github.com/enterpilot/gomodel/internal/providers/fireworks"
	"github.com/enterpilot/gomodel/internal/providers/fluence"
	"github.com/enterpilot/gomodel/internal/providers/gemini"
	"github.com/enterpilot/gomodel/internal/providers/githubcopilot"
	"github.com/enterpilot/gomodel/internal/providers/groq"
	"github.com/enterpilot/gomodel/internal/providers/hetzner"
	"github.com/enterpilot/gomodel/internal/providers/jev"
	"github.com/enterpilot/gomodel/internal/providers/kilo"
	"github.com/enterpilot/gomodel/internal/providers/kimicode"
	"github.com/enterpilot/gomodel/internal/providers/kunavo"
	"github.com/enterpilot/gomodel/internal/providers/llamacpp"
	"github.com/enterpilot/gomodel/internal/providers/llmd"
	"github.com/enterpilot/gomodel/internal/providers/meta"
	"github.com/enterpilot/gomodel/internal/providers/minimax"
	"github.com/enterpilot/gomodel/internal/providers/mistral"
	"github.com/enterpilot/gomodel/internal/providers/nvidianim"
	"github.com/enterpilot/gomodel/internal/providers/ollama"
	"github.com/enterpilot/gomodel/internal/providers/openai"
	"github.com/enterpilot/gomodel/internal/providers/opencodego"
	"github.com/enterpilot/gomodel/internal/providers/openrouter"
	"github.com/enterpilot/gomodel/internal/providers/oracle"
	"github.com/enterpilot/gomodel/internal/providers/primeintellect"
	"github.com/enterpilot/gomodel/internal/providers/sglang"
	"github.com/enterpilot/gomodel/internal/providers/sidehop"
	"github.com/enterpilot/gomodel/internal/providers/together"
	"github.com/enterpilot/gomodel/internal/providers/trustedrouter"
	"github.com/enterpilot/gomodel/internal/providers/vertex"
	"github.com/enterpilot/gomodel/internal/providers/vllm"
	"github.com/enterpilot/gomodel/internal/providers/xai"
	"github.com/enterpilot/gomodel/internal/providers/xiaomi"
	"github.com/enterpilot/gomodel/internal/providers/zai"
)

// defaultProviderFactory builds the provider factory with every provider type
// the standard gateway ships with.
func defaultProviderFactory(cfg *config.Config) *providers.ProviderFactory {
	factory := providers.NewProviderFactory()

	if cfg.Metrics.Enabled {
		factory.SetHooks(observability.NewPrometheusHooks())
	}

	factory.Add(openai.Registration)
	factory.Add(openrouter.Registration)
	factory.Add(azure.Registration)
	factory.Add(bailian.Registration)
	factory.Add(oracle.Registration)
	factory.Add(aimlapi.Registration)
	factory.Add(anthropic.Registration)
	factory.Add(assetfeed.Registration)
	factory.Add(atlara.Registration)
	factory.Add(audiocpp.Registration)
	factory.Add(bedrock.Registration)
	factory.Add(bedrockmantle.Registration)
	factory.Add(chatgpt.Registration)
	factory.Add(chutes.Registration)
	factory.Add(cohere.Registration)
	factory.Add(commandcode.Registration)
	factory.Add(coreweave.Registration)
	factory.Add(cortecs.Registration)
	factory.Add(deepinfra.Registration)
	factory.Add(deepseek.Registration)
	factory.Add(edenai.Registration)
	factory.Add(elevenlabs.Registration)
	factory.Add(entrim.Registration)
	factory.Add(fireworks.Registration)
	factory.Add(fluence.Registration)
	factory.Add(gemini.Registration)
	factory.Add(githubcopilot.Registration)
	factory.Add(vertex.Registration)
	factory.Add(groq.Registration)
	factory.Add(hetzner.Registration)
	factory.Add(jev.Registration)
	factory.Add(kilo.Registration)
	factory.Add(kimicode.Registration)
	factory.Add(kunavo.Registration)
	factory.Add(llamacpp.Registration)
	factory.Add(llmd.Registration)
	factory.Add(meta.Registration)
	factory.Add(minimax.Registration)
	factory.Add(mistral.Registration)
	factory.Add(nvidianim.Registration)
	factory.Add(ollama.Registration)
	factory.Add(opencodego.Registration)
	factory.Add(primeintellect.Registration)
	factory.Add(sglang.Registration)
	factory.Add(sidehop.Registration)
	factory.Add(together.Registration)
	factory.Add(trustedrouter.Registration)
	factory.Add(vllm.Registration)
	factory.Add(xai.Registration)
	factory.Add(xiaomi.Registration)
	factory.Add(zai.Registration)

	return factory
}
