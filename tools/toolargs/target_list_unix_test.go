//go:build !windows

package toolargs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestSymlinkAndRelativePathFDAllowlistEnforcement(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	dir := t.TempDir()
	fdNum := int(r.Fd())
	fdLink := filepath.Join(dir, "fd_leak")
	if err := os.Symlink(fmt.Sprintf("/dev/fd/%d", fdNum), fdLink); err != nil {
		t.Fatal(err)
	}
	fdDirLink := filepath.Join(dir, "fd_dir")
	if err := os.Symlink("/dev/fd", fdDirLink); err != nil {
		t.Fatal(err)
	}
	stdinLink := filepath.Join(dir, "stdin_link")
	if err := os.Symlink("/dev/stdin", stdinLink); err != nil {
		t.Fatal(err)
	}
	stdoutLink := filepath.Join(dir, "stdout_link")
	if err := os.Symlink("/dev/stdout", stdoutLink); err != nil {
		t.Fatal(err)
	}

	guarded := WithAllowedFDs(t.Context(), nil)
	var outBuf, errBuf bytes.Buffer

	// Direct symlinks, symlinked /dev/fd dir, and subpath traversal through /dev/fd/N must all be blocked when FD is unforwarded.
	for _, p := range []string{
		fdLink,
		filepath.Join(fdDirLink, fmt.Sprintf("%d", fdNum)),
		fmt.Sprintf("/dev/fd/%d/subfile", fdNum),
		fmt.Sprintf("/proc/self/fd/%d/subfile", fdNum),
	} {
		if !IsStreamInputPath(p, false) {
			t.Fatalf("IsStreamInputPath(%q) = false, want true", p)
		}
		if _, err := OpenInput(guarded, p, nil); !errors.Is(err, errUnforwardedFD) {
			t.Fatalf("OpenInput(%q) err = %v, want errUnforwardedFD", p, err)
		}
		if _, err := OpenOutput(guarded, p, false, &outBuf, &errBuf); !errors.Is(err, errUnforwardedFD) {
			t.Fatalf("OpenOutput(%q) err = %v, want errUnforwardedFD", p, err)
		}
		if err := ValidateNonStreamPath(guarded, p); !errors.Is(err, errUnforwardedFD) {
			t.Fatalf("ValidateNonStreamPath(%q) err = %v, want errUnforwardedFD", p, err)
		}
		if err := ValidateOutputPath(guarded, p); !errors.Is(err, errUnforwardedFD) {
			t.Fatalf("ValidateOutputPath(%q) err = %v, want errUnforwardedFD", p, err)
		}
	}

	// Relative traversal to /dev/fd/N must also be blocked even without ResolvePath.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relFD, err := filepath.Rel(cwd, fmt.Sprintf("/dev/fd/%d", fdNum))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenInput(guarded, relFD, nil); !errors.Is(err, errUnforwardedFD) {
		t.Fatalf("OpenInput(%q) err = %v, want errUnforwardedFD", relFD, err)
	}
	if err := ValidateNonStreamPath(guarded, relFD); !errors.Is(err, errUnforwardedFD) {
		t.Fatalf("ValidateNonStreamPath(%q) err = %v, want errUnforwardedFD", relFD, err)
	}

	// Symlink to /dev/stdin routes to virtual stdin (and is rejected for output).
	got, err := ReadInputBytes(guarded, stdinLink, strings.NewReader("virtual-stdin"))
	if err != nil || string(got) != "virtual-stdin" {
		t.Fatalf("ReadInputBytes(stdinLink) = %q err=%v", got, err)
	}
	if err := ValidateOutputPath(guarded, stdinLink); err == nil {
		t.Fatal("ValidateOutputPath allowed symlink to /dev/stdin")
	}

	// Symlink to /dev/stdout routes to virtual stdout (and is rejected for input).
	ow, err := OpenOutput(guarded, stdoutLink, false, &outBuf, &errBuf)
	if err != nil {
		t.Fatalf("OpenOutput(stdoutLink): %v", err)
	}
	if _, err := io.WriteString(ow, "virtual-stdout"); err != nil {
		t.Fatal(err)
	}
	_ = ow.Close()
	if outBuf.String() != "virtual-stdout" {
		t.Fatalf("stdoutLink wrote %q, want virtual-stdout", outBuf.String())
	}
	if _, err := OpenInput(guarded, stdoutLink, nil); err == nil {
		t.Fatal("OpenInput allowed symlink to /dev/stdout")
	}
}

func TestOpenInputAndOutputFIFOIsCancelable(t *testing.T) {
	dir := t.TempDir()
	inFIFO := filepath.Join(dir, "in.fifo")
	if err := syscall.Mkfifo(inFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	outFIFO := filepath.Join(dir, "out.fifo")
	if err := syscall.Mkfifo(outFIFO, 0o600); err != nil {
		t.Fatal(err)
	}

	if !IsStreamInputPath(inFIFO, false) {
		t.Fatal("IsStreamInputPath(FIFO) = false, want true")
	}
	if err := ValidateNonStreamPath(t.Context(), inFIFO); err == nil {
		t.Fatal("ValidateNonStreamPath allowed FIFO")
	}
	if err := ValidateOutputPath(t.Context(), outFIFO); err != nil {
		t.Fatalf("ValidateOutputPath rejected FIFO: %v", err)
	}

	// 1. Writerless FIFO input times out cleanly via ctx instead of blocking in open(2).
	t.Run("input_timeout_without_writer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancel()
		started := time.Now()
		_, err := ReadInputBytes(ctx, inFIFO, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ReadInputBytes(writerless FIFO) err = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("timeout took %s", elapsed)
		}
	})

	// 2. Late writer on FIFO delivers full data.
	t.Run("input_late_writer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		go func() {
			time.Sleep(40 * time.Millisecond)
			f, err := os.OpenFile(inFIFO, os.O_WRONLY, 0)
			if err != nil {
				return
			}
			_, _ = f.WriteString("fifo-payload\n")
			_ = f.Close()
		}()
		got, err := ReadInputBytes(ctx, inFIFO, nil)
		if err != nil || string(got) != "fifo-payload\n" {
			t.Fatalf("ReadInputBytes(FIFO) = %q err=%v", got, err)
		}
	})

	// 3. Readerless FIFO output times out cleanly via ctx instead of blocking in open(2).
	t.Run("output_timeout_without_reader", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancel()
		started := time.Now()
		_, err := OpenOutput(ctx, outFIFO, false, io.Discard, io.Discard)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("OpenOutput(readerless FIFO) err = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("timeout took %s", elapsed)
		}
	})

	// 4. Late reader on FIFO receives written bytes.
	t.Run("output_late_reader", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		readCh := make(chan string, 1)
		go func() {
			time.Sleep(40 * time.Millisecond)
			f, err := os.Open(outFIFO)
			if err != nil {
				readCh <- "ERR:" + err.Error()
				return
			}
			data, _ := io.ReadAll(f)
			_ = f.Close()
			readCh <- string(data)
		}()
		w, err := OpenOutput(ctx, outFIFO, false, io.Discard, io.Discard)
		if err != nil {
			t.Fatalf("OpenOutput(FIFO): %v", err)
		}
		if _, err := io.WriteString(w, "out-fifo-data"); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if got := <-readCh; got != "out-fifo-data" {
			t.Fatalf("FIFO reader got %q, want out-fifo-data", got)
		}
	})

	// 5. Fast empty writer (opens and immediately closes with 0 bytes) returns clean EOF.
	t.Run("input_empty_writer_eof", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		go func() {
			time.Sleep(40 * time.Millisecond)
			f, err := os.OpenFile(inFIFO, os.O_WRONLY, 0)
			if err != nil {
				return
			}
			_ = f.Close()
		}()
		got, err := ReadInputBytes(ctx, inFIFO, nil)
		if err != nil || len(got) != 0 {
			t.Fatalf("ReadInputBytes(empty writer FIFO) = %q err=%v", got, err)
		}
	})

	// 6. Writer writes data, pauses, then closes — must observe EOF immediately (macOS XNU kqueue bug).
	t.Run("input_data_pause_close_eof", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		go func() {
			f, err := os.OpenFile(inFIFO, os.O_WRONLY, 0)
			if err != nil {
				return
			}
			_, _ = f.WriteString("chunk1\n")
			time.Sleep(80 * time.Millisecond)
			_ = f.Close()
		}()
		got, err := ReadInputBytes(ctx, inFIFO, nil)
		if err != nil || string(got) != "chunk1\n" {
			t.Fatalf("ReadInputBytes(pause-close FIFO) = %q err=%v", got, err)
		}
	})

	// 7. Stalled FIFO reader respects SetWriteDeadline on full pipe buffer.
	t.Run("output_write_deadline_on_stalled_reader", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		rDone := make(chan struct{})
		rReady := make(chan *os.File, 1)
		go func() {
			f, err := os.Open(outFIFO)
			if err != nil {
				rReady <- nil
				return
			}
			rReady <- f
			<-rDone
			_ = f.Close()
		}()
		w, err := OpenOutput(ctx, outFIFO, false, io.Discard, io.Discard)
		if err != nil {
			close(rDone)
			t.Fatalf("OpenOutput(FIFO): %v", err)
		}
		defer w.Close()
		defer close(rDone)
		rf := <-rReady
		if rf == nil {
			t.Fatal("failed to open FIFO reader")
		}
		wd, ok := w.(interface{ SetWriteDeadline(time.Time) error })
		if !ok {
			t.Fatal("FIFO output writer does not implement SetWriteDeadline")
		}
		_ = wd.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		started := time.Now()
		_, werr := w.Write(bytes.Repeat([]byte("A"), 2<<20))
		if !errors.Is(werr, os.ErrDeadlineExceeded) {
			t.Fatalf("stalled FIFO Write err = %v, want os.ErrDeadlineExceeded", werr)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("SetWriteDeadline took %s", elapsed)
		}
	})
}
