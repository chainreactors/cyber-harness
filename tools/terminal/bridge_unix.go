//go:build !windows

package terminal

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func shimFileName(name string) string { return name }

func isBrokenPipeErr(err error) bool {
	return errors.Is(err, syscall.EPIPE)
}

// watchStdoutPipeClose monitors FD 1 when it is a write-only pipe (e.g. bash
// process substitution <(cmd) or a shell pipeline) and invokes onClose once if
// the downstream reader closes the pipe before the host command writes again.
func watchStdoutPipeClose(onClose func()) func() {
	const stdoutFD = 1
	var st syscall.Stat_t
	if err := syscall.Fstat(stdoutFD, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		return func() {}
	}
	flags, err := unix.FcntlInt(uintptr(stdoutFD), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_WRONLY {
		return func() {}
	}
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer wakeR.Close()
		fds := []unix.PollFd{
			{Fd: int32(stdoutFD), Events: stdoutPipeClosePollEvents},
			{Fd: int32(wakeR.Fd()), Events: unix.POLLIN},
		}
		for {
			fds[0].Revents = 0
			fds[1].Revents = 0
			_, perr := unix.Poll(fds, -1)
			if errors.Is(perr, syscall.EINTR) {
				continue
			}
			if perr != nil || fds[1].Revents != 0 {
				return
			}
			if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
				if onClose != nil {
					onClose()
				}
				return
			}
			if fds[0].Revents != 0 {
				return
			}
		}
	}()
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			_ = wakeW.Close()
			<-done
		})
	}
}

func listenBridge() (net.Listener, string, func(), error) {
	sockDir := bridgeSocketDir()
	if err := ensureSecureDir(sockDir); err == nil {
		sockPath := filepath.Join(sockDir, "b-"+randomHex(8)+".sock")
		if len(sockPath) < 100 {
			if ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"}); err == nil {
				_ = os.Chmod(sockPath, 0o600)
				pruneStaleSockets(sockDir, filepath.Base(sockPath))
				return ln, "unix:" + sockPath, func() { _ = os.Remove(sockPath) }, nil
			}
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", nil, err
	}
	return ln, ln.Addr().String(), func() {}, nil
}

func pruneStaleSockets(sockDir, keepBase string) {
	entries, err := os.ReadDir(sockDir)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		name := entry.Name()
		if name == keepBase || !strings.HasPrefix(name, "b-") || !strings.HasSuffix(name, ".sock") {
			continue
		}
		info, err := entry.Info()
		if err != nil || now.Sub(info.ModTime()) < staleShimDirMinAge {
			continue
		}
		full := filepath.Join(sockDir, name)
		c, derr := net.DialTimeout("unix", full, 50*time.Millisecond)
		if derr == nil {
			_ = c.Close()
			continue
		}
		if errors.Is(derr, syscall.ECONNREFUSED) || errors.Is(derr, os.ErrNotExist) {
			_ = os.Remove(full)
		}
	}
}

func bridgeSocketDir() string {
	uid := os.Getuid()
	dir := filepath.Join(os.TempDir(), fmt.Sprintf("cb-%d", uid))
	if len(dir)+24 < 100 {
		return dir
	}
	return filepath.Join("/tmp", fmt.Sprintf("cb-%d", uid))
}

func dialBridge(addr string) (net.Conn, error) {
	if sockPath, ok := strings.CutPrefix(addr, "unix:"); ok {
		if sockPath == "" || !filepath.IsAbs(sockPath) {
			return nil, fmt.Errorf("invalid unix bridge socket path")
		}
		info, err := os.Lstat(sockPath)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("bridge path is not a unix socket")
		}
		if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
			return nil, fmt.Errorf("bridge socket owned by unexpected uid")
		}
		return net.DialUnix("unix", nil, &net.UnixAddr{Name: sockPath, Net: "unix"})
	}
	return dialBridgeLoopback(addr)
}

func persistentShimBase(_ string, exePath string) string {
	uid := os.Getuid()
	if isEphemeralTestBinary(exePath) {
		return filepath.Join(os.TempDir(), fmt.Sprintf("cyber-test-shims-%d", uid))
	}
	if cache, err := os.UserCacheDir(); err == nil && cache != "" {
		return filepath.Join(cache, "cyber", "shims")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("cyber-shims-%d", uid))
}

func ensureShimBase(workDir, exePath string) (string, error) {
	base := persistentShimBase(workDir, exePath)
	if err := ensureSecureDir(base); err == nil {
		return base, nil
	}
	return os.MkdirTemp("", fmt.Sprintf("cyber-shims-%d-", os.Getuid()))
}

func ensureSecureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("shim path %q is not a directory", dir)
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("shim dir %q owned by unexpected uid %d", dir, stat.Uid)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func linkShim(exePath, dir, name string) error {
	target := filepath.Join(dir, name)
	if existing, err := os.Readlink(target); err == nil && existing == exePath {
		return nil
	}
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%d.%s.tmp", name, os.Getpid(), randomHex(4)))
	if err := os.Symlink(exePath, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		if existing, rerr := os.Readlink(target); rerr == nil && existing == exePath {
			return nil
		}
		return err
	}
	return nil
}

func pruneShimDirs(base, keepKey string) {
	pruneOldDirs(base, keepKey, isDanglingShimDir)
}

func isDanglingShimDir(dir string) bool {
	dirInfo, err := os.Stat(dir)
	if err != nil || time.Since(dirInfo.ModTime()) < time.Minute {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		full := filepath.Join(dir, entry.Name())
		linfo, lerr := os.Lstat(full)
		if lerr != nil || linfo.Mode()&os.ModeSymlink == 0 {
			continue
		}
		_, serr := os.Stat(full)
		if serr == nil {
			return false
		}
		return errors.Is(serr, os.ErrNotExist)
	}
	return false
}

func isShimInvocation(binDir string) (string, bool) {
	if len(os.Args) == 0 || os.Args[0] == "" {
		return "", false
	}
	arg0 := os.Args[0]
	if strings.ContainsRune(arg0, filepath.Separator) {
		absArg0, err := filepath.Abs(arg0)
		if err != nil {
			return "", false
		}
		if !sameFilePath(filepath.Dir(absArg0), binDir) {
			return "", false
		}
		name := filepath.Base(absArg0)
		if !validBridgeCommandName(name) {
			return "", false
		}
		return name, true
	}
	// On macOS/BSD os.Executable preserves the invoked symlink path inside binDir.
	exe, exeErr := os.Executable()
	if exeErr == nil && exe != "" && sameFilePath(filepath.Dir(exe), binDir) {
		name := filepath.Base(exe)
		if validBridgeCommandName(name) {
			return name, true
		}
	}
	// Bare argv[0] resolved via PATH: verify a shim link with this exact name
	// exists in binDir, targets this executable, and does not match the host binary name.
	name := filepath.Base(arg0)
	if !validBridgeCommandName(name) {
		return "", false
	}
	shimPath := filepath.Join(binDir, name)
	if _, err := os.Lstat(shimPath); err != nil {
		return "", false
	}
	if exeErr == nil && exe != "" {
		if !sameFilePath(shimPath, exe) {
			return "", false
		}
		// On Linux /proc/self/exe resolves symlinks to the target binary, so bare
		// argv[0] cannot distinguish a shim link inside binDir from another PATH
		// symlink pointing to the same executable. Always verify PATH resolves
		// arg0 through binDir.
		resolved, err := exec.LookPath(arg0)
		if err != nil && !errors.Is(err, exec.ErrDot) {
			return "", false
		}
		if !sameFilePath(filepath.Dir(resolved), binDir) {
			return "", false
		}
	}
	return name, true
}
