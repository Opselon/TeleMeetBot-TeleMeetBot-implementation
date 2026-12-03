package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// TestStartRejectsExpiredGoogleCookies pins the fail-closed launch rule:
// a request carrying stored Google cookies whose SID is expired (or
// missing) must be refused by Start with ErrGoogleCookiesExpired — the
// bot must never start the session and silently join as a guest.
func TestStartRejectsExpiredGoogleCookies(t *testing.T) {
	mgr := NewManager(
		BrowserConfig{PerSession: true},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)
	expired := []*proto.NetworkCookieParam{
		{Name: "SID", Value: "TEST-SID", Domain: ".google.com", Path: "/", Expires: proto.TimeSinceEpoch(float64(time.Now().Add(-time.Hour).Unix()))},
		{Name: "HSID", Value: "TEST-HSID", Domain: ".google.com", Path: "/", Expires: proto.TimeSinceEpoch(float64(time.Now().Add(time.Hour).Unix()))},
	}
	_, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:      "https://meet.google.com/abc-defg-hij",
		MediaLink:     "https://example.com/a.mp4",
		GoogleCookies: expired,
	})
	if !errors.Is(err, ErrGoogleCookiesExpired) {
		t.Fatalf("expired SID must fail with ErrGoogleCookiesExpired, got %v", err)
	}

	// No SID at all: same refusal.
	_, err = mgr.Start(context.Background(), StartRequest{
		MeetLink:  "https://meet.google.com/abc-defg-hij",
		MediaLink: "https://example.com/a.mp4",
		GoogleCookies: []*proto.NetworkCookieParam{
			{Name: "HSID", Value: "TEST-HSID", Domain: ".google.com", Path: "/"},
		},
	})
	if !errors.Is(err, ErrGoogleCookiesExpired) {
		t.Fatalf("missing SID must fail with ErrGoogleCookiesExpired, got %v", err)
	}
}

// TestStartKeepsValidGoogleCookiesAndDropsExpiredOnes: a jar with a live
// SID starts, and expired non-required cookies are dropped before the
// session stores them.
func TestStartKeepsValidGoogleCookiesAndDropsExpiredOnes(t *testing.T) {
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
	now := time.Now()
	s, err := mgr.Start(context.Background(), StartRequest{
		MeetLink:  "https://meet.google.com/abc-defg-hij",
		MediaLink: "https://example.com/a.mp4",
		Owner:     "5094837833",
		GoogleCookies: []*proto.NetworkCookieParam{
			{Name: "SID", Value: "TEST-SID", Domain: ".google.com", Path: "/", Expires: proto.TimeSinceEpoch(float64(now.Add(time.Hour).Unix()))},
			{Name: "NID", Value: "TEST-NID", Domain: ".google.com", Path: "/", Expires: proto.TimeSinceEpoch(float64(now.Add(-time.Hour).Unix()))},
		},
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
	if len(s.googleCookies) != 1 || s.googleCookies[0].Name != "SID" {
		t.Fatalf("session cookies = %+v, want only the unexpired SID", s.googleCookies)
	}
	if s.hasPersistentProfile() {
		// No ProfileDir configured in this manager: the temp profile applies.
		t.Fatal("hasPersistentProfile must be false without a configured profile_dir")
	}
}
