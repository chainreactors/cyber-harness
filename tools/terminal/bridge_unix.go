//go:build !windows

package terminal

import (
	"os"
	"path/filepath"
	"strings"
)

func persistentShimBase(_ string, exePath string) string {
	if isEphemeralTestBinary(exePath) {
		return filepath.Join(os.TempDir(), "cyber-test-shims")
	}
	return filepath.Join(userCacheOrTemp(), "cyber", "shims")
}

func linkShim(exePath, dir, name string) error {
	target := filepath.Join(dir, name)
	if existing, err := os.Readlink(target); err == nil && existing == exePath {
		return nil
	}
	_ = os.Remove(target)
	return os.Symlink(exePath, target)
}

func isShimInvocation(binDir string) (string, bool) {
	if len(os.Args) == 0 || os.Args[0] == "" {
		return "", false
	}
	arg0 := os.Args[0]
	cleanBinDir := filepath.Clean(binDir)
	if strings.ContainsRune(arg0, filepath.Separator) {
		absArg0, err := filepath.Abs(arg0)
		if err != nil {
			return "", false
		}
		if filepath.Clean(filepath.Dir(absArg0)) != cleanBinDir {
			return "", false
		}
		return filepath.Base(absArg0), true
	}
	// Bare argv[0] resolved via PATH: verify a shim link with this exact name
	// exists in our binDir and does not match the real host executable name.
	name := filepath.Base(arg0)
	if !validBridgeCommandName(name) {
		return "", false
	}
	if _, err := os.Lstat(filepath.Join(cleanBinDir, name)); err != nil {
		return "", false
	}
	return name, true
}
