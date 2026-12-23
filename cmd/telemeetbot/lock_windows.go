//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// acquireInstanceLock on Windows uses an exclusive-create lock file: a
// second process with the same data directory fails to start instead of
// competing for the same bot token. A stale file after a crash must be
// removed manually; the error says so.
func acquireInstanceLock(dataDir string) (func(), error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("instance lock dir: %w", err)
	}
	path := filepath.Join(dataDir, "telemeetbot.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("another TeleMeetBot instance may already be running with data dir %s (lock %s exists; delete it only if no instance is running)", dataDir, path)
	}
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	_ = f.Close()
	return func() { _ = os.Remove(path) }, nil
}
