// Command gen writes tools/relay/api.gen.go from cyber-relay's openapi.json.
// Run it through `go generate ./tools/relay`.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/chainreactors/cyber/tools/relay/internal/gen"
)

func main() {
	ref := flag.String("ref", "", "cyber-relay commit whose docs/openapi.json the client follows")
	fetch := flag.Bool("fetch", false, "download the spec at -ref from GitHub chainreactors/cyber-relay before generating (that copy lags; prefer a local checkout)")
	spec := flag.String("spec", filepath.Join("testdata", "openapi.json"), "local copy of the spec (not committed)")
	out := flag.String("out", "api.gen.go", "generated file")
	flag.Parse()
	if err := run(*ref, *fetch, *spec, *out); err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
}

func run(ref string, fetch bool, spec, out string) error {
	if ref == "" {
		return fmt.Errorf("-ref is required")
	}
	if fetch {
		data, err := gen.Fetch(ref)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(spec), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(spec, data, 0o644); err != nil {
			return err
		}
	}
	data, err := os.ReadFile(spec)
	if err != nil {
		return fmt.Errorf("%w (copy the spec from a local cyber-relay checkout: mkdir -p %s && git -C <cyber-relay> show %s:docs/openapi.json > %s)", err, filepath.Dir(spec), ref, spec)
	}
	src, err := gen.Generate(data, ref)
	if err != nil {
		return err
	}
	return os.WriteFile(out, src, 0o644)
}
