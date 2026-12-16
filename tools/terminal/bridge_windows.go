//go:build windows

package terminal

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

var errFDPassingUnsupported = errors.New("fd passing requires unix domain socket")

func shimFileName(name string) string { return name + ".exe" }

func isBrokenPipeErr(err error) bool {
	return errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
		errors.Is(err, windows.ERROR_NO_DATA)
}

func watchStdoutPipeClose(func()) func() { return func() {} }

func listenBridge() (net.Listener, string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", nil, err
	}
	return ln, ln.Addr().String(), func() {}, nil
}

func dialBridge(addr string) (net.Conn, error) {
	return dialBridgeLoopback(addr)
}

func supportsFDPassing(net.Conn) bool                             { return false }
func collectShimFDs([]string) ([]int, []fdPatch)                  { return nil, nil }
func sendShimFDs(net.Conn, []int) error                           { return errFDPassingUnsupported }
func recvShimFDs(net.Conn, int) ([]int, error)                    { return nil, errFDPassingUnsupported }
func applyFDPatches(args []string, _ []fdPatch, _ []int) []string { return args }
func closeFDs([]int)                                              {}

func userCacheOrTemp() string {
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return dir
	}
	return os.TempDir()
}

func persistentShimBase(workDir, exePath string) string {
	if isEphemeralTestBinary(exePath) {
		if tmp := os.TempDir(); sameVolume(tmp, exePath) {
			return filepath.Join(tmp, "cyber-test-shims")
		}
	}
	if cache := userCacheOrTemp(); sameVolume(cache, exePath) {
		return filepath.Join(cache, "cyber", "shims")
	}
	if workDir != "" && sameVolume(workDir, exePath) {
		return filepath.Join(workDir, ".cyber", "shims")
	}
	return filepath.Join(filepath.Dir(exePath), ".cyber-shims")
}

func ensureShimBase(workDir, exePath string) (string, error) {
	base := persistentShimBase(workDir, exePath)
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	return base, nil
}

func ensureSecureDir(dir string) error {
	return os.MkdirAll(dir, 0o700)
}

func sameVolume(a, b string) bool {
	va := filepath.VolumeName(a)
	vb := filepath.VolumeName(b)
	return va != "" && strings.EqualFold(va, vb)
}

func linkShim(exePath, dir, name string) error {
	target := filepath.Join(dir, name+".exe")
	if sameFilePath(exePath, target) {
		return nil
	}
	if err := os.Link(exePath, target); err == nil {
		return nil
	} else if errors.Is(err, os.ErrExist) && sameFilePath(exePath, target) {
		return nil
	}
	// Replace stale link atomically via temp hardlink + MoveFileEx.
	tmp := filepath.Join(dir, fmt.Sprintf(".%s.%d.%s.tmp", name, os.Getpid(), randomHex(4)))
	if err := os.Link(exePath, tmp); err == nil {
		if moveErr := moveReplaceWindows(tmp, target); moveErr == nil {
			return nil
		}
		_ = os.Remove(tmp)
		if sameFilePath(exePath, target) {
			return nil
		}
	}
	if err := os.Symlink(exePath, tmp); err == nil {
		if moveErr := moveReplaceWindows(tmp, target); moveErr == nil {
			return nil
		}
		_ = os.Remove(tmp)
		if sameFilePath(exePath, target) {
			return nil
		}
	}
	_ = os.Remove(target)
	if err := os.Link(exePath, target); err == nil {
		return nil
	}
	return os.Symlink(exePath, target)
}

func moveReplaceWindows(src, dst string) error {
	srcPtr, err := windows.UTF16PtrFromString(src)
	if err != nil {
		return err
	}
	dstPtr, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(srcPtr, dstPtr, windows.MOVEFILE_REPLACE_EXISTING)
}

func pruneShimDirs(base, keepKey string) {
	var removeIf func(string) bool
	if strings.EqualFold(filepath.Base(base), "cyber-test-shims") {
		removeIf = isOrphanTestShimDir
	}
	pruneOldDirs(base, keepKey, removeIf)
}

// isOrphanTestShimDir detects ephemeral test shim directories whose original
// *.test.exe binary has already been deleted (dangling symlinks, or hardlinks
// whose total link count no longer exceeds the entries inside dir).
func isOrphanTestShimDir(dir string) bool {
	dirInfo, err := os.Stat(dir)
	if err != nil || time.Since(dirInfo.ModTime()) < time.Minute {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return false
	}
	var firstHardlink string
	hardlinkCount := uint32(0)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".exe") {
			continue
		}
		full := filepath.Join(dir, name)
		linfo, lerr := os.Lstat(full)
		if lerr != nil {
			continue
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			// Symlink shim: orphan iff its target binary no longer exists.
			_, serr := os.Stat(full)
			return errors.Is(serr, os.ErrNotExist)
		}
		hardlinkCount++
		if firstHardlink == "" {
			firstHardlink = full
		}
	}
	if hardlinkCount == 0 {
		return false
	}
	pathPtr, err := windows.UTF16PtrFromString(firstHardlink)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(
		pathPtr,
		0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return false
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return false
	}
	return fi.NumberOfLinks <= hardlinkCount
}

func isShimInvocation(binDir string) (string, bool) {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return "", false
	}
	if !sameFilePath(filepath.Dir(exe), binDir) {
		return "", false
	}
	base := filepath.Base(exe)
	if len(base) > 4 && strings.EqualFold(base[len(base)-4:], ".exe") {
		base = base[:len(base)-4]
	}
	if !validBridgeCommandName(base) {
		return "", false
	}
	return base, true
}
