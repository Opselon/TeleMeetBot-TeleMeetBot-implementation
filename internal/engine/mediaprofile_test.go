package engine

import (
	"strings"
	"testing"

	"github.com/go-rod/rod"
)

// TestAcquireBrowserAlwaysUsesTempProfile pins the retired persistent
// profile: with browser.profile_dir configured, with an owner, per-session
// or shared — every launch gets a throwaway temp profile (userData under
// the temp tree, keepUserData false). The cookie string is injected fresh
// per session; nothing about the sign-in lives in a profile directory.
// The old tests pinned the opposite (per-owner directories under the
// profile root); that design is what made every re-add a no-op — the
// sign-in browser read the stale seeded cookies back from the shared
// profile and exported them as a fresh sign-in.
func TestAcquireBrowserAlwaysUsesTempProfile(t *testing.T) {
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
		for _, owner := range []string{"5094837833", ""} {
			if _, release, err := mgr.acquireBrowser(owner); err != nil {
				t.Fatalf("acquireBrowser(perSession=%v, owner=%q): %v", perSession, owner, err)
			} else {
				release()
			}
			if gotKeep {
				t.Fatalf("perSession=%v owner=%q: a temp profile must not be marked keepUserData", perSession, owner)
			}
			if perSession {
				if gotUserData == "" || !strings.Contains(gotUserData, "profile-") {
					t.Fatalf("perSession=%v owner=%q: launch userData = %q, want a throwaway temp profile", perSession, owner, gotUserData)
				}
				if strings.HasPrefix(gotUserData, root) {
					t.Fatalf("perSession=%v owner=%q: launch userData = %q, must not be under the retired profile dir", perSession, owner, gotUserData)
				}
			} else {
				// Shared mode never sets a user-data-dir at all (rod
				// uses its own temp dir): the point is that no owner
				// directory is ever selected.
				if gotUserData != "" {
					t.Fatalf("perSession=%v owner=%q: shared launch userData = %q, want empty (no profile dir)", perSession, owner, gotUserData)
				}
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
}
