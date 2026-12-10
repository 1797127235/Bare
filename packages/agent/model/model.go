// Package model resolves provider/model-id specs into fantasy language models.
package model

import (
	"context"
	"fmt"
	"os"
	"strings"

	"charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
	"charm.land/fantasy/providers/google"
	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openrouter"
)

// Resolve parses "provider/model-id" and builds the language model.
// apiKey/baseURL overrides fall back to provider-specific env vars.
func Resolve(ctx context.Context, spec, apiKey, baseURL string) (fantasy.LanguageModel, error) {
	provider, id, ok := strings.Cut(spec, "/")
	if !ok || id == "" {
		return nil, fmt.Errorf("model must be provider/model-id (e.g. openai/gpt-5.2), got %q", spec)
	}
	envKey := func(names ...string) string {
		if apiKey != "" {
			return apiKey
		}
		for _, n := range names {
			if v := os.Getenv(n); v != "" {
				return v
			}
		}
		return ""
	}
	switch provider {
	case "openai", "compat", "openai-compatible":
		opts := []openai.Option{openai.WithAPIKey(envKey("OPENAI_API_KEY"))}
		if baseURL != "" {
			opts = append(opts, openai.WithBaseURL(baseURL))
		}
		p, err := openai.New(opts...)
		if err != nil {
			return nil, err
		}
		return p.LanguageModel(ctx, id)
	case "anthropic":
		opts := []anthropic.Option{anthropic.WithAPIKey(envKey("ANTHROPIC_API_KEY"))}
		if baseURL != "" {
			opts = append(opts, anthropic.WithBaseURL(baseURL))
		}
		p, err := anthropic.New(opts...)
		if err != nil {
			return nil, err
		}
		return p.LanguageModel(ctx, id)
	case "google":
		opts := []google.Option{google.WithGeminiAPIKey(envKey("GOOGLE_API_KEY", "GEMINI_API_KEY"))}
		if baseURL != "" {
			opts = append(opts, google.WithBaseURL(baseURL))
		}
		p, err := google.New(opts...)
		if err != nil {
			return nil, err
		}
		return p.LanguageModel(ctx, id)
	case "openrouter":
		opts := []openrouter.Option{openrouter.WithAPIKey(envKey("OPENROUTER_API_KEY"))}
		p, err := openrouter.New(opts...)
		if err != nil {
			return nil, err
		}
		return p.LanguageModel(ctx, id)
	default:
		return nil, fmt.Errorf("unsupported provider %q (openai|compat|anthropic|google|openrouter)", provider)
	}
}
