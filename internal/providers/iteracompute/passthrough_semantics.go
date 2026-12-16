package iteracompute

import "github.com/enterpilot/gomodel/internal/providers"

var passthroughSemanticEnricher = providers.NewSemanticEnricher("iteracompute", map[string]providers.PassthroughEndpointSemantics{
	"/chat/completions": {Operation: "iteracompute.chat_completions", GenAIOperation: "chat", RequestLogPath: "/v1/chat/completions"},
	"/responses":        {Operation: "iteracompute.responses", GenAIOperation: "responses", RequestLogPath: "/v1/responses"},
})
