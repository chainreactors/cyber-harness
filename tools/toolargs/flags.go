package toolargs

import (
	"strings"
)

func BoolFlagEnabled(args []string, long string) bool {
	return BoolFlagEnabledWith(args, map[string]bool{long: true}, nil)
}

// BoolFlagEnabledWith reports whether any boolean flag in targets is enabled
// in args using last-flag-wins semantics, stopping at "--" and skipping values
// of flags listed in valueFlags.
func BoolFlagEnabledWith(args []string, targets, valueFlags map[string]bool) bool {
	enabled := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if len(arg) > 2 && arg[0] == '-' && arg[1] != '-' {
			short := arg[:2]
			if arg[2] == '=' {
				if targets[short] {
					enabled = truthyFlagValue(arg[3:])
				}
				continue
			}
			if valueFlags[short] && !valueFlags[arg] {
				continue
			}
		}
		if key, val, ok := strings.Cut(arg, "="); ok {
			if targets[key] {
				enabled = truthyFlagValue(val)
			}
			continue
		}
		if targets[arg] {
			enabled = true
			continue
		}
		if valueFlags[arg] && i+1 < len(args) {
			i++
		}
	}
	return enabled
}

// InsertBeforeDoubleDash inserts extra arguments before the first "--" token
// (or appends them at the end if "--" is absent) so injected flags are never
// turned into positional arguments.
func InsertBeforeDoubleDash(args []string, extra ...string) []string {
	if len(extra) == 0 {
		return args
	}
	for i, arg := range args {
		if arg == "--" {
			out := make([]string, 0, len(args)+len(extra))
			out = append(out, args[:i]...)
			out = append(out, extra...)
			out = append(out, args[i:]...)
			return out
		}
	}
	out := make([]string, 0, len(args)+len(extra))
	out = append(out, args...)
	out = append(out, extra...)
	return out
}

// RewriteFlagValue replaces occurrences of flags whose value equals from with
// to, stopping at "--" and skipping values of other flags in valueFlags.
func RewriteFlagValue(args []string, flags, valueFlags map[string]bool, from, to string) []string {
	if len(args) == 0 || len(flags) == 0 {
		return args
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if key, val, ok := strings.Cut(arg, "="); ok {
			if flags[key] && val == from {
				out = append(out, key+"="+to)
				continue
			}
			out = append(out, arg)
			continue
		}
		if flags[arg] && i+1 < len(args) {
			i++
			val := args[i]
			if val == from {
				val = to
			}
			out = append(out, arg, val)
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

func HasFlag(args []string, long string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == long || strings.HasPrefix(arg, long+"=") {
			return true
		}
	}
	return false
}

// HasAnyFlag reports whether args contains any flag in targets, stopping at
// "--" and skipping values of flags listed in valueFlags.
func HasAnyFlag(args []string, targets, valueFlags map[string]bool) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return false
		}
		if targets[arg] {
			return true
		}
		if len(arg) > 2 && arg[0] == '-' && arg[1] != '-' {
			short := arg[:2]
			if arg[2] == '=' {
				if targets[short] {
					return true
				}
				continue
			}
			if valueFlags[short] && !valueFlags[arg] {
				if targets[short] {
					return true
				}
				continue
			}
		}
		if key, _, ok := strings.Cut(arg, "="); ok {
			if targets[key] {
				return true
			}
			continue
		}
		if valueFlags[arg] && i+1 < len(args) {
			i++
		}
	}
	return false
}

// HasHelpFlag reports whether args requests CLI help (-h or --help), stopping
// at "--" and skipping values of flags listed in valueFlags.
func HasHelpFlag(args []string, valueFlags map[string]bool) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return false
		}
		if arg == "-h" || arg == "--help" {
			return true
		}
		if valueFlags[arg] && i+1 < len(args) {
			i++
		}
	}
	return false
}

// ExpandGoFlagsShortArgs canonicalizes single-dash short flags for jessevdk/go-flags
// commands using boolShorts and valueFlags derived from the option struct:
//   - splits combined short boolean clusters (e.g. "-eL" -> "-e", "-l", "-"; "-qj" -> "-q", "-j")
//   - splits trailing value-taking short flags (e.g. "-ef out.txt" -> "-e", "-f", "out.txt")
//   - separates attached short values (e.g. "-f/dev/stdout" -> "-f", "/dev/stdout", "-l-" -> "-l", "-")
//   - applies optional expand rewrites for boolean short flags (e.g. 'L' -> ["-l", "-"])
//
// Stops at "--" and never inspects values consumed by valueFlags.
func ExpandGoFlagsShortArgs(args []string, boolShorts map[rune]bool, valueFlags map[string]bool, expand map[rune][]string) []string {
	if len(args) == 0 {
		return args
	}
	out := make([]string, 0, len(args)+2)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if valueFlags[arg] {
			out = append(out, arg)
			if i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
			continue
		}
		if len(arg) < 2 || arg[0] != '-' || arg[1] == '-' {
			out = append(out, arg)
			continue
		}

		runes := []rune(arg[1:])
		if len(runes) == 1 {
			if repl, ok := expand[runes[0]]; ok {
				out = append(out, repl...)
			} else {
				out = append(out, arg)
			}
			continue
		}

		// jessevdk/go-flags rejects "=value" on boolean flags; pass through intact
		// so the parser reports a consistent error instead of dropping or mutating it.
		if runes[1] == '=' && boolShorts[runes[0]] {
			out = append(out, arg)
			continue
		}

		// Value-taking first short flag: -x=VAL stays intact, -xVAL splits even
		// when VAL itself contains '=' (e.g. -pfoo=bar, -f/tmp/a=b, -l-).
		firstShort := "-" + string(runes[0])
		if valueFlags[firstShort] {
			if runes[1] == '=' {
				out = append(out, arg)
			} else {
				out = append(out, firstShort, string(runes[1:]))
			}
			continue
		}

		// Short boolean cluster, optionally followed by one value-taking short flag
		// (e.g. -eL, -evLf out.txt, -eLf=out.txt, -eLf/dev/stdout).
		restIdx := len(runes)
		for idx, r := range runes {
			if !boolShorts[r] {
				restIdx = idx
				break
			}
		}
		if restIdx == 0 {
			out = append(out, arg)
			continue
		}
		if restIdx == len(runes) {
			for _, r := range runes {
				if repl, ok := expand[r]; ok {
					out = append(out, repl...)
				} else {
					out = append(out, "-"+string(r))
				}
			}
			continue
		}
		tailShort := "-" + string(runes[restIdx])
		if !valueFlags[tailShort] {
			out = append(out, arg)
			continue
		}
		// jessevdk/go-flags only permits a value-taking short flag after a boolean
		// cluster when it is the final short flag (-ef val) or uses '=' (-ef=val).
		// Leave forms like -efOO untouched so the parser reports unknown flag 'O'.
		if restIdx+1 < len(runes) && runes[restIdx+1] != '=' {
			out = append(out, arg)
			continue
		}
		for _, r := range runes[:restIdx] {
			if repl, ok := expand[r]; ok {
				out = append(out, repl...)
			} else {
				out = append(out, "-"+string(r))
			}
		}
		if restIdx+1 < len(runes) {
			out = append(out, tailShort+"="+string(runes[restIdx+2:]))
		} else {
			out = append(out, tailShort)
			if i+1 < len(args) {
				i++
				out = append(out, args[i])
			}
		}
	}
	return out
}

func truthyFlagValue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "1", "t", "true", "y", "yes", "on":
		return true
	default:
		return false
	}
}
