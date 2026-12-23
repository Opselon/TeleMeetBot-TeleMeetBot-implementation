//go:build unix

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// acquireInstanceLock takes an exclusive flock on <dataDir>/telemeetbot.lock
// so two bot processes on the same data directory (the duplicate-instance
// incident: repeated menus, AUTH_KEY_DUPLICATED) cannot both poll. The
// lock is released by the kernel when the process exits, so a crash never
// leaves a stale lock behind. The returned func releases it explicitly.
func acquireInstanceLock(dataDir string) (func(), error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("instance lock dir: %w", err)
	}
	path := filepath.Join(dataDir, "telemeetbot.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("instance lock open: %w", err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another TeleMeetBot instance is already running with data dir %s (lock %s): stop it first", dataDir, path)
	}
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	return func() {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}, nil
}
