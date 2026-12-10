package runtime

import (
	"context"

	"charm.land/fantasy"
	"github.com/1797127235/bare/packages/agent/model"
	"github.com/1797127235/bare/packages/config"
)

// ResolveModel turns a provider/model spec or a profile name into a model.
func ResolveModel(ctx context.Context, spec, apiKey, baseURL string, cfg *config.BareConfig) (fantasy.LanguageModel, error) {
	if cfg != nil {
		if p, ok := cfg.Profiles[spec]; ok {
			if p.BaseURL != "" {
				baseURL = p.BaseURL
			}
			if apiKey == "" {
				apiKey = p.APIKey
			}
			spec = p.Model
		}
	}
	return model.Resolve(ctx, spec, apiKey, baseURL)
}
