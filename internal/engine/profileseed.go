package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

// googleIdentity is the Google account Google itself shows as signed in
// in this session's browser (from the post-seed verification, never from
// the jar's file name or the OAuth profile, which may name a different
// account than the cookies actually sign in as).
type googleIdentity struct {
	Name  string
	Email string
}

// sessionCookiePersistDays bounds the persistent expiry given to a jar
// cookie that has none. Such a cookie is session-scoped in Chromium: it
// works while the browser is alive and is purged on a graceful close, so
// the "persistent profile" never actually held the sign-in — live proof
// 2026-12-03: SID was present in the profile at launch (21:36:44Z) and
// gone from the profile's cookie store after that session closed cleanly
// (21:45Z probe: no SID/HSID/SSID/SAPISID/APISID at all). The value is
// the real session token — the expiry is only a client-side storage
// directive Google never sees — so stamping a bounded expiry at
// injection time is what makes the profile keep the sign-in it was
// seeded with. The jar itself is untouched: the next launch re-seeds
// from the jar and re-stamps.
const sessionCookiePersistDays = 365

// Seeding the persistent profile with the user's own Google sign-in.
//
// The encrypted jar (google_cookies.json, see internal/googleauth) is the
// source of truth: it is re-injected from scratch at every launch, so a
// profile that lost its cookies (a corrupt store, Chromium dropping a
// session cookie at shutdown) is repaired on the next session instead of
// silently joining as a guest. The persistent profile is the cache that
// makes the browser OPEN as the user even before the injection runs:
// Chromium loads the profile's own cookie store at startup, so a second
// launch without a re-import is still signed in — and the pre-injection
// read below is the runtime proof of exactly that.
//
// The cookies are always set through CDP (Network.setCookies) against a
// PAGE target in the profile's own browser context — never against the
// browser target itself, where the Network domain is not implemented
// (-32601 "'Network.setCookies' wasn't found"). The tab and the browser
// share one profile cookie store, so a page-target seed is also what
// persists the sign-in in the profile. Chromium's own cookie store is
// used, never the Cookies SQLite file written by hand (its encryption and
// format are Chromium's private business and differ per platform). Chromium persists
// the required session cookies (SID, HSID, SSID, ...) in that store
// because they carry long expiries; a purely session-scoped cookie (no
// expiry) would not survive a restart, which is why the jar re-seed
// exists at all.
//
// What counts as "signed in" mirrors googleauth's import validation (SID
// plus one corroborating session cookie, unexpired, on a google.com
// domain). Keep the two lists in sync: googleauth.requiredGoogleCookieNames.
var googleSessionCorroborators = []string{"HSID", "SSID", "SAPISID", "APISID", "__Secure-1PSID", "__Secure-3PSID"}

// seededSessionMissing inspects the cookies already present in a browser
// context and reports which required session cookies are missing or
// expired. An empty return means the context holds a signed-in Google
// session. Names only — values are never inspected beyond presence, and
// never logged. A cookie with no expiry (a session cookie) counts as
// present: a persisted SID always carries an expiry, so the zero case
// only covers a cookie that was just set and not yet flushed.
func seededSessionMissing(cookies []*proto.NetworkCookie, now time.Time) []string {
	var missing []string
	if !hasLiveCookie(cookies, "SID", now) {
		missing = append(missing, "SID")
	}
	corroborated := false
	for _, name := range googleSessionCorroborators {
		if hasLiveCookie(cookies, name, now) {
			corroborated = true
			break
		}
	}
	if !corroborated {
		missing = append(missing, "one of HSID/SSID/SAPISID/APISID")
	}
	return missing
}

// hasLiveCookie reports whether cookies holds an unexpired cookie of the
// given name on a google.com domain. A SID on any other domain is not a
// Google sign-in and must not count.
func hasLiveCookie(cookies []*proto.NetworkCookie, name string, now time.Time) bool {
	for _, c := range cookies {
		if c == nil || c.Name != name {
			continue
		}
		if !isGoogleCookieDomainForSeed(c.Domain) {
			continue
		}
		if c.Expires != 0 && !time.Unix(int64(c.Expires), 0).After(now) {
			continue
		}
		return true
	}
	return false
}

// isGoogleCookieDomainForSeed accepts google.com and its subdomains
// (accounts.google.com, meet.google.com, ...): a .google.com domain cookie
// is sent to every Google subdomain, which is exactly why an export taken
// on google.com signs the bot in on Meet.
func isGoogleCookieDomainForSeed(domain string) bool {
	d := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(domain, ".")))
	return d == "google.com" || strings.HasSuffix(d, ".google.com")
}

// injectGoogleCookies sets the stored jar on a PAGE target and reads it
// back, failing closed on any error. The client MUST be a page (or any
// other Sessionable target): rod only attaches a session ID to the CDP
// call when the client implements proto.Sessionable, and the Network
// domain is not implemented on the browser target — so a call on
// *rod.Browser always fails with -32601 "'Network.setCookies' wasn't
// found" even though the stored cookies are perfectly fine. The guard
// below refuses a non-Sessionable client outright, so that mistake fails
// honestly here instead of surfacing as a misleading -32601 at Meet's
// door. A CDP failure of the injection itself likewise never tells the
// user to re-export: the stored cookies are untouched, the injection is
// what failed.
//
// The Meet tab and the browser share one profile cookie store, so
// seeding here is also what persists the sign-in in the profile: a later
// launch opens already signed in (see profileAlreadySignedIn).
func (s *Session) injectGoogleCookies(c proto.Client) error {
	if _, ok := c.(proto.Sessionable); !ok {
		return errors.New("refusing to inject Google cookies on a browser target: the Network domain is not implemented there — inject on a page target instead (the stored cookies are unchanged)")
	}
	// Session-scoped jar cookies (no expiry) would be purged from the
	// profile the moment this browser closes cleanly, so the next launch
	// would open signed out and only the re-seed would save it. Stamp
	// them with a bounded persistent expiry: the value is the real
	// session token and the expiry is a client-side storage directive
	// Google never sees. Persistent jar cookies keep their own expiry.
	params := make([]*proto.NetworkCookieParam, 0, len(s.googleCookies))
	sessionScoped := 0
	persistUntil := proto.TimeSinceEpoch(float64(time.Now().Add(sessionCookiePersistDays * 24 * time.Hour).Unix()))
	for _, p := range s.googleCookies {
		if p == nil {
			continue
		}
		cp := *p
		if cp.Expires == 0 {
			cp.Expires = persistUntil
			sessionScoped++
		}
		params = append(params, &cp)
	}
	if sessionScoped > 0 {
		s.logger().Infof("[PIPELINE:googleauth] session %s: %d stored Google cookie(s) have no expiry; stamping a %d-day persistent expiry so the profile keeps the sign-in after this browser closes", s.ID, sessionScoped, sessionCookiePersistDays)
	}
	if err := (proto.NetworkSetCookies{Cookies: params}).Call(c); err != nil {
		// Fail closed: a signed-in join whose cookies cannot even be
		// injected must not proceed as a guest — the user asked for
		// signed-in and would otherwise be let in (or refused) under
		// the wrong identity with no word about it.
		return fmt.Errorf("inject Google cookies into meet tab: %w (cookie injection failed; the stored cookies are unchanged)", err)
	}
	// The Meet tab shares the profile's cookie store: read it back so
	// a signed-in join is proven before the page navigates, not
	// assumed from a successful set call.
	if err := s.verifySeededCookiesInContext(c); err != nil {
		return fmt.Errorf("verify Google cookies in meet tab: %w", err)
	}
	return nil
}

// profileAlreadySignedIn is the best-effort pre-injection read: does the
// persistent profile ALREADY hold a signed-in Google session from an
// earlier launch, before this session injects anything? True is runtime
// proof the profile itself became the user's profile. Any read failure
// returns false — the caller logs it and proceeds to inject, so a failed
// read can never block a launch.
//
// Call it on a PAGE target, never on the browser: Network.getAllCookies
// is not implemented on the browser target (-32601), so the browser-level
// read always failed and this check silently never worked there.
func (s *Session) profileAlreadySignedIn(c proto.Client) bool {
	if c == nil {
		return false
	}
	res, err := proto.NetworkGetAllCookies{}.Call(c)
	if err != nil || res == nil {
		return false
	}
	return len(seededSessionMissing(res.Cookies, time.Now())) == 0
}

// verifySeededCookiesInContext reads the cookies back from the page
// target (CDP Network.getAllCookies) after an injection and fails when
// the read SUCCEEDS but the required session cookies are absent —
// Chromium accepted the set call and still does not hold them, so
// proceeding would join as a guest under a signed-in promise. A failed
// READ is not proof of absence: it only logs a warning and the launch
// continues on the successful injection, exactly as before this check
// existed.
func (s *Session) verifySeededCookiesInContext(c proto.Client) error {
	if c == nil {
		return errors.New("no browser context to verify seeded cookies against")
	}
	res, err := proto.NetworkGetAllCookies{}.Call(c)
	if err != nil || res == nil {
		s.logger().Warnf("[PIPELINE:googleauth] session %s: could not read back seeded cookies (%v); continuing on the successful injection", s.ID, err)
		return nil
	}
	if missing := seededSessionMissing(res.Cookies, time.Now()); len(missing) > 0 {
		// The cookies are genuinely absent from the tab after a
		// successful set — Chromium silently drops a cookie it will
		// not store, which is what an expired jar looks like. The
		// re-export hint is conditional on exactly that: it is not
		// an injection failure, so it must never be blamed on one.
		return fmt.Errorf("seeded Google cookies are not present in the meet tab after injection (missing: %s); if the stored cookies have expired, re-export them via /account", strings.Join(missing, ", "))
	}
	return nil
}

// googleSessionVerdict is the outcome of asking Google itself whether
// this browser is signed in. signedIn is true only when Google showed
// the signed-in account; conclusive is false when the check itself
// could not run or could not be read (navigation/CDP failure) — that
// is unknown, not proof of a rejection, and the caller must not fail
// the launch on it. err carries the check failure for the log line.
type googleSessionVerdict struct {
	signedIn   bool
	conclusive bool
	identity   googleIdentity
	err        error
}

// classifyGoogleAccountPage reads one Google account page the way the
// probe does: by URL first, then by the identity on it. It is pure so
// the live page shapes stay pinned in tests.
//
//   - myaccount.google.com showing the account (an email on the page)
//     is signed in.
//   - accounts.google.com (the sign-in / account chooser) is signed
//     out: Google only serves the chooser to a browser with no live
//     session. A remembered account tile ("Signed out") is not a
//     sign-in.
//   - google.com/account/about/ is the signed-out marketing page
//     myaccount redirects to.
//   - anything else (a consent screen, an unexpected redirect) is
//     unknown: the check could not decide, and must not be read as
//     either verdict.
func classifyGoogleAccountPage(pageURL, bodyText string) (status string, email, name string) {
	u, err := url.Parse(strings.ToLower(strings.TrimSpace(pageURL)))
	if err != nil {
		return "unknown", "", ""
	}
	host := u.Host
	switch {
	case strings.Contains(host, "accounts.google.com"):
		return "signed-out", "", ""
	case host == "www.google.com" && strings.HasPrefix(strings.Trim(u.Path, "/"), "account/about"):
		return "signed-out", "", ""
	case host == "myaccount.google.com":
		if name, email := identityFromAccountText(bodyText); email != "" {
			return "signed-in", email, name
		}
		return "unknown", "", ""
	default:
		return "unknown", "", ""
	}
}

// identityFromAccountText pulls the signed-in identity out of a Google
// account page's rendered text: the first email address on the page,
// with the display name taken from the line above it (the account chip
// renders "Name\nemail"). Names and emails are the user's own account
// identity, already shown to him in /account; they are never cookie
// values.
func identityFromAccountText(text string) (name, email string) {
	email = addProfileEmailRe.FindString(text)
	if email == "" {
		return "", ""
	}
	lines := strings.Split(text, "\n")
	for i, ln := range lines {
		ln = strings.TrimSpace(ln)
		if strings.Contains(ln, email) && i > 0 {
			if cand := strings.TrimSpace(lines[i-1]); cand != "" && len(cand) < 100 && !strings.Contains(cand, "@") {
				name = cand
			}
			break
		}
	}
	return name, email
}

// verifyGoogleSession asks Google itself whether this browser is signed
// in, on a scratch tab to myaccount.google.com — after the jar was
// seeded and read back, before the Meet tab ever loads. The read-back
// in verifySeededCookiesInContext only proves the cookies sit in
// Chromium's store; it cannot prove Google accepts them, and the live
// session s-e034ad8b proved the difference: 14 cookies "seeded and
// verified" in the tab, yet Google served the signed-out blocked page
// from the first observation and the sign-in dialog on a later
// re-entry. A signed-out verdict fails the launch fast and honestly
// instead of burning the whole join timeout on a gate that can never
// lift; an inconclusive check warns and lets the Meet flow — the ground
// truth — decide.
func (s *Session) verifyGoogleSession() googleSessionVerdict {
	if s.browser == nil {
		return googleSessionVerdict{err: errors.New("no browser available for the sign-in check")}
	}
	p, err := newPage(s.browser, s.mgr.browserCfg)
	if err != nil {
		return googleSessionVerdict{err: fmt.Errorf("open sign-in check tab: %w", err)}
	}
	p = s.bindPageCtx(p)
	defer func() {
		// Never let a failed scratch-tab close break the verdict: the
		// check already ran, and a page close raising through rod must
		// not mask it.
		defer func() { _ = recover() }()
		_ = p.Close()
	}()
	if err := p.Timeout(20 * time.Second).Navigate("https://myaccount.google.com/"); err != nil {
		return googleSessionVerdict{err: fmt.Errorf("load myaccount.google.com: %w", err)}
	}
	_ = p.WaitLoad()
	time.Sleep(1500 * time.Millisecond)
	res, err := p.Timeout(5 * time.Second).Eval(`() => JSON.stringify({url: location.href, text: (document.body ? document.body.innerText : "").slice(0, 4000)})`)
	if err != nil || res == nil {
		return googleSessionVerdict{err: fmt.Errorf("read sign-in check page: %v", err)}
	}
	var snap struct {
		URL  string `json:"url"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(res.Value.Str()), &snap); err != nil {
		return googleSessionVerdict{err: fmt.Errorf("parse sign-in check page: %w", err)}
	}
	status, email, name := classifyGoogleAccountPage(snap.URL, snap.Text)
	switch status {
	case "signed-in":
		return googleSessionVerdict{signedIn: true, conclusive: true, identity: googleIdentity{Name: name, Email: email}}
	case "signed-out":
		return googleSessionVerdict{signedIn: false, conclusive: true}
	default:
		return googleSessionVerdict{err: fmt.Errorf("myaccount page was inconclusive (url=%s)", snap.URL)}
	}
}
