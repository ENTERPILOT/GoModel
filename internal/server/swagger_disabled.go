//go:build !swagger

package server

// SwaggerAvailable reports whether this binary was built with Swagger UI support.
func SwaggerAvailable() bool {
	return false
}

func registerSwagger(_ groupRoutes, _ *Config) {}
