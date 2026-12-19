package nvidianim

import (
	"log/slog"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

// adaptChatRequest adapts request members that NIM's Chat Completions dialect
// does not accept. It maps GoModel's common reasoning object onto NIM's flat
// reasoning_effort member and drops Responses client_metadata, which is
// request metadata rather than model input. Forwarding either unchanged makes
// NIM reject the request, including on the Responses-via-chat path.
func adaptChatRequest(req *core.ChatRequest) (*core.ChatRequest, error) {
	if req == nil {
		return req, nil
	}
	if req.ExtraFields.HasAny("client_metadata") {
		slog.Debug("dropping client_metadata; nvidia-nim rejects the member on chat completions",
			"model", req.Model)
		adapted := *req
		adapted.ExtraFields = core.CloneUnknownJSONFields(req.ExtraFields).Without("client_metadata")
		req = &adapted
	}
	if req.Reasoning == nil {
		return req, nil
	}
	if effort := strings.TrimSpace(req.Reasoning.Effort); effort != "" {
		return providers.AdaptReasoningEffortRequest(req, effort)
	}
	return providers.DropReasoning(req), nil
}
