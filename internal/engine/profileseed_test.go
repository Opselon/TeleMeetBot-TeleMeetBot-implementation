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
		{"SID is a session cookie (Chrome reports Expires -1)", []*proto.NetworkCookie{cookie("SID", ".google.com", -1), cookie("HSID", ".google.com", -1)}, nil},
		{"SID -1 plus live corroborator", []*proto.NetworkCookie{cookie("SID", ".google.com", -1), cookie("HSID", ".google.com", live)}, nil},
		{"live SID plus corroborator -1", []*proto.NetworkCookie{cookie("SID", ".google.com", live), cookie("HSID", ".google.com", -1)}, nil},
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

	guest := &fakeProtoClient{res: fakeCookieResult(t, []*proto.NetworkCookie{
		{Name: "NID", Value: "TEST-NID", Domain: ".google.com", Expires: live},
	})}
	if err := s.verifySeededCookiesInContext(guest); err == nil {
		t.Fatal("a context without SID must fail verification, not proceed as a guest")
	} else if !strings.Contains(err.Error(), "SID") {
		t.Fatalf("verification error must name the missing cookie, got %v", err)
	}

	// A failed read is unknown, not absent: the launch continues on the
	// successful injection instead of dying on a CDP hiccup.
	broken := &fakeProtoClient{err: errors.New("CDP read failed")}
	if err := s.verifySeededCookiesInContext(broken); err != nil {
		t.Fatalf("a failed cookie read must not fail the launch: %v", err)
	}

	if err := s.verifySeededCookiesInContext(nil); err == nil {
		t.Fatal("a nil browser context must fail verification")
	}
}

// fakePageClient is a proto.Client that also implements proto.Sessionable,
// exactly like a real *rod.Page: rod attaches its session ID to every CDP
// call, so Network.* methods reach the page target. A *rod.Browser is NOT
// Sessionable, so the same call goes to the browser target, where the
// Network domain is not implemented (-32601). All cookie values here are
// clearly fake test values — nothing is a real credential.
type fakePageClient struct {
	sessionID      string
	setCookies     []proto.NetworkSetCookie // params of the singular setCookie calls, in order
	setCalls       int
	seenSessionIDs []string
	getCookies     []*proto.NetworkCookie // what getAllCookies reads back
	failSet        error
	failGet        error
}

func (f *fakePageClient) GetSessionID() proto.TargetSessionID {
	return proto.TargetSessionID(f.sessionID)
}

func (f *fakePageClient) Call(_ context.Context, sessionID, methodName string, params interface{}) ([]byte, error) {
	f.seenSessionIDs = append(f.seenSessionIDs, sessionID)
	switch methodName {
	case "Network.setCookie":
		f.setCalls++
		if f.failSet != nil {
			return nil, f.failSet
		}
		if m, ok := params.(proto.NetworkSetCookie); ok {
			f.setCookies = append(f.setCookies, m)
		}
		// Unlike the plural NetworkSetCookies call (which passes nil
		// as the result), the singular call unmarshals a
		// NetworkSetCookieResult — so the fake must answer valid JSON.
		return []byte(`{"success":true}`), nil
	case "Network.getAllCookies":
		if f.failGet != nil {
			return nil, f.failGet
		}
		raw, err := json.Marshal(proto.NetworkGetAllCookiesResult{Cookies: f.getCookies})
		if err != nil {
			return nil, err
		}
		return raw, nil
	default:
		return nil, errors.New("unexpected CDP method " + methodName)
	}
}

// fourteenCookieString mirrors the stored jar's shape as a cookie string:
// 14 Google session cookies. Names only matter for the seed count and
// the read-back (SID plus a corroborator); values are fake.
func fourteenCookieString() string {
	names := []string{"SID", "HSID", "SSID", "SAPISID", "APISID", "__Secure-1PSID", "__Secure-3PSID", "NID", "AEC", "SOCS", "__Secure-1PSIDTS", "__Secure-3PSIDTS", "OTZ", "OGPC"}
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"=TEST-"+name)
	}
	return strings.Join(parts, "; ")
}

func signedInReadBack(live proto.TimeSinceEpoch) []*proto.NetworkCookie {
	return []*proto.NetworkCookie{
		{Name: "SID", Value: "TEST-SID", Domain: ".google.com", Expires: live},
		{Name: "HSID", Value: "TEST-HSID", Domain: ".google.com", Expires: live},
	}
}

// TestInjectGoogleCookiesRequiresPageTarget is the regression test for the
// -32601 bug: the seed call must be issued on a Page (Sessionable, carries
// a session ID so Chromium routes it to the page target), never on a
// Browser (not Sessionable, so the call goes to the browser target, where
// the Network domain is not implemented and every seed fails).
func TestInjectGoogleCookiesRequiresPageTarget(t *testing.T) {
	now := time.Now()
	live := proto.TimeSinceEpoch(float64(now.Add(time.Hour).Unix()))
	s := &Session{ID: "s-test", log: dummyLogger{}, googleCookies: fourteenCookieString()}

	// A browser-level client is NOT Sessionable — like *rod.Browser. The
	// guard must refuse it before any CDP call, and the error must blame
	// the target, never the stored cookies.
	browserLike := &fakeProtoClient{res: fakeCookieResult(t, signedInReadBack(live))}
	if err := s.injectGoogleCookies(browserLike); err == nil {
		t.Fatal("injecting on a browser-level (non-Sessionable) client must fail")
	} else {
		if !strings.Contains(err.Error(), "browser target") || !strings.Contains(err.Error(), "page target") {
			t.Fatalf("guard error must name the wrong target, got %v", err)
		}
		if strings.Contains(err.Error(), "re-export") {
			t.Fatalf("guard error must not ask for a re-export, got %v", err)
		}
	}

	// A page-level client IS Sessionable: every CDP call carries its
	// session ID, so Chromium routes the seed to the page target.
	// One singular setCookie call per cookie in the string.
	page := &fakePageClient{sessionID: "page-session-1", getCookies: signedInReadBack(live)}
	if err := s.injectGoogleCookies(page); err != nil {
		t.Fatalf("injecting on a page target must succeed: %v", err)
	}
	if page.setCalls != 14 {
		t.Fatalf("setCookie calls = %d, want 14 (one per cookie in the string)", page.setCalls)
	}
	for _, id := range page.seenSessionIDs {
		if id != "page-session-1" {
			t.Fatalf("CDP call carried sessionID %q, want the page session", id)
		}
	}
}

// TestInjectGoogleCookiesCDPFailureIsHonest pins the error text for a
// failed injection: the CDP detail must survive (%w), the message must
// say the stored cookies are unchanged, and it must NEVER tell the user
// to re-export — a failed injection is not a cookie problem.
func TestInjectGoogleCookiesCDPFailureIsHonest(t *testing.T) {
	now := time.Now()
	live := proto.TimeSinceEpoch(float64(now.Add(time.Hour).Unix()))
	s := &Session{ID: "s-test", log: dummyLogger{}, googleCookies: fourteenCookieString()}
	page := &fakePageClient{
		sessionID:  "page-session-1",
		getCookies: signedInReadBack(live),
		failSet:    errors.New("code -32601: 'Network.setCookie' wasn't found"),
	}
	err := s.injectGoogleCookies(page)
	if err == nil {
		t.Fatal("a failed CDP injection must fail the session, not proceed as a guest")
	}
	if !strings.Contains(err.Error(), "wasn't found") {
		t.Fatalf("injection error must preserve the CDP detail, got %v", err)
	}
	if !strings.Contains(err.Error(), "unchanged") {
		t.Fatalf("injection error must say the stored cookies are unchanged, got %v", err)
	}
	if strings.Contains(err.Error(), "re-export") {
		t.Fatalf("injection error must not ask for a re-export, got %v", err)
	}
}

// TestInjectGoogleCookiesFourteenCookieSeed is the 14-cookie seed path end
// to end: all 14 cookies in the string are set on the page target with one
// singular setCookie call each, the read-back proves the session (SID plus
// corroborator), and every call carries the page session ID.
func TestInjectGoogleCookiesFourteenCookieSeed(t *testing.T) {
	now := time.Now()
	live := proto.TimeSinceEpoch(float64(now.Add(time.Hour).Unix()))
	s := &Session{ID: "s-test", log: dummyLogger{}, googleCookies: fourteenCookieString()}
	page := &fakePageClient{sessionID: "page-session-1", getCookies: signedInReadBack(live)}
	if err := s.injectGoogleCookies(page); err != nil {
		t.Fatalf("14-cookie seed must succeed: %v", err)
	}
	if page.setCalls != 14 {
		t.Fatalf("setCookie calls = %d, want 14", page.setCalls)
	}
	if len(page.setCookies) != 14 {
		t.Fatalf("seeded %d cookies, want 14", len(page.setCookies))
	}
	wantNames := []string{"SID", "HSID", "SSID", "SAPISID", "APISID", "__Secure-1PSID", "__Secure-3PSID", "NID", "AEC", "SOCS", "__Secure-1PSIDTS", "__Secure-3PSIDTS", "OTZ", "OGPC"}
	for i, c := range page.setCookies {
		if c.Name != wantNames[i] || c.Domain != ".google.com" {
			t.Fatalf("seeded cookie %d = %s on %s, want %s on .google.com", i, c.Name, c.Domain, wantNames[i])
		}
		if c.Expires != 0 {
			t.Fatalf("seeded cookie %s must carry no expiry (session cookie), got %v", c.Name, c.Expires)
		}
	}
	for _, id := range page.seenSessionIDs {
		if id != "page-session-1" {
			t.Fatalf("CDP call carried sessionID %q, want the page session", id)
		}
	}
}

// TestInjectGoogleCookiesSessionCookiesHaveNoExpiry pins the 9router
// injection shape: the string carries no expiry, so every injected
// cookie is a session cookie in Chromium — it lives exactly as long as
// this browser, and the next launch re-injects from the jar. No
// stamping, no persistence in the profile: the old model stamped a
// 365-day expiry so the profile would "keep" the sign-in, and that is
// gone — the profile is a throwaway temp dir now.
func TestInjectGoogleCookiesSessionCookiesHaveNoExpiry(t *testing.T) {
	now := time.Now()
	live := proto.TimeSinceEpoch(float64(now.Add(time.Hour).Unix()))
	s := &Session{ID: "s-test", log: dummyLogger{}, googleCookies: "SID=TEST-SID; HSID=TEST-HSID; NID=TEST-NID"}
	page := &fakePageClient{sessionID: "page-session-1", getCookies: signedInReadBack(live)}
	if err := s.injectGoogleCookies(page); err != nil {
		t.Fatalf("seed must succeed: %v", err)
	}
	if len(page.setCookies) != 3 {
		t.Fatalf("seeded %d cookies, want 3", len(page.setCookies))
	}
	for _, c := range page.setCookies {
		if c.Expires != 0 {
			t.Fatalf("cookie %s must be injected with no expiry (session cookie), got %v", c.Name, c.Expires)
		}
		if c.Domain != ".google.com" || c.Path != "/" || !c.Secure {
			t.Fatalf("cookie %s must be set on .google.com / secure, got %+v", c.Name, c)
		}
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

// TestSigninDialogAction pins the dialog choice: with a stored Google
// cookie jar the bot must offer the stored identity ("Sign in with
// Google"), never a guest click — the guest path is a dead end for a
// meeting that forces sign-in. Without any stored identity the guest
// click is the only move there is.
func TestSigninDialogAction(t *testing.T) {
	withJar := &Session{ID: "s-test", log: dummyLogger{}, googleCookies: fourteenCookieString()}
	if got := withJar.signinDialogAction(); got != "signin-google" {
		t.Fatalf("with a stored jar, dialog action = %q, want %q", got, "signin-google")
	}
	guest := &Session{ID: "s-test", log: dummyLogger{}}
	if got := guest.signinDialogAction(); got != "guest" {
		t.Fatalf("without a stored jar, dialog action = %q, want %q", got, "guest")
	}
}
