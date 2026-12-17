package toolargs

import (
	"bytes"
	"reflect"

	goflags "github.com/jessevdk/go-flags"
)

// GoFlagsValueFlags inspects a go-flags option struct and returns the set of
// short ("-x") and long ("--name") flags that consume a separate argument value.
func GoFlagsValueFlags(data any) map[string]bool {
	parser := goflags.NewParser(data, goflags.None)
	out := make(map[string]bool)
	walkGoFlagsOptions(parser.Groups(), func(opt *goflags.Option) {
		if isGoFlagsBoolType(opt.Field().Type) {
			return
		}
		if opt.ShortName != 0 {
			out["-"+string(opt.ShortName)] = true
		}
		if opt.LongName != "" {
			out["--"+opt.LongName] = true
		}
	})
	return out
}

// GoFlagsBoolShortFlags inspects a go-flags option struct and returns the set
// of single-character short flags that do not consume a separate value,
// including the built-in -h help flag unless the struct overrides short 'h'.
func GoFlagsBoolShortFlags(data any) map[rune]bool {
	parser := goflags.NewParser(data, goflags.None)
	out := make(map[rune]bool)
	hasShortH := false
	walkGoFlagsOptions(parser.Groups(), func(opt *goflags.Option) {
		if opt.ShortName == 'h' {
			hasShortH = true
		}
		if opt.ShortName != 0 && isGoFlagsBoolType(opt.Field().Type) {
			out[opt.ShortName] = true
		}
	})
	if !hasShortH {
		out['h'] = true
	}
	return out
}

func walkGoFlagsOptions(groups []*goflags.Group, visit func(*goflags.Option)) {
	for _, g := range groups {
		for _, opt := range g.Options() {
			visit(opt)
		}
		walkGoFlagsOptions(g.Groups(), visit)
	}
}

func isGoFlagsBoolType(tp reflect.Type) bool {
	for {
		switch tp.Kind() {
		case reflect.Slice, reflect.Pointer:
			tp = tp.Elem()
		case reflect.Bool:
			return true
		case reflect.Func:
			return tp.NumIn() == 0
		default:
			return false
		}
	}
}

// NewGoFlagsParser returns the parser shared by a scanner's runtime argument
// handling and generated help. Keeping both paths on the same options struct
// prevents the CLI documentation from drifting away from accepted flags.
func NewGoFlagsParser(name string, data any) *goflags.Parser {
	parser := goflags.NewParser(data, goflags.Default&^goflags.PrintErrors)
	parser.Name = name
	parser.Usage = "[OPTIONS]"
	return parser
}

// GoFlagsHelp renders help directly from go-flags struct tags.
func GoFlagsHelp(name string, data any) string {
	parser := NewGoFlagsParser(name, data)
	if _, err := parser.ParseArgs([]string{"-h"}); err != nil {
		if flagsErr, ok := err.(*goflags.Error); ok && flagsErr.Type == goflags.ErrHelp {
			return flagsErr.Error()
		}
	}

	var buf bytes.Buffer
	parser.WriteHelp(&buf)
	return buf.String()
}
