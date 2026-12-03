package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-rod/rod"
)

// TestPersistentProfileDirIsolatedPerUser pins the trust boundary of the
// persistent Chromium profile: two users must resolve to two different
// directories, a hostile owner string must never escape the root, and an
// empty root or owner must keep the historical throwaway profile.
func TestPersistentProfileDirIsolatedPerUser(t *testing.T) {
	root := t.TempDir()

	a, ok := persistentProfileDir(root, "5094837833")
	if !ok {
		t.Fatal("a configured root and owner must resolve")
	}
	b, ok := persistentProfileDir(root, "6922171628")
	if !ok {
		t.Fatal("a second owner must resolve")
	}
	if a == b {
		t.Fatalf("two users share one profile directory: %q", a)
	}
	if dir, _ := os.Stat(a); dir == nil || !dir.IsDir() {
		t.Fatalf("the profile directory must be created 0700: %s", a)
	}

	// A hostile owner cannot escape the root through path traversal or case
	// tricks: everything outside [a-z0-9-_] collapses to an underscore.
	if got, ok := persistentProfileDir(root, "../../../etc/passwd"); !ok || !filepath.HasPrefix(got, root+string(os.PathSeparator)) {
		t.Fatalf("a traversal-shaped owner escaped the root: %q (ok=%v)", got, ok)
	}
	if got := persistentProfileOf(t, root, "UPPER-CASE"); filepath.Clean(got) != filepath.Clean(filepath.Join(root, "upper-case")) {
		t.Fatalf("an upper-case owner must be lower-cased, got %q", got)
	}

	// Empty root or owner = the historical throwaway profile, so the flag is
	// strictly opt-in.
	if _, ok := persistentProfileDir("", "5094837833"); ok {
		t.Fatal("an empty root must keep the throwaway profile")
	}
	if _, ok := persistentProfileDir(root, ""); ok {
		t.Fatal("an empty owner must keep the throwaway profile")
	}
}

func persistentProfileOf(t *testing.T, root, owner string) string {
	t.Helper()
	dir, ok := persistentProfileDir(root, owner)
	if !ok {
		t.Fatalf("owner %q must resolve", owner)
	}
	return dir
}

// TestApplyPersistentProfileUsesOwnerKey pins the launch wiring: with
// browser.profile_dir configured, the launch's user-data-dir must be the
// owner's directory; without an owner it must stay on the temp profile.
func TestApplyPersistentProfileUsesOwnerKey(t *testing.T) {
	root := t.TempDir()
	mgr := NewManager(
		BrowserConfig{PerSession: true, ProfileDir: root},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)

	opts := launchOptions{browser: mgr.browserCfg}
	mgr.applyPersistentProfile(&opts, "5094837833")
	want := filepath.Join(root, "5094837833")
	if opts.userData != want {
		t.Fatalf("launch userData = %q, want the owner profile %q", opts.userData, want)
	}

	// No owner and the temp profile must survive untouched.
	opts2 := launchOptions{browser: mgr.browserCfg, userData: "/tmp/profile-x"}
	mgr.applyPersistentProfile(&opts2, "")
	if opts2.userData != "/tmp/profile-x" {
		t.Fatalf("persistent profile must not overwrite an explicit profile when no owner is set, got %q", opts2.userData)
	}

	// A shared browser (per_session=false) never takes a persistent
	// profile: one Chromium process would serve every user from the
	// first owner's directory.
	mgrShared := NewManager(
		BrowserConfig{PerSession: false, ProfileDir: root},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)
	opts3 := launchOptions{browser: mgrShared.browserCfg}
	mgrShared.applyPersistentProfile(&opts3, "5094837833")
	if opts3.userData != "" {
		t.Fatalf("shared browser must not take a persistent profile, got %q", opts3.userData)
	}
}

// TestApplyPersistentProfileMarksProfileKept pins the fix for the deleted
// profile: a persistent profile must be KEPT on close, or the sign-in it
// holds dies with the session and the "persistent profile" is a fresh empty
// directory at every launch. Only a throwaway temp profile is deleted.
func TestApplyPersistentProfileMarksProfileKept(t *testing.T) {
	root := t.TempDir()
	mgr := NewManager(
		BrowserConfig{PerSession: true, ProfileDir: root},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)

	opts := launchOptions{browser: mgr.browserCfg}
	mgr.applyPersistentProfile(&opts, "5094837833")
	if opts.userData != filepath.Join(root, "5094837833") {
		t.Fatalf("launch userData = %q, want the owner profile", opts.userData)
	}
	if !opts.keepUserData {
		t.Fatal("a persistent profile must be marked keepUserData, or launchBrowser deletes it on close")
	}

	// No owner: the throwaway temp profile must still be deleted on close.
	opts2 := launchOptions{browser: mgr.browserCfg, userData: "/tmp/profile-x"}
	mgr.applyPersistentProfile(&opts2, "")
	if opts2.keepUserData {
		t.Fatal("a temp profile must not be marked keepUserData")
	}

	// A shared browser never takes a persistent profile, so it never keeps
	// one either.
	mgrShared := NewManager(
		BrowserConfig{PerSession: false, ProfileDir: root},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)
	opts3 := launchOptions{browser: mgrShared.browserCfg}
	mgrShared.applyPersistentProfile(&opts3, "5094837833")
	if opts3.userData != "" || opts3.keepUserData {
		t.Fatalf("shared browser must not take (or keep) a persistent profile, got userData=%q keep=%v", opts3.userData, opts3.keepUserData)
	}
}

// TestAcquireBrowserKeepsPersistentProfile pins the flag through the
// launch: acquireBrowser must hand launchBrowser a persistent profile
// marked keep, and a temp profile unmarked.
func TestAcquireBrowserKeepsPersistentProfile(t *testing.T) {
	root := t.TempDir()
	var gotKeep bool
	var gotUserData string
	mgr := NewManager(
		BrowserConfig{PerSession: true, ProfileDir: root},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)
	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		gotKeep, gotUserData = opts.keepUserData, opts.userData
		return nil, func() {}, nil
	}

	if _, release, err := mgr.acquireBrowser("5094837833"); err != nil {
		t.Fatalf("acquireBrowser: %v", err)
	} else {
		release()
	}
	if gotUserData != filepath.Join(root, "5094837833") || !gotKeep {
		t.Fatalf("owner launch userData=%q keep=%v, want the owner profile kept", gotUserData, gotKeep)
	}

	if _, release, err := mgr.acquireBrowser(""); err != nil {
		t.Fatalf("acquireBrowser (no owner): %v", err)
	} else {
		release()
	}
	if gotKeep {
		t.Fatalf("no-owner launch must use a deletable temp profile, got userData=%q keep=%v", gotUserData, gotKeep)
	}
}
func TestAcquireBrowserKeepsPersistentProfileInPerSessionMode(t *testing.T) {
	root := t.TempDir()
	var gotUserData string
	mgr := NewManager(
		BrowserConfig{PerSession: true, ProfileDir: root},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)
	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		gotUserData = opts.userData
		return nil, func() {}, nil
	}

	if _, release, err := mgr.acquireBrowser("5094837833"); err != nil {
		t.Fatalf("acquireBrowser: %v", err)
	} else {
		release()
	}
	if want := filepath.Join(root, "5094837833"); gotUserData != want {
		t.Fatalf("per-session launch userData = %q, want the owner profile %q", gotUserData, want)
	}

	// No owner: the historical throwaway temp profile.
	if _, release, err := mgr.acquireBrowser(""); err != nil {
		t.Fatalf("acquireBrowser (no owner): %v", err)
	} else {
		release()
	}
	if gotUserData == filepath.Join(root, "5094837833") || !strings.Contains(gotUserData, "profile-") {
		t.Fatalf("no-owner launch must use a temp profile, got %q", gotUserData)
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
