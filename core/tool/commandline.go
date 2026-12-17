// SplitCommandLine parses command text without executing it.
package tool

import (
	"fmt"
	"strings"
)

func SplitCommandLine(input string) ([]string, error) {
	var tokens []string
	var current strings.Builder
	var quote rune
	escaped := false
	hasToken := false
	lineStart := true

	runes := []rune(input)
	for i := 0; i < len(runes); i++ {
		value := runes[i]
		if quote == '\'' {
			if value == '\'' {
				quote = 0
			} else {
				current.WriteRune(value)
			}
			continue
		}
		if quote == '"' {
			if escaped {
				switch value {
				case '\\', '"', '$', '`':
					current.WriteRune(value)
				default:
					current.WriteRune('\\')
					current.WriteRune(value)
				}
				escaped = false
				continue
			}
			if value == '\\' {
				escaped = true
				continue
			}
			if value == '"' {
				quote = 0
				continue
			}
			current.WriteRune(value)
			continue
		}

		// Outside quotes.
		if escaped {
			switch value {
			case '\n':
				// Backslash-newline line continuation.
			case '\r':
				if i+1 < len(runes) && runes[i+1] == '\n' {
					i++
				}
			default:
				current.WriteRune(value)
				hasToken = true
			}
			escaped = false
			lineStart = false
			continue
		}
		if lineStart && value == '#' {
			for i < len(runes) && runes[i] != '\n' {
				i++
			}
			lineStart = true
			continue
		}
		if value == '\\' {
			escaped = true
			lineStart = false
			continue
		}
		if value == '\'' || value == '"' {
			quote = value
			hasToken = true
			lineStart = false
			continue
		}
		if value == ' ' || value == '\t' || value == '\n' || value == '\r' {
			if hasToken {
				tokens = append(tokens, current.String())
				current.Reset()
				hasToken = false
			}
			if value == '\n' || value == '\r' {
				lineStart = true
			}
			continue
		}
		current.WriteRune(value)
		hasToken = true
		lineStart = false
	}
	if escaped {
		current.WriteRune('\\')
		hasToken = true
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote")
	}
	if hasToken {
		tokens = append(tokens, current.String())
	}
	return tokens, nil
}

func JoinCommandLine(name string, args []string) string {
	parts := make([]string, 0, len(args)+1)
	parts = append(parts, quoteCommandArg(name))
	for _, arg := range args {
		parts = append(parts, quoteCommandArg(arg))
	}
	return strings.Join(parts, " ")
}

func quoteCommandArg(arg string) string {
	if isSafeUnquotedPOSIX(arg) {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
}

func isSafeUnquotedPOSIX(arg string) bool {
	if arg == "" {
		return false
	}
	for i := 0; i < len(arg); i++ {
		c := arg[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '/' || c == '.' || c == '-' || c == ':' || c == '@' || c == ',' || c == '+' || c == '%' {
			continue
		}
		return false
	}
	return true
}
