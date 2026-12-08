package tool

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"testing"
)

func TestExternalCommandRunnerOwnsResolvedArgv(t *testing.T) {
	path, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh unavailable")
	}
	want := errors.New("host-contained failure")
	called := false
	ctx := ContextWithExternalCommandRunner(context.Background(), func(ctx context.Context, cmd *exec.Cmd) error {
		called = true
		if cmd.Path != path || !reflect.DeepEqual(cmd.Args[1:], []string{"-c", "printf '%s' 'a b; c'"}) {
			t.Fatalf("argv changed: %q", cmd.Args)
		}
		return want
	})
	_, err = RunCommand(ctx, nil, []string{"sh", "-c", "printf '%s' 'a b; c'"}, &Execution{})
	if !called || !errors.Is(err, want) {
		t.Fatalf("host boundary called=%v, error=%v", called, err)
	}
}

func TestExternalCommandRunnerDoesNotAdmitCanceledCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctx = ContextWithExternalCommandRunner(ctx, func(context.Context, *exec.Cmd) error {
		t.Fatal("canceled process was admitted")
		return nil
	})
	_, err := RunCommand(ctx, nil, []string{"sh"}, &Execution{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
}
