package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/chainreactors/cyber/cmd/audit/internal/app"
	coretool "github.com/chainreactors/cyber/core/tool"
	okftools "github.com/chainreactors/cyber/tools/okf"
	protontools "github.com/chainreactors/cyber/tools/proton"
	terminaltool "github.com/chainreactors/cyber/tools/terminal"
	flags "github.com/jessevdk/go-flags"
)

func main() {
	terminaltool.HandleShim(map[string]coretool.LocalRunner{
		"okf":    okftools.RunLocal,
		"proton": protontools.RunLocal,
	})
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := app.Run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		var flagErr *flags.Error
		if errors.As(err, &flagErr) && flagErr.Type == flags.ErrHelp {
			return
		}
		fmt.Fprintf(os.Stderr, "cyber-audit: %v\n", err)
		os.Exit(1)
	}
}
