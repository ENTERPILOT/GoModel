// Default empty dashboard extension manifest for OSS builds.
// Commercial or custom distributions inject their own manifest at Vite build
// time via GOMODEL_DASHBOARD_EXT (mapped to the `$ext` alias in vite.config.js).

export const extensionManifest = Object.freeze({
  pages: Object.freeze([]),
  vmStrategies: Object.freeze({}),
  RequestTraceComponent: null,
  PlaygroundBadgeComponent: null,
  settingsSections: Object.freeze([]),
});
