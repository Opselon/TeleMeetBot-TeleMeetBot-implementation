package engine

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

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
	if err := (proto.NetworkSetCookies{Cookies: s.googleCookies}).Call(c); err != nil {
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
