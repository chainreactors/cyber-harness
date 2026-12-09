package terminal

import (
	"context"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

func TestInterpreterPanicFailsOnlyItsCommand(t *testing.T) {
	runner, err := interp.New()
	if err != nil {
		t.Fatal(err)
	}
	script := &syntax.File{Stmts: []*syntax.Stmt{{Cmd: &syntax.CallExpr{Args: []*syntax.Word{{Parts: []syntax.WordPart{(*syntax.Lit)(nil)}}}}}}}
	err = runScript(context.Background(), runner, script)
	if err == nil || !strings.HasPrefix(err.Error(), "shell interpreter failed: ") {
		t.Fatalf("err = %v", err)
	}
}
