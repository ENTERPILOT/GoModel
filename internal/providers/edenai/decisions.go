package edenai

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/systemone"
)

var (
	_ core.DecisionsProvider   = (*Provider)(nil)
	_ core.DecisionImageReader = (*Provider)(nil)
)

// Decisions translates text questions to Eden AI's System One-compatible API.
func (p *Provider) Decisions(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	return systemone.AnswerDecisions(ctx, req, p.Passthrough, systemone.Options{
		ProviderType:   "edenai",
		Endpoint:       "alpha/decisions",
		ImagesRefusal:  "Eden AI decision models read text only",
		DecodeRootCost: decodeCost,
	})
}

func (p *Provider) DecisionsReadImages() bool { return false }
