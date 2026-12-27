// Package main is the entry point for the LLM gateway server.
package main

import (
	"context"
	"os"

	"github.com/enterpilot/gomodel/run"
)

// @title          GoModel API
// @version        1.0
// @description    AI gateway routing requests to multiple LLM providers (OpenAI, Anthropic, Gemini, Groq, Fireworks AI, Meta, OpenRouter, Kilo AI, DeepSeek, Z.ai, xAI, MiniMax, Xiaomi MiMo, Mistral AI, OpenCode Go, Oracle, Ollama, Bailian). Drop-in OpenAI-compatible API.
// @BasePath       /
// @schemes        http
// @securityDefinitions.apikey BearerAuth
// @in             header
// @name           Authorization
// @securityDefinitions.apikey GeminiApiKey
// @in             header
// @name           x-goog-api-key
// @description    A GoModel key sent the way Gemini SDKs send theirs. Accepted on /v1beta routes only.
// @securityDefinitions.apikey GeminiQueryKey
// @in             query
// @name           key
// @description    A GoModel key in the query, as plain Gemini REST calls send theirs. Accepted on /v1beta routes only; prefer the header, since a URL can end up in the logs of a proxy.
func main() {
	err := run.Run(context.Background(), run.Options{
		ProductName:          "gomodel",
		ConfigureSwaggerDocs: configureSwaggerDocs,
	})
	if code := run.ExitCode(err); code != 0 {
		os.Exit(code)
	}
}
