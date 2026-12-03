package engine

// Real-Chromium regression for the s-de07fa25 failure (2026-12-03
// 22:39Z): the e3e176a rework injects session cookies with no expiry
// (the 9router shape), and the read-back in verifySeededCookiesInContext
// called them missing — "seeded Google cookies are not present in the
// meet tab after injection (missing: SID, one of HSID/SSID/SAPISID/APISID)"
// — even though the cookies sat in Chromium's store. Root cause: Chrome
// reports a session cookie as Expires == -1, not 0, and the old check
// `Expires != 0` read every session cookie as expired (1969-12-31).
// The fake-page unit tests never caught it because their read-back
// fixtures all carried a positive future expiry. This test seeds via the
// real production path (Session.injectGoogleCookies) on a real
// about:blank page — the exact state openMeet injects into — and proves
// the seed verifies. Fake values only; no real credentials anywhere in
// this file.

import (
	"testing"

	"github.com/go-rod/rod/lib/proto"
)

func TestInjectGoogleCookiesRealChromium(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	b, closeFn := newTestBrowser(t)
	defer closeFn()

	// A fresh about:blank page, exactly as openMeet creates it: no
	// navigation has happened yet when the injection runs.
	p, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	defer func() { _ = p.Close() }()

	// The exact 7-cookie session string production seeds (same names,
	// same order as LoadCookieString renders from the jar).
	s := &Session{
		ID:  "s-inject-real",
		log: dummyLogger{},
		googleCookies: "SID=TEST-SID-VALUE; HSID=TEST-HSID-VALUE; " +
			"SSID=TEST-SSID-VALUE; SAPISID=TEST-SAPISID-VALUE; " +
			"APISID=TEST-APISID-VALUE; __Secure-1PSID=TEST-1PSID-VALUE; " +
			"__Secure-3PSID=TEST-3PSID-VALUE",
	}
	if err := s.injectGoogleCookies(p); err != nil {
		t.Fatalf("injectGoogleCookies on real Chromium failed: %v", err)
	}

	// Pin the shape the fix depends on: the session cookies are
	// present in the store and Chrome reports them with Expires <= 0
	// (session cookie), not a positive expiry.
	res, err := proto.NetworkGetAllCookies{}.Call(p)
	if err != nil {
		t.Fatalf("getAllCookies: %v", err)
	}
	var sid *proto.NetworkCookie
	for _, c := range res.Cookies {
		if c != nil && c.Name == "SID" {
			sid = c
		}
	}
	if sid == nil {
		t.Fatal("SID not present in the store after injection")
	}
	if sid.Expires > 0 {
		t.Fatalf("SID must be a session cookie (Expires <= 0), got %v", sid.Expires)
	}
}
