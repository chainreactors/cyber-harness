package toolargs

import (
	"path/filepath"
	"strings"
)

// ResolveRelativePaths resolves relative file paths in args against workDir.
// fileFlags is the set of flags whose next argument (or =value) is a file path.
func ResolveRelativePaths(args []string, fileFlags map[string]bool, workDir string) []string {
	if workDir == "" {
		return args
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if key, value, ok := strings.Cut(arg, "="); ok {
			if fileFlags[key] {
				out = append(out, key+"="+resolvePath(value, workDir))
				continue
			}
			out = append(out, arg)
			continue
		}
		if fileFlags[arg] && i+1 < len(args) {
			out = append(out, arg)
			i++
			out = append(out, resolvePath(args[i], workDir))
			continue
		}
		out = append(out, arg)
	}
	return out
}

// resolvePath resolves a single path relative to workDir.
// Returns value unchanged if empty, absolute, stdin placeholder, or starts with "-".
func resolvePath(value, workDir string) string {
	if value == "" || filepath.IsAbs(value) || strings.HasPrefix(value, "-") || value == "/dev/stdin" {
		return value
	}
	return filepath.Join(workDir, value)
}
