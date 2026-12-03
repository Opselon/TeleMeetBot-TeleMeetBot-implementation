package engine

import (
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

// TestCookieExpired pins the Chrome session-cookie rule the sign-in
// checks depend on: Chrome reports a session cookie (no expiry
// attribute) as Expires == -1, NOT 0 — "no expiry" is Expires <= 0,
// and only a positive expiry in the past is expired. The old
// `Expires != 0` check read every session cookie as expired
// (1969-12-31). All values here are fake test values.
func TestCookieExpired(t *testing.T) {
	now := time.Now()
	cookie := func(exp int64) *proto.NetworkCookie {
		return &proto.NetworkCookie{Name: "SID", Domain: ".google.com", Expires: proto.TimeSinceEpoch(exp)}
	}
	cases := []struct {
		name string
		c    *proto.NetworkCookie
		want bool
	}{
		{"session cookie reported as -1 is not expired", cookie(-1), false},
		{"zero expiry is not expired", cookie(0), false},
		{"future expiry is not expired", cookie(now.Add(time.Hour).Unix()), false},
		{"past expiry is expired", cookie(now.Add(-time.Hour).Unix()), true},
		{"nil cookie is not expired", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cookieExpired(tc.c, now); got != tc.want {
				t.Fatalf("cookieExpired = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestClassifyGoogleAccountPage pins the post-seed verification's
// verdicts on the live page shapes the 2026-12-03 probe recorded: a
// signed-in myaccount dashboard names the account, the account
// chooser and the signed-out marketing page are both signed out (a
// remembered "Signed out" tile is not a sign-in), and anything else is
// unknown, never a verdict.
func TestClassifyGoogleAccountPage(t *testing.T) {
	cases := []struct {
		name       string
		url        string
		body       string
		wantStatus string
		wantEmail  string
		wantName   string
	}{
		{
			name:       "signed-in myaccount dashboard",
			url:        "https://myaccount.google.com/",
			body:       "Google Account\nMehrad InanLu\nmehradinanlu@gmail.com\nWelcome to your Google Account",
			wantStatus: "signed-in",
			wantEmail:  "mehradinanlu@gmail.com",
			wantName:   "Mehrad InanLu",
		},
		{
			name:       "account chooser is signed out",
			url:        "https://accounts.google.com/v3/signin/accountchooser?flowName=GlifWebSignIn",
			body:       "Choose an account\nMehrad InanLu\nmehradinanlu@gmail.com\nSigned out\nUse another account",
			wantStatus: "signed-out",
		},
		{
			name:       "signed-out marketing page is signed out",
			url:        "https://www.google.com/account/about/?hl=en-US",
			body:       "Sign in to your Google Account, and get the most out of all the Google services you use.",
			wantStatus: "signed-out",
		},
		{
			name:       "myaccount without an identity is unknown",
			url:        "https://myaccount.google.com/",
			body:       "Loading…",
			wantStatus: "unknown",
		},
		{
			name:       "unexpected redirect is unknown",
			url:        "https://consent.google.com/",
			body:       "Before you continue to Google",
			wantStatus: "unknown",
		},
		{
			name:       "unparseable url is unknown",
			url:        "://not a url",
			body:       "",
			wantStatus: "unknown",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, email, name := classifyGoogleAccountPage(tc.url, tc.body)
			if status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", status, tc.wantStatus)
			}
			if email != tc.wantEmail {
				t.Fatalf("email = %q, want %q", email, tc.wantEmail)
			}
			if name != tc.wantName {
				t.Fatalf("name = %q, want %q", name, tc.wantName)
			}
		})
	}
}

// TestSigninDialogAction pins the dialog choice: every session joins
// signed in on the owner's persistent profile, so the bot always
// offers the stored identity ("Sign in with Google") — never a guest
// click. There is no guest branch any more.
func TestSigninDialogAction(t *testing.T) {
	s := &Session{ID: "s-test", log: dummyLogger{}}
	if got := s.signinDialogAction(); got != "signin-google" {
		t.Fatalf("dialog action = %q, want %q", got, "signin-google")
	}
}
