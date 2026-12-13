//go:build windows

package terminal

import (
	"os"
	"path/filepath"
	"strings"
)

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

func sameVolume(a, b string) bool {
	va := filepath.VolumeName(a)
	vb := filepath.VolumeName(b)
	return va != "" && strings.EqualFold(va, vb)
}

func linkShim(exePath, dir, name string) error {
	target := filepath.Join(dir, name+".exe")
	if sameHardlink(exePath, target) {
		return nil
	}
	_ = os.Remove(target)
	if err := os.Link(exePath, target); err == nil {
		return nil
	}
	return os.Symlink(exePath, target)
}

func sameHardlink(src, dst string) bool {
	si, err := os.Stat(src)
	if err != nil {
		return false
	}
	di, err := os.Stat(dst)
	if err != nil {
		return false
	}
	return os.SameFile(si, di)
}

func isShimInvocation(binDir string) (string, bool) {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return "", false
	}
	if !strings.EqualFold(filepath.Clean(filepath.Dir(exe)), filepath.Clean(binDir)) {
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
