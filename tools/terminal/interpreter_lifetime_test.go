package terminal

import (
	"context"
	"testing"
	"time"

	coretool "github.com/chainreactors/cyber/core/tool"
)

func TestInterpreterDrainsAbandonedCommandsBeforeResult(t *testing.T) {
	for _, command := range []string{"linger & barrier", "value=$(linger & barrier); printf done"} {
		t.Run(command, func(t *testing.T) {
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
			execution, err := bash.RunForeground(context.Background(), command, Options{Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			info, _ := execution.Session()
			if info.ExitStatus() != 125 {
				t.Fatalf("abandoned command status = %d", info.ExitStatus())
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
	registry, _ := loadTestRegistry(t, commandBatch(coretool.Command{Name: "finish", Run: func(context.Context, *coretool.Execution) (any, error) { return nil, nil }}))
	bash := NewBashTool(t.TempDir(), 5, nil)
	defer bash.Close()
	bash.SetCommandRegistry(registry)
	execution, err := bash.RunForeground(context.Background(), "finish & wait", Options{Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	info, _ := execution.Session()
	if info.ExitStatus() != 0 {
		t.Fatalf("awaited command status = %d", info.ExitStatus())
	}
}
