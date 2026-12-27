package ext

import "io/fs"

// SetDashboardAssets overrides the embedded admin dashboard static assets served
// by the gateway. The filesystem must hold static/dist/index.html and its built
// asset tree (matching the layout of internal/admin/dashboard). Setting nil
// restores the built-in open-source dashboard.
func (r *Registry) SetDashboardAssets(assets fs.FS) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dashboardAssets = assets
}

// DashboardAssets returns the custom dashboard filesystem registered via
// SetDashboardAssets, or nil when the built-in dashboard should be served.
func (r *Registry) DashboardAssets() fs.FS {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dashboardAssets
}

// SetDashboardAssets overrides the embedded admin dashboard assets on Default.
func SetDashboardAssets(assets fs.FS) { Default.SetDashboardAssets(assets) }
