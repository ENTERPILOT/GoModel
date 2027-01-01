package server

import (
	"log/slog"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
)

type passthroughProviderResolution struct {
	RouteProvider string
	ProviderType  string
	ProviderName  string
}

func resolvePassthroughProvider(provider core.RoutableProvider, routeProvider string) passthroughProviderResolution {
	routeProvider = strings.TrimSpace(routeProvider)
	if routeProvider == "" {
		return passthroughProviderResolution{}
	}

	if provider != nil {
		if named, ok := provider.(core.ProviderNameTypeResolver); ok {
			providerType := strings.TrimSpace(named.GetProviderTypeForName(routeProvider))
			slog.Debug("passthrough provider resolution", "routeProvider", routeProvider, "resolvedType", providerType, "hasNameTypeResolver", true)
			if providerType != "" {
				return passthroughProviderResolution{
					RouteProvider: routeProvider,
					ProviderType:  providerType,
					ProviderName:  routeProvider,
				}
			}
		} else {
			slog.Debug("passthrough provider resolution", "routeProvider", routeProvider, "hasNameTypeResolver", false)
		}
	} else {
		slog.Debug("passthrough provider resolution", "routeProvider", routeProvider, "provider", "nil")
	}

	result := passthroughProviderResolution{
		RouteProvider: routeProvider,
		ProviderType:  routeProvider,
		ProviderName:  workflowProviderNameForType(provider, routeProvider),
	}
	slog.Debug("passthrough provider resolution fallback", "routeProvider", routeProvider, "providerType", result.ProviderType, "providerName", result.ProviderName)
	return result
}

// passthroughAccessSelector derives an authorization selector from info,
// which carries the passthrough route provider/model and the configured
// instance the request dispatches to; it returns the selector and whether
// one could be built. The selector stays bound to that dispatched instance:
// canonicalizing the model through the registry can resolve a type-qualified
// or bare model to a different configured instance, and a grant for that
// instance must not authorize a submission sent under this one's credential.
func passthroughAccessSelector(provider core.RoutableProvider, info *core.PassthroughRouteInfo) (core.ModelSelector, bool) {
	if info == nil {
		return core.ModelSelector{}, false
	}

	model := strings.TrimSpace(info.Model)
	if model == "" {
		return core.ModelSelector{}, false
	}

	providerName := strings.TrimSpace(info.ProviderName)
	if providerName == "" {
		providerName = strings.TrimSpace(resolvePassthroughProvider(provider, info.Provider).ProviderName)
	}

	return core.ModelSelector{
		Provider: providerName,
		Model:    model,
	}, true
}
