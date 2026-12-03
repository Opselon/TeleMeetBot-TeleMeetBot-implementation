package engine

import (
	"path/filepath"
	"testing"

	"github.com/go-rod/rod"
)

// TestAcquireBrowserUsesPersistentProfile pins the one launch path:
// with browser.profile_dir configured, every launch — per-session or
// shared-configured, any owner — gets that owner's persistent profile
// (<ProfileDir>/<owner>/, keepUserData). The sign-in lives in the
// profile directory, so nothing about it may be thrown away at close.
// (The old test pinned the opposite — a throwaway temp profile per
// launch with cookie-string injection. That architecture is gone:
// cookie replay into a fresh profile does not hold a Google session,
// live-proved 2026-12-03.)
func TestAcquireBrowserUsesPersistentProfile(t *testing.T) {
	root := t.TempDir()
	for _, perSession := range []bool{true, false} {
		var gotUserData string
		var gotKeep bool
		mgr := NewManager(
			BrowserConfig{PerSession: perSession, ProfileDir: root},
			MediaOptions{},
			MeetOptions{GuestName: "T"},
			dummyLogger{},
		)
		mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
			gotUserData, gotKeep = opts.userData, opts.keepUserData
			return nil, func() {}, nil
		}
		for _, owner := range []string{"5094837833", "42"} {
			if _, release, err := mgr.acquireBrowser(owner); err != nil {
				t.Fatalf("acquireBrowser(perSession=%v, owner=%q): %v", perSession, owner, err)
			} else {
				release()
			}
			want := filepath.Join(root, owner)
			if gotUserData != want {
				t.Fatalf("perSession=%v owner=%q: launch userData = %q, want the persistent profile %q", perSession, owner, gotUserData, want)
			}
			if !gotKeep {
				t.Fatalf("perSession=%v owner=%q: the persistent profile must be kept on close (keepUserData)", perSession, owner)
			}
		}
	}
}

// TestCleanProfileOwnerSanitises pins the boundary sanitiser: only
// [a-z0-9-_] survives, so an owner tag can never become a path.
func TestCleanProfileOwnerSanitises(t *testing.T) {
	mgr := NewManager(BrowserConfig{}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	for _, in := range []string{
		"5094837833",
		"5094837833 ",
		"../etc/passwd",
		"aCme.USER-1_x",
		"",
	} {
		got := mgr.cleanProfileOwner(in)
		for _, r := range got {
			if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' && r != '_' {
				t.Fatalf("cleanProfileOwner(%q) = %q: only [a-z0-9-_] may survive", in, got)
			}
		}
	}
	if got := mgr.cleanProfileOwner("5094837833"); got != "5094837833" {
		t.Fatalf("an already-clean owner must round-trip, got %q", got)
	}
	// Dots collapse to underscores too: the owner is a directory NAME, never a
	// path, and "acme.user" would otherwise be a hidden directory.
	if got := mgr.cleanProfileOwner("aCme.USER-1_x"); got != "acme_user-1_x" {
		t.Fatalf("upper case must be folded and punctuation collapsed, got %q", got)
	}
	if got := mgr.cleanProfileOwner("../etc/passwd"); got != "___etc_passwd" {
		t.Fatalf("a hostile owner must collapse into a single safe directory name, got %q", got)
	}
}
