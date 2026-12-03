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

// fakePageClient is a proto.Client that also implements proto.Sessionable,
// exactly like a real *rod.Page: rod attaches its session ID to every CDP
// call, so Network.* methods reach the page target. A *rod.Browser is NOT
// Sessionable, so the same call goes to the browser target, where the
// Network domain is not implemented (-32601). All cookie values here are
// clearly fake test values — nothing is a real credential.
type fakePageClient struct {
	sessionID      string
	setCookies     []*proto.NetworkCookieParam // params of the last setCookies call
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
	case "Network.setCookies":
		f.setCalls++
		if f.failSet != nil {
			return nil, f.failSet
		}
		if m, ok := params.(proto.NetworkSetCookies); ok {
			f.setCookies = m.Cookies
		}
		return nil, nil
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

// fourteenCookieJar mirrors the stored jar's shape: 14 Google session
// cookies on .google.com, all live. Names only matter for the seed count
// and the read-back (SID plus a corroborator); values are fake.
func fourteenCookieJar(live proto.TimeSinceEpoch) []*proto.NetworkCookieParam {
	names := []string{"SID", "HSID", "SSID", "SAPISID", "APISID", "__Secure-1PSID", "__Secure-3PSID", "NID", "AEC", "SOCS", "__Secure-1PSIDTS", "__Secure-3PSIDTS", "OTZ", "OGPC"}
	jar := make([]*proto.NetworkCookieParam, 0, len(names))
	for _, name := range names {
		jar = append(jar, &proto.NetworkCookieParam{Name: name, Value: "TEST-" + name, Domain: ".google.com", Path: "/", Secure: true, Expires: live})
	}
	return jar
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
	s := &Session{ID: "s-test", log: dummyLogger{}, googleCookies: fourteenCookieJar(live)}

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
	page := &fakePageClient{sessionID: "page-session-1", getCookies: signedInReadBack(live)}
	if err := s.injectGoogleCookies(page); err != nil {
		t.Fatalf("injecting on a page target must succeed: %v", err)
	}
	if page.setCalls != 1 {
		t.Fatalf("setCookies calls = %d, want 1", page.setCalls)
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
	s := &Session{ID: "s-test", log: dummyLogger{}, googleCookies: fourteenCookieJar(live)}
	page := &fakePageClient{
		sessionID:  "page-session-1",
		getCookies: signedInReadBack(live),
		failSet:    errors.New("code -32601: 'Network.setCookies' wasn't found"),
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
// to end: all 14 stored cookies are set on the page target in one call,
// the read-back proves the session (SID plus corroborator), and the call
// carries the page session ID.
func TestInjectGoogleCookiesFourteenCookieSeed(t *testing.T) {
	now := time.Now()
	live := proto.TimeSinceEpoch(float64(now.Add(time.Hour).Unix()))
	jar := fourteenCookieJar(live)
	if len(jar) != 14 {
		t.Fatalf("test jar has %d cookies, want 14", len(jar))
	}
	s := &Session{ID: "s-test", log: dummyLogger{}, googleCookies: jar}
	page := &fakePageClient{sessionID: "page-session-1", getCookies: signedInReadBack(live)}
	if err := s.injectGoogleCookies(page); err != nil {
		t.Fatalf("14-cookie seed must succeed: %v", err)
	}
	if page.setCalls != 1 {
		t.Fatalf("setCookies calls = %d, want 1", page.setCalls)
	}
	if len(page.setCookies) != 14 {
		t.Fatalf("seeded %d cookies, want 14", len(page.setCookies))
	}
	for i, c := range page.setCookies {
		if c.Name != jar[i].Name || c.Domain != ".google.com" {
			t.Fatalf("seeded cookie %d = %s on %s, want %s on .google.com", i, c.Name, c.Domain, jar[i].Name)
		}
	}
	for _, id := range page.seenSessionIDs {
		if id != "page-session-1" {
			t.Fatalf("CDP call carried sessionID %q, want the page session", id)
		}
	}
}

// TestInjectGoogleCookiesPersistsSessionCookies is the regression test
// for the s-e034ad8b sign-in loss: the real jar's session cookies (SID
// and the corroborators) carry no expiry, so Chromium stored them as
// session cookies and purged them on a graceful close — the profile
// held the sign-in at launch and had lost it by the next one. The
// injection must stamp session-scoped cookies with a bounded
// persistent expiry (the value is the real session token; the expiry
// is a client-side storage directive Google never sees), while cookies
// that already carry an expiry keep their own.
func TestInjectGoogleCookiesPersistsSessionCookies(t *testing.T) {
	now := time.Now()
	live := proto.TimeSinceEpoch(float64(now.Add(time.Hour).Unix()))
	jar := []*proto.NetworkCookieParam{
		{Name: "SID", Value: "TEST-SID", Domain: ".google.com", Path: "/", Secure: true, Expires: 0},
		{Name: "HSID", Value: "TEST-HSID", Domain: ".google.com", Path: "/", Secure: true, Expires: 0},
		{Name: "NID", Value: "TEST-NID", Domain: ".google.com", Path: "/", Secure: true, Expires: live},
	}
	s := &Session{ID: "s-test", log: dummyLogger{}, googleCookies: jar}
	page := &fakePageClient{sessionID: "page-session-1", getCookies: signedInReadBack(live)}
	if err := s.injectGoogleCookies(page); err != nil {
		t.Fatalf("seed must succeed: %v", err)
	}
	if len(page.setCookies) != 3 {
		t.Fatalf("seeded %d cookies, want 3", len(page.setCookies))
	}
	for _, c := range page.setCookies {
		switch c.Name {
		case "SID", "HSID":
			if c.Expires == 0 {
				t.Fatalf("session cookie %s must be stamped with a persistent expiry, got 0", c.Name)
			}
			exp := time.Unix(int64(c.Expires), 0)
			if exp.Before(now.Add(300*24*time.Hour)) || exp.After(now.Add(400*24*time.Hour)) {
				t.Fatalf("session cookie %s expiry = %s, want ~%d days from now", c.Name, exp, sessionCookiePersistDays)
			}
		case "NID":
			if c.Expires != live {
				t.Fatalf("persistent cookie NID must keep its own expiry, got %v want %v", c.Expires, live)
			}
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
	now := time.Now()
	live := proto.TimeSinceEpoch(float64(now.Add(time.Hour).Unix()))
	withJar := &Session{ID: "s-test", log: dummyLogger{}, googleCookies: fourteenCookieJar(live)}
	if got := withJar.signinDialogAction(); got != "signin-google" {
		t.Fatalf("with a stored jar, dialog action = %q, want %q", got, "signin-google")
	}
	guest := &Session{ID: "s-test", log: dummyLogger{}}
	if got := guest.signinDialogAction(); got != "guest" {
		t.Fatalf("without a stored jar, dialog action = %q, want %q", got, "guest")
	}
}
