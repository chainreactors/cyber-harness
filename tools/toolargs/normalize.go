package toolargs

import "strings"

// NormalizeFlags converts single-dash flags to double-dash when they match
// a known flag, and applies alias mappings. Unknown flags pass through.
// It stops at "--" and skips values consumed by valueFlags when provided.
func NormalizeFlags(args []string, known map[string]struct{}, aliases map[string]string, valueFlags ...map[string]bool) []string {
	var vf map[string]bool
	if len(valueFlags) > 0 {
		vf = valueFlags[0]
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		key := arg
		suffix := ""
		hasEq := false
		if idx := strings.IndexByte(arg, '='); idx > 0 {
			key = arg[:idx]
			suffix = arg[idx:]
			hasEq = true
		}
		if replacement, ok := aliases[key]; ok {
			key = replacement
		}
		normalized := arg
		if _, ok := known[key]; ok {
			normalized = "-" + key + suffix
		}
		out = append(out, normalized)
		if !hasEq && vf != nil && (vf[normalized] || vf[arg]) && i+1 < len(args) {
			i++
			out = append(out, args[i])
		}
	}
	return out
}
