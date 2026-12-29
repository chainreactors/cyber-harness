package search

import (
	"testing"

	cfg "github.com/chainreactors/cyber/pkg/config"
)

func TestKeenableKeyComesFromEnvironmentUnlessSetOnTheCommandLine(t *testing.T) {
	lookup := func(name string) (string, bool) { return "env-key", name == "KEENABLE_API_KEY" }
	overrides, _, err := Section().Environment(cfg.Sources{LookupEnv: lookup})
	if err != nil || overrides["keenable_key"] != "env-key" {
		t.Fatalf("environment key was not used: %v, %v", overrides, err)
	}
	overrides, _, err = Section().Environment(cfg.Sources{CLI: map[string]any{"keenable_key": ""}, LookupEnv: lookup})
	if err != nil || len(overrides) != 0 {
		t.Fatalf("environment replaced an explicit value: %v, %v", overrides, err)
	}
}
