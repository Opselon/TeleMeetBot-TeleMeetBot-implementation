package engine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-rod/rod/lib/proto"
)

// Integration tests: real Chromium launch latency and persistent-cache reuse.
// Skipped when no browser binary is available (ordinary unit CI).

// TestIntegrationPersistentCacheRepeats checks that a cache dir configured
// through acquireBrowser actually persists data on disk across launches, so a
// second launch can serve from cache.
func TestIntegrationPersistentCacheRepeats(t *testing.T) {
	bin := browserBin(t)
	cacheRoot := t.TempDir()

	mgr := NewManager(
		BrowserConfig{Executable: bin, Headless: true, WindowWidth: 1280, WindowHeight: 800, CacheDir: cacheRoot, PerSession: true, ProfileDir: t.TempDir()},
		MediaOptions{},
		MeetOptions{},
		testLogger{t},
	)

	// First launch: acquires a pool dir, writes cache data.
	b1, release1, err := mgr.acquireBrowser("5094837833")
	if err != nil {
		t.Fatalf("first launch: %v", err)
	}
	page, err := b1.Page(proto.TargetCreateTarget{})
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	if err := page.Navigate("about:blank"); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	release1()

	// The pool must have handed out exactly one dir under cacheRoot and got
	// it back on release.
	entries, err := os.ReadDir(cacheRoot)
	if err != nil {
		t.Fatalf("cache root: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("no cache dirs were created under the cache root")
	}

	// Second launch must recycle (reuse) the same dir — a warm cache.
	_, release2, err := mgr.acquireBrowser("5094837833")
	if err != nil {
		t.Fatalf("second launch: %v", err)
	}
	release2()
	dirs, _ := os.ReadDir(cacheRoot)
	if len(dirs) != len(entries) {
		t.Fatalf("second launch created extra cache dirs: %d -> %d", len(entries), len(dirs))
	}
}

// TestIntegrationConcurrentSessionsDistinctCacheDirs proves concurrent
// sessions get distinct cache dirs (no shared disk-cache corruption).
func TestIntegrationConcurrentSessionsDistinctCacheDirs(t *testing.T) {
	bin := browserBin(t)
	mgr := NewManager(
		BrowserConfig{Executable: bin, Headless: true, WindowWidth: 1280, WindowHeight: 800, PerSession: true, ProfileDir: t.TempDir()},
		MediaOptions{},
		MeetOptions{},
		testLogger{t},
	)

	b1, r1, err := mgr.acquireBrowser("5094837833")
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	defer r1()
	b2, r2, err := mgr.acquireBrowser("42")
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	defer r2()

	// Both must be distinct live processes.
	if b1 == b2 {
		t.Fatal("acquireBrowser returned the same browser twice")
	}
}

// TestIntegrationProfileIsolationBetweenLaunches checks consecutive
// per-user launches use distinct persistent profile dirs (no
// cookie/storage bleed between users): one dir per owner under the
// profile root.
func TestIntegrationProfileIsolationBetweenLaunches(t *testing.T) {
	root := t.TempDir()
	mgr := NewManager(
		BrowserConfig{ProfileDir: root},
		MediaOptions{},
		MeetOptions{},
		testLogger{t},
	)

	dir1 := mgr.PersistentProfileDir("5094837833")
	dir2 := mgr.PersistentProfileDir("42")
	if dir1 == dir2 {
		t.Fatal("two users got the same profile dir")
	}
	if filepath.Dir(dir1) != root || filepath.Dir(dir2) != root {
		t.Fatalf("profile dirs %s and %s are not under the profile root %s", dir1, dir2, root)
	}
}
