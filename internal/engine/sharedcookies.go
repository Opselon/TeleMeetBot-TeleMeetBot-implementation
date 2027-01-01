package engine

// Shared cookie session: one Netscape jar (download.cookies_file, e.g.
// /data/cookies.txt) feeds BOTH engines — yt-dlp (--cookies, unchanged)
// and every Chromium this process launches. Before this, the jar only
// reached yt-dlp and (in one all-or-nothing batch that Chromium rejected
// wholesale with "Invalid cookie fields") the media tab; the Meet tab
// always joined as a guest, so a host-gated meeting (live: s-65aa58d5,
// 8 of 16 egresses guest-blocked) could only wait for the host even
// though a signed-in Google session was sitting on disk.
//
// The flow: Start() loads + converts the jar once per session into
// s.googleCookies; every join-race candidate injects them via CDP right
// after launch, BEFORE the Meet tab navigates; the legacy single browser
// and the media tab get the same set. Injection is best-effort with a
// guest fallback: a jar that fails to load, converts to nothing, or is
// rejected by Google never kills the session — the join loop simply
// runs the historical guest flow (Continue as guest, guest name field).
//
// Cookie VALUES are secrets and are never logged: counts, cookie names
// and domains only.

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	mediateam "github.com/Opselon/TeleMeetBot/internal/media"
)

// googleAuthCookieNames are the cookie names that prove a Google account
// session (as opposed to preference/consent cookies like PREF/SOCS/NID,
// which a signed-out browser also carries).
var googleAuthCookieNames = map[string]bool{
	"SID": true, "HSID": true, "SSID": true, "APISID": true,
	"SAPISID": true, "LSID": true, "OSID": true, "SIDCC": true,
	"__Secure-1PSID": true, "__Secure-3PSID": true,
	"__Secure-1PAPISID": true, "__Secure-3PAPISID": true,
	"__Secure-OSID": true, "LOGIN_INFO": true,
}

// sharedCookieDomain reports whether a jar domain belongs to the Google
// account session this feature carries: google.com and its subdomains,
// Google's country domains (google.ch, google.co.uk, …), and YouTube
// (the same account; the media tab in the winning browser needs it).
// Anything else in the jar is left to yt-dlp — injecting unrelated
// sites' cookies into the Meet browser would widen the blast radius of
// a leaked profile for no benefit.
func sharedCookieDomain(domain string) bool {
	host := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(domain), "."))
	switch {
	case host == "google.com" || strings.HasSuffix(host, ".google.com"):
		return true
	case host == "youtube.com" || strings.HasSuffix(host, ".youtube.com"):
		return true
	case strings.HasPrefix(host, "google.") && len(host) > len("google."):
		// google.ch / google.de / google.co.uk — the registrable part is
		// the first label; a host like "google.evil.example" would also
		// match, but it can only enter via the operator's own jar and
		// Chromium scopes the cookie to that exact domain either way.
		return !strings.Contains(host[len("google."):], ".") ||
			strings.HasSuffix(host, ".co.uk") || strings.HasSuffix(host, ".com.au") ||
			strings.HasSuffix(host, ".co.jp") || strings.HasSuffix(host, ".com.br")
	}
	return false
}

// cookieParamsFromJar converts parsed Netscape cookies to CDP
// Network.setCookies parameters, applying the rules Chromium enforces
// (a single violation rejects the WHOLE batch — the live "Invalid
// cookie fields" failure that silently dropped the entire jar):
//
//   - __Host- cookies must be Secure, Path=/ and carry NO Domain; they
//     are addressed by URL (https://<host>/) instead.
//   - __Secure- cookies must be Secure.
//   - Expired cookies are dropped (Chromium would store-then-expire
//     them, and a stale SID shadowing a fresh one breaks sign-in).
//   - Domain cookies keep their leading dot (subdomain scope);
//     host-only cookies keep the bare host.
//   - Duplicates (same name+domain+path) keep the LAST jar entry, the
//     one a re-export appended most recently.
//
// now is a parameter so expiry handling is testable.
func cookieParamsFromJar(cookies []*http.Cookie, now time.Time) []*proto.NetworkCookieParam {
	var out []*proto.NetworkCookieParam
	index := map[string]int{}
	for _, c := range cookies {
		if c == nil || c.Name == "" || !sharedCookieDomain(c.Domain) {
			continue
		}
		if !c.Expires.IsZero() && !c.Expires.After(now) {
			continue // expired: never inject a dead session cookie
		}
		host := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(c.Domain), "."))
		path := c.Path
		if path == "" {
			path = "/"
		}
		p := &proto.NetworkCookieParam{
			Name:     c.Name,
			Value:    c.Value,
			Path:     path,
			Secure:   c.Secure,
			HTTPOnly: c.HttpOnly,
		}
		switch {
		case strings.HasPrefix(c.Name, "__Host-"):
			p.Secure = true
			p.Path = "/"
			p.URL = "https://" + host + "/"
		case strings.HasPrefix(c.Name, "__Secure-"):
			p.Secure = true
			p.Domain = c.Domain
		default:
			p.Domain = c.Domain
		}
		if !c.Expires.IsZero() {
			p.Expires = proto.TimeSinceEpoch(float64(c.Expires.Unix()))
		}
		key := p.Name + "\x00" + p.Domain + "\x00" + p.URL + "\x00" + p.Path
		if i, dup := index[key]; dup {
			out[i] = p
			continue
		}
		index[key] = len(out)
		out = append(out, p)
	}
	return out
}

// countAuthCookies counts converted params that carry the account
// session (see googleAuthCookieNames) on a google.com scope — the
// signed-in proof available before any navigation.
func countAuthCookies(params []*proto.NetworkCookieParam) int {
	n := 0
	for _, p := range params {
		if !googleAuthCookieNames[p.Name] {
			continue
		}
		scope := strings.ToLower(p.Domain + p.URL)
		if strings.Contains(scope, "google.") {
			n++
		}
	}
	return n
}

// loadSharedCookies loads + converts the configured jar. It returns
// (nil, nil) when no jar is configured. A configured-but-broken jar is
// an error the caller logs before falling back to guest — never a
// session failure.
func (m *Manager) loadSharedCookies() ([]*proto.NetworkCookieParam, error) {
	cf := strings.TrimSpace(m.mediaCfg.DownloadCookies)
	if cf == "" {
		return nil, nil
	}
	jar, err := mediateam.LoadCookiesFile(cf)
	if err != nil {
		return nil, err
	}
	params := cookieParamsFromJar(jar, time.Now())
	if len(params) == 0 {
		return nil, fmt.Errorf("cookies_file %s has no unexpired Google/YouTube cookies", cf)
	}
	return params, nil
}

// injectCookies sets params on a CDP client (browser or page).
//
// Endpoint matters: Network.setCookies needs a PAGE session — on the
// browser endpoint it rejects every cookie (proven by the integration
// test: ok=0 bad=4), which is why candidate-level injection never
// landed. Storage.setCookies is the browser-context API and works on
// both. So: Storage batch first, Network batch as fallback, then
// per-cookie retries on both — Chromium rejects a batch wholesale when
// any single cookie is invalid ("Invalid cookie fields"), and one bad
// cookie must not drop the whole jar. Returns (injected, rejected)
// counts — never values.
func injectCookies(client proto.Client, params []*proto.NetworkCookieParam) (int, int) {
	if len(params) == 0 || client == nil {
		return 0, 0
	}
	if err := (proto.StorageSetCookies{Cookies: params}).Call(client); err == nil {
		return len(params), 0
	}
	if err := (proto.NetworkSetCookies{Cookies: params}).Call(client); err == nil {
		return len(params), 0
	}
	ok, bad := 0, 0
	for _, p := range params {
		one := []*proto.NetworkCookieParam{p}
		if err := (proto.StorageSetCookies{Cookies: one}).Call(client); err == nil {
			ok++
			continue
		}
		if err := (proto.NetworkSetCookies{Cookies: one}).Call(client); err != nil {
			bad++
			continue
		}
		ok++
	}
	return ok, bad
}

// verifyInjectedAuthCookies reads the browser's cookie store back via
// CDP and counts account-session cookies actually stored on a
// google.com scope. This proves the injection landed in THIS Chromium
// (profile + context), independent of what Google later decides about
// the session — that verdict is read off the Meet prejoin screen.
func verifyInjectedAuthCookies(client proto.Client) (int, error) {
	if client == nil {
		return 0, fmt.Errorf("no browser")
	}
	res, err := (proto.StorageGetCookies{}).Call(client)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range res.Cookies {
		if c == nil || !googleAuthCookieNames[c.Name] || c.Value == "" {
			continue
		}
		if sharedCookieDomain(c.Domain) && strings.Contains(strings.ToLower(c.Domain), "google.") {
			n++
		}
	}
	return n, nil
}

// injectSharedCookies is the one call every browser launch path makes
// before navigating anywhere: inject the session's Google cookies and
// log the signed-in proof (counts only). label names the browser
// ("candidate GB", "session browser", "media tab") for the log.
func (s *Session) injectSharedCookies(client proto.Client, label string) {
	if len(s.googleCookies) == 0 || client == nil {
		return
	}
	ok, bad := injectCookies(client, s.googleCookies)
	if ok == 0 {
		s.log.Warnf("[PIPELINE:googleauth] session %s: %s rejected all %d shared cookies; continuing as guest", s.ID, label, bad)
		return
	}
	auth, err := verifyInjectedAuthCookies(client)
	if err != nil {
		s.log.Warnf("[PIPELINE:googleauth] session %s: %s injected %d shared cookies (%d rejected); readback failed: %v", s.ID, label, ok, bad, err)
		return
	}
	s.log.Infof("[PIPELINE:googleauth] session %s: %s signed-in cookies injected=%d rejected=%d auth_cookies_stored=%d", s.ID, label, ok, bad, auth)
}

// meetSignedInJS probes the Meet page for account chrome that only a
// signed-in session renders: the Google Account avatar/button, a
// "Switch account" affordance, or an account email in the page text.
// It returns a boolean only — the email itself is never read out or
// logged. The guest prejoin (name field, "Continue as guest") has none
// of these.
const meetSignedInJS = `() => {
  try {
    if (document.querySelector('img[src*="googleusercontent.com"]')) return true;
    for (const el of document.querySelectorAll('[aria-label]')) {
      const a = (el.getAttribute('aria-label') || '').toLowerCase();
      if (a.includes('google account') || a.includes('switch account')) return true;
    }
    const body = (document.body && document.body.innerText) || '';
    if (/switch account|sign out/i.test(body)) return true;
    if (/[\w.+-]+@[\w-]+\.[\w.]+/.test(body)) return true;
  } catch (e) {}
  return false;
}`

// meetSignedInOn reports whether the Meet page shows signed-in account
// chrome. A probe failure is "not verified", never an error: the join
// loop's guest fallback is the safe default.
func (s *Session) meetSignedInOn(page *rod.Page) bool {
	if page == nil {
		return false
	}
	res, err := page.Timeout(4 * time.Second).Eval(meetSignedInJS)
	if err != nil {
		return false
	}
	return res.Value.Bool()
}
