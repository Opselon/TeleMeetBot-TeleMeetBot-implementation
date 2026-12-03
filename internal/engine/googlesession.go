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
// in this session's browser (from the myaccount verification, never from
// the OAuth profile, which may name a different account than the
// profile actually signs in as).
type googleIdentity struct {
	Name  string
	Email string
}

// The sign-in lives in the owner's persistent Chromium profile — the
// browser state the user created by signing in once via the /account
// live link — never in replayed cookies. Cookie replay into a fresh
// profile does NOT hold a Google session (live proof 2026-12-03:
// cookies 20 seconds old were rejected at accounts.google.com), so
// there is no seeding or injection anywhere in this file any more:
// the session launches on the profile, and the only check is asking
// Google itself (verifyGoogleSession, on a scratch tab to
// myaccount.google.com) whether that profile is signed in.
//
// What counts as "signed in" is Google's own answer on the account
// page, not a cookie read-back: myaccount.google.com showing the
// account (an email on the page) is signed in; accounts.google.com
// (the sign-in / account chooser) is signed out.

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
// in, on a scratch tab to myaccount.google.com — before the Meet tab
// ever loads. A cookie read-back cannot prove Google accepts the
// session, and the live session s-e034ad8b proved the difference: 14
// cookies "seeded and verified" in the tab, yet Google served the
// signed-out blocked page from the first observation and the sign-in
// dialog on a later re-entry. A signed-out verdict fails the launch
// fast and honestly instead of burning the whole join timeout on a gate
// that can never lift; an inconclusive check warns and lets the Meet
// flow — the ground truth — decide.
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
