package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-rod/rod"
)

// TestStartRejectsCookieStringWithoutSID pins the fail-closed launch rule:
// a request carrying a cookie string without SID must be refused by Start
// with ErrGoogleCookiesExpired — the bot must never start the session and
// silently join as a guest. The string carries no expiry (9router form),
// so "expired" is enforced where the string is rendered from the jar,
// not here; Start only proves the string can sign in at all.
func TestStartRejectsCookieStringWithoutSID(t *testing.T) {
	mgr := NewManager(
		BrowserConfig{PerSession: true},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)
	// No SID at all: same refusal as an expired jar used to get.
	_, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:      "https://meet.google.com/abc-defg-hij",
		MediaLink:     "https://example.com/a.mp4",
		GoogleCookies: "HSID=TEST-HSID; NID=TEST-NID",
	})
	if !errors.Is(err, ErrGoogleCookiesExpired) {
		t.Fatalf("a cookie string without SID must fail with ErrGoogleCookiesExpired, got %v", err)
	}

	// Garbage that does not parse as a cookie string at all (a tab means
	// this is a Netscape file, not a header string): same refusal.
	_, err = mgr.Start(context.Background(), StartRequest{
		MeetLink:      "https://meet.google.com/abc-defg-hij",
		MediaLink:     "https://example.com/a.mp4",
		GoogleCookies: "SID\tTEST-SID",
	})
	if !errors.Is(err, ErrGoogleCookiesExpired) {
		t.Fatalf("an unparseable cookie string must fail with ErrGoogleCookiesExpired, got %v", err)
	}
}

// TestStartWithProfileDirIgnoresPersistentProfile pins that the retired
// profile_dir can never rescue — or change — a launch any more: a string
// without SID fails even with a profile dir configured, and a valid
// string starts on a throwaway temp profile (hasPersistentProfile is
// always false now).
func TestStartWithProfileDirIgnoresPersistentProfile(t *testing.T) {
	mgr := NewManager(
		BrowserConfig{PerSession: true, ProfileDir: t.TempDir()},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)
	_, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:      "https://meet.google.com/abc-defg-hij",
		MediaLink:     "https://example.com/a.mp4",
		Owner:         "5094837833",
		GoogleCookies: "HSID=TEST-HSID",
	})
	if !errors.Is(err, ErrGoogleCookiesExpired) {
		t.Fatalf("a cookie string without SID must fail with ErrGoogleCookiesExpired even with a profile dir configured, got %v", err)
	}

	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		return nil, func() {}, nil
	}
	s, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:      "https://meet.google.com/abc-defg-hij",
		MediaLink:     "https://example.com/a.mp4",
		Owner:         "5094837833",
		GoogleCookies: "SID=TEST-SID; HSID=TEST-HSID",
	})
	if err != nil {
		t.Fatalf("a valid cookie string must start: %v", err)
	}
	if s.hasPersistentProfile() {
		t.Fatal("hasPersistentProfile must be false: persistent profiles are retired")
	}
}

// TestStartWithoutCookiesUsesTempProfile pins the no-jar launch path: a
// launch with no cookie string starts on a throwaway temp profile, not
// on any persistent directory.
func TestStartWithoutCookiesUsesTempProfile(t *testing.T) {
	mgr := NewManager(
		BrowserConfig{PerSession: true, ProfileDir: t.TempDir()},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)
	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		return nil, func() {}, nil
	}
	s, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:  "https://meet.google.com/abc-defg-hij",
		MediaLink: "https://example.com/a.mp4",
		Owner:     "5094837833",
	})
	if err != nil {
		t.Fatalf("a launch without a cookie string must start: %v", err)
	}
	if s.hasPersistentProfile() {
		t.Fatal("a launch without cookies must not ride a persistent profile")
	}
}

// TestStartKeepsValidCookieStringCanonicalised: a valid cookie string
// starts, and the session stores its canonical form — the session set
// in canonical order, non-session cookies dropped.
func TestStartKeepsValidCookieStringCanonicalised(t *testing.T) {
	mgr := NewManager(
		BrowserConfig{PerSession: true},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)
	// The session goroutine will try to launch a browser; give it a fake
	// launcher so Start's synchronous validation is what the test measures
	// and the background run dies quietly instead of launching Chromium.
	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		return nil, func() {}, nil
	}
	s, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:      "https://meet.google.com/abc-defg-hij",
		MediaLink:     "https://example.com/a.mp4",
		Owner:         "5094837833",
		GoogleCookies: "NID=TEST-NID; HSID=TEST-HSID; SID=TEST-SID",
	})
	if err != nil {
		t.Fatalf("valid SID must start: %v", err)
	}
	if s == nil {
		t.Fatal("expected a session")
	}
	if s.owner != "5094837833" {
		t.Fatalf("session owner = %q, want the Telegram user id", s.owner)
	}
	if s.googleCookies != "SID=TEST-SID; HSID=TEST-HSID" {
		t.Fatalf("session cookies = %q, want the canonical session set", s.googleCookies)
	}
	if s.hasPersistentProfile() {
		// No ProfileDir configured in this manager: the temp profile applies.
		t.Fatal("hasPersistentProfile must be false without a configured profile_dir")
	}
	if !strings.Contains(s.googleCookies, "SID=TEST-SID") {
		t.Fatalf("session cookies must carry SID, got %q", s.googleCookies)
	}
}
