package fireworks

import (
	"context"
	"net/http"

	"github.com/enterpilot/gomodel/internal/core"
)

// https://docs.fireworks.ai/guides/prompt-caching#optimizing-inference-request-for-caching

const sessionHeader = "x-session-affinity"

// chatRequestHeaders maps the session id detected by GoModel (including
// X-Session-ID) to Fireworks' session affinity header.
func chatRequestHeaders(ctx context.Context, _ *core.ChatRequest) http.Header {
	if id := core.SessionIDFromContext(ctx); id != "" {
		return http.Header{http.CanonicalHeaderKey(sessionHeader): {id}}
	}
	return nil
}
