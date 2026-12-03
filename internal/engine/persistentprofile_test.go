package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod"
)

// The persistent-profile contract, replacing the retired cookie-string /
// temp-profile tests: one Chromium profile dir per user under
// <ProfileDir>/<owner>/, sessions and the sign-in browser launch on it,
// Chromium's own lock is enforced in-process in both directions, and a
// session without a profile fails fast instead of joining as a guest.

// TestPersistentProfileDirResolution pins the directory layout:
// <ProfileDir>/<sanitised-owner>/, per user, never shared. Empty when
// profiles are disabled or the owner is empty.
func TestPersistentProfileDirResolution(t *testing.T) {
	root := t.TempDir()
	mgr := NewManager(BrowserConfig{ProfileDir: root}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	if got := mgr.PersistentProfileDir("5094837833"); got != filepath.Join(root, "5094837833") {
		t.Fatalf("profile dir = %q, want %q", got, filepath.Join(root, "5094837833"))
	}
	if got := mgr.PersistentProfileDir("5094837833"); got == mgr.PersistentProfileDir("42") {
		t.Fatal("two users must get different profile dirs")
	}
	if got := mgr.PersistentProfileDir(""); got != "" {
		t.Fatalf("empty owner must resolve to no dir, got %q", got)
	}
	if got := mgr.PersistentProfileDir("../etc/passwd"); strings.Contains(got, "..") || filepath.Dir(got) != root {
		t.Fatalf("hostile owner must stay inside the profile root, got %q", got)
	}
	disabled := NewManager(BrowserConfig{ProfileDir: ""}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	if got := disabled.PersistentProfileDir("5094837833"); got != "" {
		t.Fatalf("disabled profiles must resolve to no dir, got %q", got)
	}
}

// TestHasPersistentProfile is the "has this user ever signed in" probe
// the bot runs before Start: false until the directory exists, true
// once the sign-in browser (or a session launch) created it.
func TestHasPersistentProfile(t *testing.T) {
	root := t.TempDir()
	mgr := NewManager(BrowserConfig{ProfileDir: root}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	if mgr.HasPersistentProfile("5094837833") {
		t.Fatal("no profile dir yet: HasPersistentProfile must be false")
	}
	if err := os.MkdirAll(mgr.PersistentProfileDir("5094837833"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !mgr.HasPersistentProfile("5094837833") {
		t.Fatal("profile dir exists: HasPersistentProfile must be true")
	}
	if mgr.HasPersistentProfile("42") {
		t.Fatal("another user must not inherit the profile")
	}
}

// TestAcquireBrowserWithoutProfileFailsFast: no owner (or profiles
// disabled) means no launch at all — never a temp profile, never a
// guest browser.
func TestAcquireBrowserWithoutProfileFailsFast(t *testing.T) {
	mgr := NewManager(BrowserConfig{ProfileDir: t.TempDir()}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		t.Fatal("launch must not run without a profile")
		return nil, nil, nil
	}
	if _, _, err := mgr.acquireBrowser(""); !errors.Is(err, ErrNoGoogleProfile) {
		t.Fatalf("err = %v, want ErrNoGoogleProfile", err)
	}
	disabled := NewManager(BrowserConfig{}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	if _, _, err := disabled.acquireBrowser("5094837833"); !errors.Is(err, ErrNoGoogleProfile) {
		t.Fatalf("err = %v, want ErrNoGoogleProfile", err)
	}
}

// TestStartRejectsSecondSessionForSameOwner pins the profile lock in
// the session direction: while one session runs for a user, a second
// Start for the same user is refused with ErrProfileInUse — Chromium
// could not open the profile twice. A different user is unaffected.
func TestStartRejectsSecondSessionForSameOwner(t *testing.T) {
	mgr := NewManager(BrowserConfig{ProfileDir: t.TempDir()}, MediaOptions{}, MeetOptions{GuestName: "T"}, dummyLogger{})
	mgr.SetMaxSessions(10)
	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		return nil, func() {}, nil
	}
	// One live session for the owner, inserted directly (no browser).
	s1 := &Session{ID: "s-active-1", MeetURL: "https://meet.google.com/aaa-bbbb-ccc", MediaURL: "https://example.com/a.mp4", state: StateJoining, created: time.Now(), owner: "5094837833", mgr: mgr, log: dummyLogger{}}
	s1.ctx, s1.cancel = context.WithCancel(context.Background())
	s1.done = make(chan struct{})
	mgr.mu.Lock()
	mgr.sessions[s1.ID] = s1
	mgr.mu.Unlock()

	_, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:  "https://meet.google.com/xxx-yyyy-zzz",
		MediaLink: "https://example.com/b.mp4",
		Owner:     "5094837833",
	})
	if !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("second session for the same owner: err = %v, want ErrProfileInUse", err)
	}

	// A different user on a different meeting starts fine.
	s2, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:  "https://meet.google.com/xxx-yyyy-zzz",
		MediaLink: "https://example.com/b.mp4",
		Owner:     "42",
	})
	if err != nil {
		t.Fatalf("a different user must start: %v", err)
	}
	t.Cleanup(s2.Stop)

	// Once the first session ends, the same owner can start again.
	mgr.mu.Lock()
	s1.state = StateCompleted
	mgr.mu.Unlock()
	if _, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:  "https://meet.google.com/ppp-qqqq-rrr",
		MediaLink: "https://example.com/c.mp4",
		Owner:     "5094837833",
	}); err != nil {
		t.Fatalf("after the first session ended, the owner must start again: %v", err)
	}
}

// TestStartRejectsWhileAddProfileActive pins the mirror rule: a live
// sign-in browser holds the profile, so Start refuses until it closes.
func TestStartRejectsWhileAddProfileActive(t *testing.T) {
	mgr := NewManager(BrowserConfig{ProfileDir: t.TempDir()}, MediaOptions{}, MeetOptions{GuestName: "T"}, dummyLogger{})
	mgr.SetMaxSessions(10)
	if !mgr.registerAddProfile("5094837833") {
		t.Fatal("first registration must succeed")
	}
	defer mgr.unregisterAddProfile("5094837833")
	_, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:  "https://meet.google.com/abc-defg-hij",
		MediaLink: "https://example.com/a.mp4",
		Owner:     "5094837833",
	})
	if !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("err = %v, want ErrProfileInUse", err)
	}
	// A different user is unaffected by the lock.
	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		return nil, func() {}, nil
	}
	if _, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:  "https://meet.google.com/abc-defg-hij",
		MediaLink: "https://example.com/a.mp4",
		Owner:     "42",
	}); err != nil {
		t.Fatalf("a different user must start while the lock is held: %v", err)
	}
}

// TestAddProfileLockIsExclusive: the registry itself admits one live
// sign-in browser per owner and releases on unregister.
func TestAddProfileLockIsExclusive(t *testing.T) {
	mgr := NewManager(BrowserConfig{}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	if !mgr.registerAddProfile("5094837833") {
		t.Fatal("first claim must succeed")
	}
	if mgr.registerAddProfile("5094837833") {
		t.Fatal("second claim for the same owner must fail")
	}
	if !mgr.registerAddProfile("42") {
		t.Fatal("a different owner must claim independently")
	}
	mgr.unregisterAddProfile("5094837833")
	if !mgr.registerAddProfile("5094837833") {
		t.Fatal("after unregister the owner must claim again")
	}
	mgr.unregisterAddProfile("5094837833")
	mgr.unregisterAddProfile("42")
}

// TestRemovePersistentProfile wipes the dir, refuses while it is in
// use, and reports a missing profile honestly.
func TestRemovePersistentProfile(t *testing.T) {
	root := t.TempDir()
	mgr := NewManager(BrowserConfig{ProfileDir: root}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	if err := mgr.RemovePersistentProfile("5094837833"); !errors.Is(err, ErrNoGoogleProfile) {
		t.Fatalf("nothing stored: err = %v, want ErrNoGoogleProfile", err)
	}
	dir := mgr.PersistentProfileDir("5094837833")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Preferences"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A live sign-in browser holds the profile: refuse.
	if !mgr.registerAddProfile("5094837833") {
		t.Fatal("claim must succeed")
	}
	if err := mgr.RemovePersistentProfile("5094837833"); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("locked profile: err = %v, want ErrProfileInUse", err)
	}
	mgr.unregisterAddProfile("5094837833")
	// A running session holds the profile: refuse.
	s1 := &Session{ID: "s-active-1", MeetURL: "https://meet.google.com/aaa-bbbb-ccc", MediaURL: "https://example.com/a.mp4", state: StateJoining, created: time.Now(), owner: "5094837833", mgr: mgr, log: dummyLogger{}}
	s1.ctx, s1.cancel = context.WithCancel(context.Background())
	s1.done = make(chan struct{})
	mgr.mu.Lock()
	mgr.sessions[s1.ID] = s1
	mgr.mu.Unlock()
	if err := mgr.RemovePersistentProfile("5094837833"); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("running session: err = %v, want ErrProfileInUse", err)
	}
	mgr.mu.Lock()
	s1.state = StateCompleted
	mgr.mu.Unlock()
	// Free now: the dir is wiped.
	if err := mgr.RemovePersistentProfile("5094837833"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("profile dir must be gone, stat = %v", err)
	}
	if mgr.HasPersistentProfile("5094837833") {
		t.Fatal("HasPersistentProfile must be false after removal")
	}
}

// TestSessionWithoutProfileFailsFast: a session started without any
// persistent profile (no ProfileDir configured) ends in error naming
// ErrNoGoogleProfile instead of launching Chromium or joining as a
// guest. Start itself still returns the session — the failure is the
// run()'s terminal state, which the bot card renders.
func TestSessionWithoutProfileFailsFast(t *testing.T) {
	mgr := NewManager(BrowserConfig{}, MediaOptions{}, MeetOptions{GuestName: "T"}, dummyLogger{})
	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		t.Fatal("Chromium must not launch without a profile")
		return nil, nil, nil
	}
	s, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:  "https://meet.google.com/abc-defg-hij",
		MediaLink: "https://example.com/a.mp4",
		Owner:     "5094837833",
	})
	if err != nil {
		t.Fatalf("Start must accept the request (the failure is the run's terminal state): %v", err)
	}
	t.Cleanup(s.Stop)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := s.Snapshot()
		if IsTerminalState(st.State) {
			if st.State != StateError {
				t.Fatalf("terminal state = %q, want error", st.State)
			}
			if !strings.Contains(st.Error, "no Google profile") {
				t.Fatalf("terminal error = %q, want it to name the missing Google profile", st.Error)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("session without a profile never reached a terminal state")
}

// TestHasPersistentProfileRoundTrip pins hasPersistentProfile, the
// session-level gate: owner + ProfileDir configured means the session
// launches on the profile; either missing means no profile at all.
func TestHasPersistentProfileRoundTrip(t *testing.T) {
	mgr := NewManager(BrowserConfig{ProfileDir: t.TempDir()}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	owned := &Session{mgr: mgr, owner: "5094837833"}
	if !owned.hasPersistentProfile() {
		t.Fatal("owner + ProfileDir must mean a persistent profile")
	}
	ownerless := &Session{mgr: mgr}
	if ownerless.hasPersistentProfile() {
		t.Fatal("no owner must mean no profile")
	}
	disabled := NewManager(BrowserConfig{}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	off := &Session{mgr: disabled, owner: "5094837833"}
	if off.hasPersistentProfile() {
		t.Fatal("profiles disabled must mean no profile")
	}
}
