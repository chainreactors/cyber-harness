//go:build !windows

package toolargs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestLocalFIFOHonorsContextDeadlines(t *testing.T) {
	dir := t.TempDir()

	// 1. Connected FIFO input honors ctx deadline when writer stalls.
	inFIFO := filepath.Join(dir, "in.fifo")
	if err := syscall.Mkfifo(inFIFO, 0o600); err != nil {
		t.Fatalf("mkfifo(in): %v", err)
	}
	releaseWriter := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		f, err := os.OpenFile(inFIFO, os.O_WRONLY, 0)
		if err != nil {
			return
		}
		<-releaseWriter
		_ = f.Close()
	}()
	inCtx, inCancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer inCancel()
	_, err := ReadInputBytes(inCtx, inFIFO, nil)
	close(releaseWriter)
	<-writerDone
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ReadInputBytes(stalled FIFO) err = %v, want context.DeadlineExceeded", err)
	}

	// 2. Connected FIFO output honors ctx deadline when reader stops draining.
	outFIFO := filepath.Join(dir, "out.fifo")
	if err := syscall.Mkfifo(outFIFO, 0o600); err != nil {
		t.Fatalf("mkfifo(out): %v", err)
	}
	releaseReader := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		f, err := os.OpenFile(outFIFO, os.O_RDONLY, 0)
		if err != nil {
			return
		}
		<-releaseReader
		_ = f.Close()
	}()
	outCtx, outCancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer outCancel()
	w, err := OpenOutput(outCtx, outFIFO, false, nil, nil)
	if err != nil {
		close(releaseReader)
		<-readerDone
		t.Fatalf("OpenOutput(FIFO): %v", err)
	}
	chunk := make([]byte, 64<<10)
	var writeErr error
	for i := 0; i < 64; i++ {
		if _, writeErr = w.Write(chunk); writeErr != nil {
			break
		}
	}
	_ = w.Close()
	close(releaseReader)
	<-readerDone
	if !errors.Is(writeErr, context.DeadlineExceeded) {
		t.Fatalf("OpenOutput(stalled FIFO) write err = %v, want context.DeadlineExceeded", writeErr)
	}
}
