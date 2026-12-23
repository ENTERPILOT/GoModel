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
var passthroughSemanticEnricher = providers.NewSemanticEnricher("imagineart", map[string]providers.PassthroughEndpointSemantics{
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
