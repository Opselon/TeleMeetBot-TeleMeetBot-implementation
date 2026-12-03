package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/Opselon/TeleMeetBot/internal/googleauth"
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

// Seeding a fresh browser context with the user's own Google sign-in.
//
// The cookie STRING (see internal/googleauth) is the source of truth:
// it is re-rendered from the encrypted jar and re-injected from scratch
// at every launch, into a FRESH browser context — the 9router model.
// Nothing about the sign-in is expected to survive in Chromium's
// on-disk cookie store: session-scoped cookies are purged on a graceful
// close (live proof 2026-12-03: SID was present in the profile at
// launch 21:36:44Z and gone from the profile's cookie store after that
// session closed cleanly), and a profile that already "held" a sign-in
// turned out to be the exact trap that made every re-add a no-op — the
// sign-in browser read the stale seeded cookies back and exported them
// as a fresh sign-in. So there is no persistent profile any more: every
// session gets a throwaway temp profile, and the string is injected
// fresh per session. A cookie with no expiry is a session cookie in
// Chromium — it lives exactly as long as this browser — which is the
// whole point: the next launch re-injects from the jar.
//
// The cookies are always set through CDP (Network.setCookie, singular,
// one call per cookie) against a PAGE target in the fresh context —
// never against the browser target itself, where the Network domain is
// not implemented (-32601 "'Network.setCookies' wasn't found"). Chromium's
// own cookie store is used, never the Cookies SQLite file written by
// hand (its encryption and format are Chromium's private business and
// differ per platform).
//
// What counts as "signed in" mirrors googleauth's import validation (SID
// plus one corroborating session cookie, unexpired, on a google.com
// domain). Keep the two lists in sync: googleauth.requiredGoogleCookieNames.
var googleSessionCorroborators = []string{"HSID", "SSID", "SAPISID", "APISID", "__Secure-1PSID", "__Secure-3PSID"}

// cookieExpired reports whether a CDP cookie is expired. Chrome reports
// a session cookie (no expiry attribute) as Expires == -1, NOT 0 —
// "no expiry" is Expires <= 0, and only a positive expiry in the past
// is expired. The old `Expires != 0` check read every session cookie as
// expired (1969-12-31): the e3e176a rework injects session cookies (no
// expiry, the 9router shape), so the read-back after a successful
// injection called the whole session missing — live session s-de07fa25,
// 2026-12-03 22:39Z — even though the cookies sat in Chromium's store.
// The 5a0fd96 build never hit this because it stamped a 365-day expiry
// on session cookies at injection, so the read-back always saw a
// positive future expiry.
func cookieExpired(c *proto.NetworkCookie, now time.Time) bool {
	if c == nil || c.Expires <= 0 {
		return false
	}
	return !time.Unix(int64(c.Expires), 0).After(now)
}

// seededSessionMissing inspects the cookies already present in a browser
// context and reports which required session cookies are missing or
// expired. An empty return means the context holds a signed-in Google
// session. Names only — values are never inspected beyond presence, and
// never logged. A cookie with no expiry (a session cookie, which Chrome
// reports as Expires == -1) counts as present.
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
		if cookieExpired(c, now) {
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

// countCookiePairs counts the "name=value" pairs in a cookie string
// (for log lines only — the string itself is the credential, and its
// length in bytes says nothing about how many cookies it holds).
func countCookiePairs(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	return strings.Count(s, ";") + 1
}

// injectGoogleCookies sets the stored cookie string on a PAGE target,
// one singular Network.setCookie call per cookie, and reads it back,
// failing closed on any error. The client MUST be a page (or any other
// Sessionable target): rod only attaches a session ID to the CDP call
// when the client implements proto.Sessionable, and the Network domain
// is not implemented on the browser target — so a call on *rod.Browser
// always fails with -32601 "'Network.setCookies' wasn't found" even
// though the stored cookies are perfectly fine. The guard below refuses
// a non-Sessionable client outright, so that mistake fails honestly
// here instead of surfacing as a misleading -32601 at Meet's door. A
// CDP failure of the injection itself likewise never tells the user to
// re-export: the stored cookies are untouched, the injection is what
// failed.
//
// The string is injected with NO expiry (CookieStringToParams): the
// cookies are session cookies in Chromium and live exactly as long as
// this browser — nothing is expected to survive the close, because the
// next launch re-renders the string from the jar and injects it again.
func (s *Session) injectGoogleCookies(c proto.Client) error {
	if _, ok := c.(proto.Sessionable); !ok {
		return errors.New("refusing to inject Google cookies on a browser target: the Network domain is not implemented there — inject on a page target instead (the stored cookies are unchanged)")
	}
	params, err := googleauth.CookieStringToParams(s.googleCookies)
	if err != nil {
		return fmt.Errorf("parse stored Google cookie string: %w (the stored cookies are unchanged)", err)
	}
	for _, p := range params {
		set := proto.NetworkSetCookie{
			Name: p.Name, Value: p.Value, Domain: p.Domain,
			Path: p.Path, Secure: p.Secure, HTTPOnly: p.HTTPOnly,
			SameSite: p.SameSite,
		}
		if _, err := set.Call(c); err != nil {
			// Fail closed: a signed-in join whose cookies cannot even
			// be injected must not proceed as a guest — the user asked
			// for signed-in and would otherwise be let in (or refused)
			// under the wrong identity with no word about it.
			return fmt.Errorf("inject Google cookies into meet tab: %w (cookie injection failed; the stored cookies are unchanged)", err)
		}
	}
	// The Meet tab shares the browser context's cookie store: read it
	// back so a signed-in join is proven before the page navigates, not
	// assumed from successful set calls.
	if err := s.verifySeededCookiesInContext(c); err != nil {
		return fmt.Errorf("verify Google cookies in meet tab: %w", err)
	}
	return nil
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
