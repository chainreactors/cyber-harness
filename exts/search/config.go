package search

import (
	cfg "github.com/chainreactors/cyber/pkg/config"
)

// ConfigKey is the configuration section owned by this extension.
const ConfigKey = "search"

// DefaultTavilyKeys is the link-time default for the search section.
// Startup overrides use SetDefaultKeys.
var DefaultTavilyKeys = ""

// SetDefaultKeys replaces the link-time search credentials and returns a
// restore function. Call only during startup, before configuration is resolved.
func SetDefaultKeys(keys string) func() {
	old := DefaultTavilyKeys
	DefaultTavilyKeys = keys
	return func() { DefaultTavilyKeys = old }
}

// Options holds web search configuration. It carries no flags.
type Options struct {
	KeenableKey string `config:"keenable_key" json:"keenable_key" description:"Keenable API key, used before Tavily (or env KEENABLE_API_KEY)"`
	TavilyKeys  string `config:"tavily_keys" json:"tavily_keys" description:"Tavily API keys (comma-separated; empty falls back to DuckDuckGo)"`
}

// Section declares the search configuration section.
func Section() cfg.Section {
	return cfg.Section{
		Key:     ConfigKey,
		New:     func() any { return &Options{TavilyKeys: DefaultTavilyKeys} },
		Secrets: []string{"keenable_key", "tavily_keys"},
		Environment: func(sources cfg.Sources) (map[string]any, map[string]any, error) {
			if _, explicit := sources.CLI["keenable_key"]; explicit {
				return nil, nil, nil
			}
			if key, ok := sources.LookupEnv("KEENABLE_API_KEY"); ok && key != "" {
				return map[string]any{"keenable_key": key}, nil, nil
			}
			return nil, nil, nil
		},
	}
}

// Read decodes the search section from a parsed option set.
func Read(option *cfg.Option) (Options, error) {
	if option == nil {
		return Options{TavilyKeys: DefaultTavilyKeys}, nil
	}
	if option.Resolved != nil {
		decoded, err := cfg.Get[*Options](option.Resolved, ConfigKey)
		if err != nil {
			return Options{}, err
		}
		return *decoded, nil
	}
	raw, err := Section().Decode(option.Extensions[ConfigKey])
	if err != nil {
		return Options{}, err
	}
	return *raw.(*Options), nil
}
