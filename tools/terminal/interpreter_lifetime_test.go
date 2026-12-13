package terminal

import (
	"context"
	"testing"
	"time"

	coretool "github.com/chainreactors/cyber/core/tool"
)

func TestInterpreterDrainsAbandonedCommandsBeforeResult(t *testing.T) {
	requirePOSIXShell(t)
	cases := []struct {
		command      string
		expectStatus int // 0 means command-substitution pipe held until timeout
	}{
		{command: "linger & barrier", expectStatus: 125},
		{command: "value=$(linger >/dev/null & barrier); printf done", expectStatus: 125},
		{command: "value=$(linger & barrier); printf done", expectStatus: 0},
	}
	for _, tc := range cases {
		t.Run(tc.command, func(t *testing.T) {
			started, stopped := make(chan struct{}), make(chan struct{})
			registry, _ := loadTestRegistry(t, commandBatch(
				coretool.Command{Name: "linger", Run: func(ctx context.Context, _ *coretool.Execution) (any, error) {
					close(started)
					<-ctx.Done()
					close(stopped)
					return nil, ctx.Err()
				}},
				coretool.Command{Name: "barrier", Run: func(ctx context.Context, _ *coretool.Execution) (any, error) {
					select {
					case <-started:
						return nil, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				}},
			))
			bash := NewBashTool(t.TempDir(), 5, nil)
			defer bash.Close()
			bash.SetCommandRegistry(registry)
			timeout := 5 * time.Second
			if tc.expectStatus == 0 {
				timeout = 2 * time.Second
			}
			execution, err := bash.RunForeground(context.Background(), tc.command, Options{Timeout: timeout})
			if err != nil {
				t.Fatal(err)
			}
			info, _ := execution.Session()
			if tc.expectStatus != 0 && info.ExitStatus() != tc.expectStatus {
				t.Fatalf("abandoned command status = %d, want %d", info.ExitStatus(), tc.expectStatus)
			}
			if tc.expectStatus == 0 && info.ExitStatus() == 0 {
				t.Fatalf("expected non-zero status on timed-out command substitution")
			}
			select {
			case <-stopped:
			default:
				t.Fatal("result preceded command cleanup")
			}
		})
	}
}

func TestInterpreterPreservesExplicitlyAwaitedCommands(t *testing.T) {
	requirePOSIXShell(t)
	registry, _ := loadTestRegistry(t, commandBatch(coretool.Command{Name: "finish", Run: func(context.Context, *coretool.Execution) (any, error) { return nil, nil }}))
	bash := NewBashTool(t.TempDir(), 5, nil)
	defer bash.Close()
	bash.SetCommandRegistry(registry)
	execution, err := bash.RunForeground(context.Background(), "finish & wait", Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	info, _ := execution.Session()
	if info.ExitStatus() != 0 {
		t.Fatalf("awaited command status = %d", info.ExitStatus())
	}
}
