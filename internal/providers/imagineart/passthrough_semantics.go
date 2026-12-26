package imagineart

import (
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

// Native ImagineArt routes keep their /p/imagineart/... request log paths;
// the table only names the semantic operation so generation traffic is not
// logged as generic provider_passthrough. Video generation has no GenAI
// operation in the gateway's vocabulary yet, and the catalog/pricing routes
// are not inference at all. The status route carries a job id in its path,
// so it cannot be keyed in this static table and keeps the generic path.
var passthroughSemanticTable = providers.NewSemanticEnricher("imagineart", map[string]providers.PassthroughEndpointSemantics{
	"/image/generate": {
		Operation:      "imagineart.image_generate",
		GenAIOperation: string(core.OperationImageGenerations),
		RequestLogPath: "/p/imagineart/image/generate",
	},
	"/video/generate": {
		Operation:      "imagineart.video_generate",
		RequestLogPath: "/p/imagineart/video/generate",
	},
	"/models": {
		Operation:      "imagineart.models",
		RequestLogPath: "/p/imagineart/models",
	},
	"/cost": {
		Operation:      "imagineart.cost",
		RequestLogPath: "/p/imagineart/cost",
	},
})

var passthroughSemanticEnricher = imagineartPassthroughEnricher{}

// imagineartPassthroughEnricher adds the authorization shape of the native
// routes to the static table. Only the two generation submissions act on the
// model the body names. Every other route, above all the job-status read
// addressed by id, acts on the whole account: a model field a caller adds
// to such a request says nothing about whose job it is, so it must not
// narrow authorization to a model grant.
type imagineartPassthroughEnricher struct{}

func (imagineartPassthroughEnricher) ProviderType() string {
	return passthroughSemanticTable.ProviderType()
}

func (imagineartPassthroughEnricher) Enrich(snapshot *core.RequestSnapshot, env *core.WhiteBoxPrompt, info *core.PassthroughRouteInfo) *core.PassthroughRouteInfo {
	enriched := passthroughSemanticTable.Enrich(snapshot, env, info)
	if enriched == nil {
		return nil
	}
	switch providers.PassthroughEndpointPath(enriched) {
	case "/image/generate", "/video/generate":
	default:
		enriched.RequiresProviderAccess = true
	}
	return enriched
}
