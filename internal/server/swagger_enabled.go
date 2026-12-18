//go:build swagger

package server

import (
	echoswagger "github.com/swaggo/echo-swagger"
)

// SwaggerAvailable reports whether this binary was built with Swagger UI support.
func SwaggerAvailable() bool {
	return true
}

func registerSwagger(public groupRoutes, cfg *Config) {
	if cfg != nil && cfg.SwaggerEnabled {
		public.GET("/swagger/*", echoswagger.WrapHandlerV3)
	}
}
