package main

import (
	coretool "github.com/chainreactors/cyber/core/tool"
	curltools "github.com/chainreactors/cyber/tools/curl"
	gogotools "github.com/chainreactors/cyber/tools/gogo"
	katanatools "github.com/chainreactors/cyber/tools/katana"
	neutrontools "github.com/chainreactors/cyber/tools/neutron"
	okftools "github.com/chainreactors/cyber/tools/okf"
	protontools "github.com/chainreactors/cyber/tools/proton"
	"github.com/chainreactors/cyber/tools/scan"
	spraytools "github.com/chainreactors/cyber/tools/spray"
	zombietools "github.com/chainreactors/cyber/tools/zombie"
)

func localShimRunners() map[string]coretool.LocalRunner {
	return map[string]coretool.LocalRunner{
		"curl":    curltools.RunLocal,
		"gogo":    gogotools.RunLocal,
		"katana":  katanatools.RunLocal,
		"neutron": neutrontools.RunLocal,
		"okf":     okftools.RunLocal,
		"proton":  protontools.RunLocal,
		"spray":   spraytools.RunLocal,
		"zombie":  zombietools.RunLocal,
	}
}

func scannerDebugFlagEnabledFor(name string, args []string) bool {
	switch name {
	case "scan":
		return scan.DebugFlagEnabled(args)
	case "gogo":
		return gogotools.DebugFlagEnabled(args)
	case "spray":
		return spraytools.DebugFlagEnabled(args)
	case "zombie":
		return zombietools.DebugFlagEnabled(args)
	case "neutron":
		return neutrontools.DebugFlagEnabled(args)
	case "proton":
		return protontools.DebugFlagEnabled(args)
	case "katana":
		return katanatools.DebugFlagEnabled(args)
	default:
		return false
	}
}
