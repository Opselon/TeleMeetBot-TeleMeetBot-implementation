package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"path/filepath"

	"github.com/go-rod/rod/lib/proto"
)

func addProfileCookie(name, domain string, expires int64) *proto.NetworkCookie {
	return &proto.NetworkCookie{Name: name, Domain: domain, Value: "fake-value-for-test", Expires: proto.TimeSinceEpoch(expires)}
}

func TestAddProfileCookiesSignedIn(t *testing.T) {
	future := time.Now().Add(time.Hour).Unix()
	past := time.Now().Add(-time.Hour).Unix()
	cases := []struct {
		name    string
		cookies []*proto.NetworkCookie
		want    bool
	}{
		{"sid plus hsid", []*proto.NetworkCookie{
			addProfileCookie("SID", ".google.com", future),
			addProfileCookie("HSID", ".google.com", future),
		}, true},
		{"sid alone is not enough", []*proto.NetworkCookie{
			addProfileCookie("SID", ".google.com", future),
		}, false},
		{"corroborator alone is not enough", []*proto.NetworkCookie{
			addProfileCookie("HSID", ".google.com", future),
		}, false},
		{"expired sid", []*proto.NetworkCookie{
			addProfileCookie("SID", ".google.com", past),
			addProfileCookie("HSID", ".google.com", future),
		}, false},
		{"session cookie without expiry counts", []*proto.NetworkCookie{
			addProfileCookie("SID", ".google.com", 0),
			addProfileCookie("SSID", ".google.com", 0),
		}, true},
		{"session cookies reported as -1 by Chrome count", []*proto.NetworkCookie{
			addProfileCookie("SID", ".google.com", -1),
			addProfileCookie("SSID", ".google.com", -1),
		}, true},
		{"non-google domain ignored", []*proto.NetworkCookie{
			addProfileCookie("SID", ".evil.example", future),
			addProfileCookie("HSID", ".google.com", future),
		}, false},
		{"empty", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := addProfileCookiesSignedIn(tc.cookies, time.Now()); got != tc.want {
				t.Fatalf("addProfileCookiesSignedIn = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAddProfileKeys(t *testing.T) {
	for _, name := range []string{"Enter", "Tab", "Backspace", "Escape", "ArrowDown", "ArrowUp", "ArrowLeft", "ArrowRight"} {
		if _, ok := addProfileKeys[name]; !ok {
			t.Fatalf("key %q missing from addProfileKeys", name)
		}
	}
	if _, ok := addProfileKeys["F5"]; ok {
		t.Fatal("F5 must not be forwardable")
	}
	if _, ok := addProfileKeys["a"]; ok {
		t.Fatal("plain letters must not be forwardable as keys (they go through TypeText)")
	}
}

func TestAddProfileSessionClosedMethodsFail(t *testing.T) {
	s := &AddProfileSession{closed: true}
	if _, err := s.Screenshot(); err == nil {
		t.Fatal("Screenshot on a closed session must fail")
	}
	if err := s.Click(10, 10); err == nil {
		t.Fatal("Click on a closed session must fail")
	}
	if err := s.TypeText("secret"); err == nil {
		t.Fatal("TypeText on a closed session must fail")
	}
	if err := s.PressKey("Enter"); err == nil {
		t.Fatal("PressKey on a closed session must fail")
	}
	if _, err := s.CheckSignedIn(); err == nil {
		t.Fatal("CheckSignedIn on a closed session must fail")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close must be a no-op, got %v", err)
	}
}

func TestAddProfileTypeTextLimits(t *testing.T) {
	// No live page here: the closed check fires first. This pins the
	// contract that empty/over-long input is always an error, never a
	// silent no-op; the length bound itself is enforced before any
	// browser call in TypeText.
	s := &AddProfileSession{}
	if err := s.TypeText(strings.Repeat("x", addProfileMaxTypeLen+1)); err == nil {
		t.Fatal("over-long TypeText must fail")
	}
	if err := s.TypeText(""); err == nil {
		t.Fatal("empty TypeText must fail")
	}
}

func TestAddProfileStartRefusesWhenLaunchFails(t *testing.T) {
	mgr := NewManager(BrowserConfig{PerSession: true}, MediaOptions{}, MeetOptions{}, nil)
	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		return nil, nil, errors.New("no chromium here")
	}
	_, err := mgr.StartAddProfile(context.Background(), "5094837833")
	if err == nil {
		t.Fatal("StartAddProfile must fail when the browser cannot launch")
	}
	if !errors.Is(err, ErrAddProfileNoProfile) {
		t.Fatalf("err = %v, want it to wrap ErrAddProfileNoProfile", err)
	}
}

func TestAddProfileStartRefusesEmptyOwner(t *testing.T) {
	mgr := NewManager(BrowserConfig{PerSession: true}, MediaOptions{}, MeetOptions{}, nil)
	if _, err := mgr.StartAddProfile(context.Background(), ""); err == nil {
		t.Fatal("StartAddProfile must fail with an empty owner")
	}
}

// TestAddProfileStartUsesPersistentProfile pins the sign-in browser:
// it launches ON the owner's persistent profile
// (<ProfileDir>/<owner>/, keepUserData), so the sign-in the user
// performs IS the profile — nothing is exported, and the profile is
// kept when the browser closes.
func TestAddProfileStartUsesPersistentProfile(t *testing.T) {
	root := t.TempDir()
	mgr := NewManager(
		BrowserConfig{PerSession: true, ProfileDir: root},
		MediaOptions{},
		MeetOptions{GuestName: "T"},
		dummyLogger{},
	)
	var got launchOptions
	mgr.launchFn = func(opts launchOptions) (*rod.Browser, func(), error) {
		got = opts
		return nil, nil, errors.New("no chromium here")
	}
	_, err := mgr.StartAddProfile(context.Background(), "5094837833")
	if !errors.Is(err, ErrAddProfileNoProfile) {
		t.Fatalf("err = %v, want it to wrap ErrAddProfileNoProfile", err)
	}
	want := filepath.Join(root, "5094837833")
	if got.userData != want {
		t.Fatalf("add-profile launch userData = %q, want the persistent profile %q", got.userData, want)
	}
	if !got.keepUserData {
		t.Fatal("add-profile launch must mark the profile kept (keepUserData)")
	}
	// The failed launch must release the profile lock: a retry for the
	// same owner must not report the profile busy.
	if !mgr.registerAddProfile("5094837833") {
		t.Fatal("a failed StartAddProfile must release the profile lock")
	}
	mgr.unregisterAddProfile("5094837833")
}
