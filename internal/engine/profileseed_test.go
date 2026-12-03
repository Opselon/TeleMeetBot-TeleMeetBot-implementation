package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

// TestSeededSessionMissing pins the "is this browser context signed in"
// check the seed verification reads back after every injection: SID plus
// one corroborating session cookie, unexpired, on a google.com domain.
// All cookie values here are clearly fake test values — nothing is a real
// credential.
func TestSeededSessionMissing(t *testing.T) {
	now := time.Now()
	live := proto.TimeSinceEpoch(float64(now.Add(time.Hour).Unix()))
	dead := proto.TimeSinceEpoch(float64(now.Add(-time.Hour).Unix()))
	cookie := func(name, domain string, exp proto.TimeSinceEpoch) *proto.NetworkCookie {
		return &proto.NetworkCookie{Name: name, Value: "TEST-" + name, Domain: domain, Expires: exp}
	}
	cases := []struct {
		name    string
		cookies []*proto.NetworkCookie
		want    []string // missing names; empty = signed in
	}{
		{"SID plus HSID, live", []*proto.NetworkCookie{cookie("SID", ".google.com", live), cookie("HSID", ".google.com", live)}, nil},
		{"SID plus SSID on accounts.google.com", []*proto.NetworkCookie{cookie("SID", ".google.com", live), cookie("SSID", ".accounts.google.com", live)}, nil},
		{"SID plus __Secure-3PSID", []*proto.NetworkCookie{cookie("SID", ".google.com", live), cookie("__Secure-3PSID", ".google.com", live)}, nil},
		{"SID is a session cookie (no expiry)", []*proto.NetworkCookie{cookie("SID", ".google.com", 0), cookie("SSID", ".google.com", live)}, nil},
		{"SID expired", []*proto.NetworkCookie{cookie("SID", ".google.com", dead), cookie("HSID", ".google.com", live)}, []string{"SID"}},
		{"SID only, no corroboration", []*proto.NetworkCookie{cookie("SID", ".google.com", live)}, []string{"one of HSID/SSID/SAPISID/APISID"}},
		{"corroborator only, no SID", []*proto.NetworkCookie{cookie("HSID", ".google.com", live)}, []string{"SID"}},
		{"SID on a non-Google domain does not count", []*proto.NetworkCookie{cookie("SID", ".evil.example", live), cookie("HSID", ".google.com", live)}, []string{"SID"}},
		{"corroborator expired", []*proto.NetworkCookie{cookie("SID", ".google.com", live), cookie("HSID", ".google.com", dead)}, []string{"one of HSID/SSID/SAPISID/APISID"}},
		{"empty jar", nil, []string{"SID", "one of HSID/SSID/SAPISID/APISID"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := seededSessionMissing(tc.cookies, now)
			if len(got) != len(tc.want) {
				t.Fatalf("missing = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("missing = %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// fakeProtoClient answers one CDP method with a canned JSON payload (or an
// error), so the seed verification can be exercised without Chromium: the
// generated proto Call unmarshals whatever this returns.
type fakeProtoClient struct {
	res []byte
	err error
}

func (f *fakeProtoClient) Call(_ context.Context, _, methodName string, _ interface{}) ([]byte, error) {
	if methodName != "Network.getAllCookies" {
		return nil, errors.New("unexpected CDP method " + methodName)
	}
	return f.res, f.err
}

func fakeCookieResult(t *testing.T, cookies []*proto.NetworkCookie) []byte {
	t.Helper()
	raw, err := json.Marshal(proto.NetworkGetAllCookiesResult{Cookies: cookies})
	if err != nil {
		t.Fatalf("marshal fake cookie result: %v", err)
	}
	return raw
}

// TestVerifySeededCookiesInContext pins the fail-closed read-back: a
// context that holds the session passes, a context that read back without
// SID fails naming only the missing cookie names, and a FAILED read does
// not fail the launch (it is unknown, not proof of absence — the injection
// itself already succeeded).
func TestVerifySeededCookiesInContext(t *testing.T) {
	now := time.Now()
	live := proto.TimeSinceEpoch(float64(now.Add(time.Hour).Unix()))
	s := &Session{ID: "s-test", log: dummyLogger{}}

	signedIn := &fakeProtoClient{res: fakeCookieResult(t, []*proto.NetworkCookie{
		{Name: "SID", Value: "TEST-SID", Domain: ".google.com", Expires: live},
		{Name: "HSID", Value: "TEST-HSID", Domain: ".google.com", Expires: live},
	})}
	if err := s.verifySeededCookiesInContext(signedIn); err != nil {
		t.Fatalf("a context holding SID+HSID must verify: %v", err)
	}
	if !s.profileAlreadySignedIn(signedIn) {
		t.Fatal("profileAlreadySignedIn must be true for a context holding SID+HSID")
	}

	guest := &fakeProtoClient{res: fakeCookieResult(t, []*proto.NetworkCookie{
		{Name: "NID", Value: "TEST-NID", Domain: ".google.com", Expires: live},
	})}
	if err := s.verifySeededCookiesInContext(guest); err == nil {
		t.Fatal("a context without SID must fail verification, not proceed as a guest")
	} else if !strings.Contains(err.Error(), "SID") {
		t.Fatalf("verification error must name the missing cookie, got %v", err)
	}
	if s.profileAlreadySignedIn(guest) {
		t.Fatal("profileAlreadySignedIn must be false for a context without SID")
	}

	// A failed read is unknown, not absent: the launch continues on the
	// successful injection instead of dying on a CDP hiccup.
	broken := &fakeProtoClient{err: errors.New("CDP read failed")}
	if err := s.verifySeededCookiesInContext(broken); err != nil {
		t.Fatalf("a failed cookie read must not fail the launch: %v", err)
	}
	if s.profileAlreadySignedIn(broken) {
		t.Fatal("profileAlreadySignedIn must be false on a failed read")
	}

	if err := s.verifySeededCookiesInContext(nil); err == nil {
		t.Fatal("a nil browser context must fail verification")
	}
}
