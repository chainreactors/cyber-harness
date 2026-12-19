package toolargs

import (
	"os"
	"path/filepath"
	"strings"
)

// ResolveRelativePaths resolves relative file paths in args against workDir.
// fileFlags is the set of flags whose next argument (or =value) is a file path.
// When valueFlags is non-nil, values of non-file value flags are skipped so an
// argument value resembling a file flag (e.g. -p -I) is never misinterpreted.
func ResolveRelativePaths(args []string, fileFlags, valueFlags map[string]bool, workDir string) []string {
	return resolveRelativeFlags(args, fileFlags, valueFlags, workDir, ResolvePath)
}

// ResolveRelativeExistingPaths resolves relative file paths in args against
// workDir only when the resolved file actually exists as a non-directory file.
// Use this for dual-purpose flags (such as katana's -list/-u/-r/-H or gogo's -w/-F)
// that accept either a literal value (URL, preset, header) or a file path.
func ResolveRelativeExistingPaths(args []string, fileFlags, valueFlags map[string]bool, workDir string) []string {
	return resolveRelativeFlags(args, fileFlags, valueFlags, workDir, ResolveExistingPath)
}

func resolveRelativeFlags(args []string, fileFlags, valueFlags map[string]bool, workDir string, resolve func(value, workDir string) string) []string {
	if workDir == "" || len(fileFlags) == 0 {
		return args
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if key, value, ok := strings.Cut(arg, "="); ok {
			if fileFlags[key] {
				out = append(out, key+"="+resolve(value, workDir))
				continue
			}
			out = append(out, arg)
			continue
		}
		if fileFlags[arg] && i+1 < len(args) {
			out = append(out, arg)
			i++
			out = append(out, resolve(args[i], workDir))
			continue
		}
		if valueFlags[arg] && i+1 < len(args) {
			out = append(out, arg, args[i+1])
			i++
			continue
		}
		out = append(out, arg)
	}
	return out
}

// ResolvePath resolves a single path relative to workDir.
// Returns value unchanged if workDir is empty, value is empty, absolute,
// a URL, a stream/stdin path, or starts with "-".
func ResolvePath(value, workDir string) string {
	if workDir == "" || value == "" || filepath.IsAbs(value) || strings.HasPrefix(value, "-") || classifyLexicalStreamPath(value, true) != streamPathRegular || strings.Contains(value, "://") {
		return value
	}
	return filepath.Join(workDir, value)
}

// ResolveExistingPath resolves value relative to workDir only when the
// resulting path exists on disk as a non-directory file; otherwise value is
// returned unchanged so literal values (URLs, built-in presets, headers,
// base64 payloads) are preserved.
func ResolveExistingPath(value, workDir string) string {
	if workDir == "" || value == "" || filepath.IsAbs(value) || strings.HasPrefix(value, "-") || classifyLexicalStreamPath(value, true) != streamPathRegular || strings.Contains(value, "://") {
		return value
	}
	candidate := filepath.Join(workDir, value)
	if IsStreamInputPath(candidate, false) {
		return candidate
	}
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate
	}
	return value
}
