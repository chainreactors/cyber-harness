package gogo

import (
	"reflect"
	"strings"

	"github.com/chainreactors/cyber/tools/toolargs"
	gogocore "github.com/chainreactors/gogo/v2/core"
	goflags "github.com/jessevdk/go-flags"
)

type flagKinds struct {
	boolShorts  map[rune]bool
	valueShorts map[rune]bool
	valueLongs  map[string]bool
}

var gogoFlagKinds = collectGogoFlagKinds()

func collectGogoFlagKinds() flagKinds {
	kinds := flagKinds{
		boolShorts:  make(map[rune]bool),
		valueShorts: make(map[rune]bool),
		valueLongs:  make(map[string]bool),
	}
	var opts gogocore.Runner
	parser := toolargs.NewGoFlagsParser("gogo", &opts)
	var walk func(*goflags.Group)
	walk = func(g *goflags.Group) {
		if g == nil {
			return
		}
		for _, opt := range g.Options() {
			isBool := isBoolOption(opt)
			if opt.ShortName != 0 {
				if isBool {
					kinds.boolShorts[opt.ShortName] = true
				} else {
					kinds.valueShorts[opt.ShortName] = true
				}
			}
			if opt.LongName != "" && !isBool {
				kinds.valueLongs["--"+opt.LongName] = true
			}
		}
		for _, sub := range g.Groups() {
			walk(sub)
		}
	}
	walk(parser.Group)
	return kinds
}

func isBoolOption(opt *goflags.Option) bool {
	t := opt.Field().Type
	for t.Kind() == reflect.Ptr || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	return t.Kind() == reflect.Bool
}

// ensureAutoFilePath pins gogo's auto-generated output files (--af, --hf,
// --ping, or smart modes such as -m s / -m ss / -m sc) to workDir when the
// caller omitted --path. Without --path, gogo falls back to the executable
// directory instead of the execution working directory.
func ensureAutoFilePath(args []string, workDir string) []string {
	if workDir == "" {
		return args
	}
	needsAutoPath, hasPath, ddIdx := inspectAutoFileArgs(args)
	if !needsAutoPath || hasPath {
		return args
	}
	return insertBeforeDoubleDash(args, ddIdx, "--path", workDir)
}

func inspectAutoFileArgs(args []string) (needsAutoPath, hasPath bool, ddIdx int) {
	ddIdx = -1
	var autoFile, hiddenFile, ping bool
	var mod string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			ddIdx = i
			break
		}
		if strings.HasPrefix(arg, "--") {
			key, val, hasEq := strings.Cut(arg, "=")
			switch key {
			case "--af":
				autoFile = !hasEq || isTruthyFlag(val)
			case "--hf":
				hiddenFile = !hasEq || isTruthyFlag(val)
			case "--ping":
				ping = !hasEq || isTruthyFlag(val)
			case "--path":
				if hasEq {
					hasPath = strings.TrimSpace(val) != ""
				} else if i+1 < len(args) {
					i++
					hasPath = strings.TrimSpace(args[i]) != ""
				} else {
					// Preserve trailing bare --path so go-flags reports the missing value.
					hasPath = true
				}
			case "--mod":
				if hasEq {
					mod = strings.TrimSpace(val)
				} else if i+1 < len(args) {
					i++
					mod = strings.TrimSpace(args[i])
				}
			default:
				if !hasEq && gogoFlagKinds.valueLongs[key] && i+1 < len(args) {
					i++
				}
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 {
			rest := arg[1:]
			for idx, r := range rest {
				if gogoFlagKinds.valueShorts[r] {
					tail := rest[idx+len(string(r)):]
					var val string
					if tail != "" {
						val = strings.TrimPrefix(tail, "=")
					} else if i+1 < len(args) {
						i++
						val = args[i]
					}
					if r == 'm' {
						mod = strings.TrimSpace(val)
					}
					break
				}
				if gogoFlagKinds.boolShorts[r] {
					tail := rest[idx+len(string(r)):]
					if strings.HasPrefix(tail, "=") {
						break
					}
					continue
				}
				break
			}
		}
	}

	needsAutoPath = autoFile || hiddenFile || ping || isAutoFileMod(mod)
	return needsAutoPath, hasPath, ddIdx
}

func isAutoFileMod(mod string) bool {
	switch strings.ToLower(strings.TrimSpace(mod)) {
	case "s", "ss", "sc", "sb":
		return true
	default:
		return false
	}
}

func isTruthyFlag(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "1", "t", "true", "y", "yes", "on":
		return true
	default:
		return false
	}
}

func insertBeforeDoubleDash(args []string, ddIdx int, extra ...string) []string {
	out := make([]string, 0, len(args)+len(extra))
	if ddIdx >= 0 && ddIdx <= len(args) {
		out = append(out, args[:ddIdx]...)
		out = append(out, extra...)
		out = append(out, args[ddIdx:]...)
		return out
	}
	out = append(out, args...)
	out = append(out, extra...)
	return out
}
