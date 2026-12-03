package server

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/anthropicapi"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/geminiapi"
)

// visibleModels builds the model catalog this caller is allowed to see: the
// provider catalog (unless only aliases are exposed), filtered by the key's
// model policy, merged with the virtual models in scope for the request's user
// path. Both GET /v1/models and GET /v1/models/{model} answer from it, so a
// retrieve can never surface a model the list would have hidden.
func (h *Handler) visibleModels(c *echo.Context) (*core.ModelsResponse, error) {
	// Create context with request ID for provider
	requestID := c.Request().Header.Get(core.RequestIDHeader)
	ctx := core.WithRequestID(c.Request().Context(), requestID)

	resp, err := h.provider.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	if h.keepOnlyAliasesAtModelsEndpoint {
		object := "list"
		if resp != nil && resp.Object != "" {
			object = resp.Object
		}
		resp = &core.ModelsResponse{Object: object, Data: []core.Model{}}
	}
	if h.modelAuthorizer != nil && resp != nil {
		resp = &core.ModelsResponse{
			Object: resp.Object,
			Data:   h.modelAuthorizer.FilterPublicModels(c.Request().Context(), resp.Data),
		}
	}
	if h.exposedModelLister != nil {
		ctx := c.Request().Context()
		// The target-access filter is only available when an authorizer is
		// set. It is asked as a request for source would be, so a virtual
		// model an allowlist names is listed.
		var allow func(source string, target core.ModelSelector) bool
		if h.modelAuthorizer != nil {
			allow = func(source string, target core.ModelSelector) bool {
				return h.modelAuthorizer.AllowsModel(ctx, core.NewRequestedModelSelector(source, ""), target)
			}
		}
		// User-path scoping of redirects is a property of the redirect itself, not
		// of the authorizer, so it must apply even when no authorizer is configured
		// (allow is nil there) — otherwise scoped redirect IDs leak to callers
		// outside their user_paths.
		if scoped, ok := h.exposedModelLister.(UserPathExposedModelLister); ok {
			resp = mergeExposedModelsResponse(resp, scoped.ExposedModelsForUserPath(core.UserPathFromContext(ctx), allow))
		} else if filtered, ok := h.exposedModelLister.(FilteredExposedModelLister); ok && allow != nil {
			resp = mergeExposedModelsResponse(resp, filtered.ExposedModelsFiltered(allow))
		} else {
			exposed := h.exposedModelLister.ExposedModels()
			if allow != nil {
				kept := make([]core.Model, 0, len(exposed))
				for _, model := range exposed {
					selector, err := core.ParseModelSelector(model.ID, "")
					if err != nil || !allow("", selector) {
						continue
					}
					kept = append(kept, model)
				}
				exposed = kept
			}
			resp = mergeExposedModelsResponse(resp, exposed)
		}
	}
	return resp, nil
}

// vllmModel is a model entry as a vLLM runtime advertises it: the shared model
// plus the context field its discovery reads. The type lives here, not on
// core.Model, so no other response can carry max_model_len and the default
// listing is untouched by the setting.
//
// max_model_len carries no omitempty: every entry has the field, because the
// clients this mode exists for decode the listing against a schema where it is
// required.
type vllmModel struct {
	core.Model
	MaxModelLen int `json:"max_model_len"`
}

// vllmModelsResponse is the model list in vLLM discovery compatibility mode.
type vllmModelsResponse struct {
	Object string      `json:"object"`
	Data   []vllmModel `json:"data"`
}

// vllmDiscoveryModels rewrites a listing into the shape a vLLM runtime
// advertises: owned_by "vllm" and a max_model_len on every entry, zero when the
// limit is unknown.
//
// Clients whose model discovery only understands a vLLM runtime (OpenCode
// probes /health and /v1/models) drop every entry that does not look like one,
// so a gateway that reports its real owners and no context field stays
// invisible to them. This keeps that compatibility a per-deployment choice:
// owned_by is metadata, but claiming to be vLLM is still a lie a deployment may
// not want to tell.
//
// The listing is copied, never rewritten in place: a provider that hands back
// the same models on every call must not have them changed under it.
func vllmDiscoveryModels(resp *core.ModelsResponse) vllmModelsResponse {
	if resp == nil {
		return vllmModelsResponse{Object: "list"}
	}
	out := vllmModelsResponse{
		Object: resp.Object,
		Data:   make([]vllmModel, 0, len(resp.Data)),
	}
	for _, model := range resp.Data {
		out.Data = append(out.Data, vllmDiscoveryModel(model))
	}
	return out
}

// vllmDiscoveryModel rewrites one model entry for vLLM discovery.
func vllmDiscoveryModel(model core.Model) vllmModel {
	out := vllmModel{Model: model, MaxModelLen: vllmModelLen(model)}
	out.OwnedBy = vllmDiscoveryOwner
	return out
}

// vllmModelLen returns the context limit to advertise for a model: the one the
// provider reported, and only when it reported none, the model's context
// window. A self-hosted runtime knows its own limit better than the catalog
// does. Zero means the limit is unknown, not that the entry is incomplete: the
// field is still advertised, because a client that decodes the listing against
// a schema where it is required fails the whole response over one entry missing
// it and hides every other model behind it.
func vllmModelLen(model core.Model) int {
	if model.MaxModelLen != nil && *model.MaxModelLen > 0 {
		return *model.MaxModelLen
	}
	if model.Metadata != nil && model.Metadata.ContextWindow != nil && *model.Metadata.ContextWindow > 0 {
		return *model.Metadata.ContextWindow
	}
	return 0
}

// vllmDiscoveryOwner is the value a vLLM runtime reports in owned_by and the
// only one its discovery accepts.
const vllmDiscoveryOwner = "vllm"

// RetrieveModel handles GET /v1/models/{model}
//
// Model IDs carry the provider prefix and may contain several slashes
// (groq/openai/gpt-oss-20b, fireworks/accounts/fireworks/models/glm-5p3-flash),
// so the route is a wildcard and the ID is the whole remainder of the path,
// raw or percent-encoded.
//
// @Summary      Retrieve a model
// @Tags         models
// @Produce      json
// @Security     BearerAuth
// @Param        model             path    string  true   "Model ID, e.g. openai/gpt-4.1-mini"
// @Param        anthropic-version header  string  false  "Anthropic API version, e.g. 2023-06-01. When present, the model and error bodies use the Anthropic envelopes instead of the OpenAI ones."
// @Param        x-goog-api-client header  string  false  "Sent by the Google Gen AI SDKs, e.g. google-genai-sdk/3.7.0 gl-python/3.11. A google-genai-sdk/ value, or an x-goog-api-key header, selects the Gemini model and error bodies (geminiapi.ModelsList, geminiapi.ModelInfo, geminiapi.ErrorResponse)."
// @Success      200    {object}  core.Model
// @Failure      401    {object}  core.OpenAIErrorEnvelope
// @Failure      404    {object}  core.OpenAIErrorEnvelope
// @Failure      502    {object}  core.OpenAIErrorEnvelope
// @Router       /v1/models/{model} [get]
func (h *Handler) RetrieveModel(c *echo.Context) error {
	modelID := retrieveModelID(c)
	if modelID == "" {
		// "/v1/models/" names no model; answer it as the list rather than as a
		// 404 for the empty model ID.
		return h.ListModels(c)
	}

	// Same user-path handling as the list endpoint, so both apply the same
	// visibility policy.
	if ok, err := applyUserPathHeaderToContext(c); !ok {
		return err
	}

	resp, err := h.visibleModels(c)
	if err != nil {
		return respondModelError(c, err)
	}

	var models []core.Model
	if resp != nil {
		models = resp.Data
	}
	model, ok, err := h.listedModel(c.Request().Context(), models, modelID)
	if err != nil {
		return respondModelError(c, err)
	}
	if !ok {
		return respondModelError(c, core.NewModelNotFoundError(modelID))
	}
	// The models routes are shared by both wire dialects; Anthropic SDK
	// clients are identified by the anthropic-version header they always
	// send (see ListModels).
	if c.Request().Header.Get("anthropic-version") != "" {
		return c.JSON(http.StatusOK, anthropicapi.FromModel(model))
	}
	if core.IsGeminiClient(c.Request().Header) {
		return c.JSON(http.StatusOK, geminiapi.FromModel(model))
	}
	if model.Object == "" {
		model.Object = "model"
	}
	if h.vllmDiscoveryCompat {
		return c.JSON(http.StatusOK, vllmDiscoveryModel(model))
	}
	return c.JSON(http.StatusOK, model)
}

// listedModel finds the listed model an ID names: the listed ID itself, or
// the model it resolves to the way an inference request would, so a bare ID
// that works for chat (gpt-6-luna) also retrieves its listed model
// (openai/gpt-6-luna). A resolution error (a registry that is not ready, a
// malformed ID) is returned as inference would report it.
func (h *Handler) listedModel(ctx context.Context, models []core.Model, modelID string) (core.Model, bool, error) {
	find := func(id string) (core.Model, bool) {
		for _, model := range models {
			if model.ID == id {
				return model, true
			}
		}
		return core.Model{}, false
	}
	if model, ok := find(modelID); ok {
		return model, true, nil
	}
	selector, err := resolveServiceModel(ctx, h.provider, h.modelResolver, modelID, "")
	if err != nil {
		return core.Model{}, false, err
	}
	model, ok := find(selector.QualifiedModel())
	return model, ok, nil
}

// respondModelError renders a retrieve failure in the caller's dialect, the
// same way the success body is chosen: an Anthropic SDK client — identified by
// the anthropic-version header it always sends — never has to parse an OpenAI
// envelope, whether the model is unknown or the upstream call failed. A 401
// is raised by the auth middleware before the handler runs and stays in the
// OpenAI envelope.
func respondModelError(c *echo.Context, err error) error {
	if c.Request().Header.Get("anthropic-version") != "" {
		return handleErrorAsAnthropic(c, err)
	}
	return handleError(c, err)
}

// retrieveModelID reads the model ID from the wildcard segment of
// /v1/models/*. Echo hands path params back percent-encoded, so an ID sent as
// openai%2Fgpt-4.1-mini resolves to the same model as openai/gpt-4.1-mini.
func retrieveModelID(c *echo.Context) string {
	raw := strings.TrimPrefix(c.Param("*"), "/")
	if raw == "" {
		return ""
	}
	if decoded, err := url.PathUnescape(raw); err == nil {
		return decoded
	}
	return raw
}
