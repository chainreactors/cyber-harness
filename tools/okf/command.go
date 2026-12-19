package okf

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	coretool "github.com/chainreactors/cyber/core/tool"
	"github.com/chainreactors/cyber/tools/toolargs"
)

// ReferenceURI is the command's virtual usage document.
const ReferenceURI = "cyber://skills/runtime/okf.md"

func NewCommand() coretool.Command {
	return coretool.Command{
		Name:            "okf",
		Usage:           "okf <validate|test> <path> [--format text|json]",
		QuickReference:  "### okf - validate OKF knowledge bundles\n  okf validate <path>   Check official OKF 0.2 conformance\n  okf test <path>       Run strict production checks",
		DescriptionPath: ReferenceURI,
		Run:             runCommand,
	}
}

func runCommand(ctx context.Context, execution *coretool.Execution) (any, error) {
	if execution == nil || len(execution.Args) < 2 {
		return nil, fmt.Errorf("usage: okf <validate|test> <path> [--format text|json]")
	}
	if sess := coretool.LocalSessionFromContext(ctx); sess != nil && sess.Supports("okf") {
		return nil, sess.RunLocal(ctx, coretool.LocalSpec{
			Command: "okf",
			Args:    execution.Args,
		})
	}
	dir := toolargs.ExecutionDir(ctx, execution.Dir, "")
	return executeOKF(ctx, execution.Args, dir, execution.Stdout)
}

// RunLocal executes okf natively inside the shim OS subprocess.
func RunLocal(ctx context.Context, rt *coretool.LocalRuntime) error {
	dir, _ := os.Getwd()
	_, err := executeOKF(ctx, rt.Args, dir, os.Stdout)
	return err
}

func executeOKF(ctx context.Context, args []string, dir string, stdout io.Writer) (any, error) {
	if len(args) < 2 {
		return nil, fmt.Errorf("usage: okf <validate|test> <path> [--format text|json]")
	}
	strict := false
	switch args[0] {
	case "validate":
	case "test":
		strict = true
	default:
		return nil, fmt.Errorf("unknown okf command %q", args[0])
	}
	format := "text"
	for i := 2; i < len(args); i++ {
		if args[i] == "--format" && i+1 < len(args) {
			format, i = args[i+1], i+1
		} else if strings.HasPrefix(args[i], "--format=") {
			format = strings.TrimPrefix(args[i], "--format=")
		} else {
			return nil, fmt.Errorf("unknown okf option %q", args[i])
		}
	}
	target := toolargs.ResolvePath(args[1], dir)
	if err := toolargs.ValidateNonStreamPath(ctx, target); err != nil {
		return nil, err
	}
	report, err := Validate(ctx, target, strict)
	if err != nil {
		return nil, err
	}
	switch format {
	case "json":
		encoded, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return nil, err
		}
		fmt.Fprintln(stdout, string(encoded))
	case "text":
		mode := "validate"
		if strict {
			mode = "test"
		}
		fmt.Fprintf(stdout, "OKF %s %s: %d issue(s)\n", report.Version, mode, len(report.Issues))
		for _, issue := range report.Issues {
			fmt.Fprintf(stdout, "%s %s [%s] %s\n", strings.ToUpper(string(issue.Level)), issue.Path, issue.Rule, issue.Message)
		}
	default:
		return nil, fmt.Errorf("unsupported output format %q", format)
	}
	if !report.Valid() {
		return report, fmt.Errorf("OKF %s failed", args[0])
	}
	return report, nil
}
