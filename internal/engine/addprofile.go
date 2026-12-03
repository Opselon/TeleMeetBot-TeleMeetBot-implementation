// Live "add profile" sign-in (see internal/web/addprofile.go for the HTTP
// side). The user opens a one-time link, sees this server's Chromium live,
// and signs into Google himself inside that browser. The browser runs on
// the owner's PERSISTENT profile (<ProfileDir>/<owner>/): the sign-in
// the user performs IS the profile — on success the browser simply
// closes and the profile dir is kept, and every later session launches
// on that same directory. Nothing is exported: cookie replay into a
// fresh profile does not hold a Google session (live proof 2026-12-03),
// so there is no cookie string, no jar write, and no seeding anywhere
// in this flow.
//
// If the profile is already signed in when the link opens,
// CheckSignedIn fires immediately and the flow completes: that is a
// genuine earlier sign-in in this same profile, not a stale replay —
// nothing is seeded into the browser, so there is no export that can
// fake it. (The old re-add trap was a seeded jar being read back and
// exported as a "fresh" sign-in; with no seeding, the trap cannot
// occur.) The user signs in for real the first time: he must type his
// email + password (and 2FA if prompted) himself.
//
// Nothing here ever reads, logs or stores a password or a cookie value:
// CheckSignedIn looks only at cookie NAMES and expiry, identity comes
// from the account page's own displayed identity, and TypeText forwards
// keystrokes to Chromium without recording them.
package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

// AddProfileStartURL is the Google sign-in page the live browser opens.
const AddProfileStartURL = "https://accounts.google.com/"

// addProfileMaxTypeLen bounds one forwarded typing burst: a password is
// tens of characters, and an unbounded burst would let one request stall
// the browser with thousands of synthetic key events.
const addProfileMaxTypeLen = 512

// ErrAddProfileBusy is returned when the owner already has a live session.
// The flow replaces the stored jar on completion, and doing that under a
// live session would leave the user unsure which profile the session runs
// under — so refuse honestly and ask him to stop the session first.
var ErrAddProfileBusy = errors.New("a session is already running for this user; stop it before adding a Google profile")

// ErrAddProfileNoProfile is returned when the engine has no browser
// configured at all (no Chromium binary could be resolved).
var ErrAddProfileNoProfile = errors.New("browser unavailable: cannot start the sign-in browser")

// AddProfileIdentity is the signed-in identity as Google itself displays
// it on the account page. Best effort: Name/Email are empty when Google
// shows no readable identity, while SignedIn (cookie-proved) stays the
// ground truth.
type AddProfileIdentity struct {
	SignedIn bool
	Name     string
	Email    string
}

// AddProfileSession is one live sign-in browser: a dedicated Chromium on
// the owner's persistent profile with a single accounts.google.com tab.
// All methods are safe for concurrent use from HTTP handlers; Close is
// idempotent and must be called when the flow ends for any reason
// (success, expiry, abort) so no browser outlives its link — and so the
// profile lock it holds is released.
type AddProfileSession struct {
	mu      sync.Mutex
	browser *rod.Browser
	release func()
	page    *rod.Page
	// profileDir is the persistent user-data-dir this session signs
	// into (<ProfileDir>/<owner>/). It is kept on Close: the sign-in
	// lives in it.
	profileDir string
	// mgr + owner release the profile lock in Close. Nil in tests
	// that build the struct directly (Close then just closes).
	mgr    *Manager
	owner  string
	closed bool
}

// ProfileDir reports the Chromium user-data-dir this session signed into:
// the owner's persistent profile directory.
func (s *AddProfileSession) ProfileDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.profileDir
}

// StartAddProfile launches the live sign-in browser for owner (the
// Telegram user id) on the owner's persistent profile. The caller owns
// the session and must Close it.
func (m *Manager) StartAddProfile(ctx context.Context, owner string) (*AddProfileSession, error) {
	clean := m.cleanProfileOwner(owner)
	if clean == "" {
		return nil, errors.New("add-profile: empty owner")
	}
	// A running session owns this user's profile: Chromium locks the
	// dir, so opening it a second time cannot work — refuse honestly
	// and ask him to stop the session first.
	for _, s := range m.Active() {
		if s.owner == clean {
			return nil, ErrAddProfileBusy
		}
	}
	// Mirror rule: a second sign-in browser for the same owner is
	// refused too (one live link per user is enforced by the web
	// service as well; this is the engine's own lock).
	if !m.registerAddProfile(clean) {
		return nil, ErrAddProfileBusy
	}
	profileDir := m.PersistentProfileDir(clean)
	if profileDir == "" {
		m.unregisterAddProfile(clean)
		return nil, fmt.Errorf("%w: persistent profiles are disabled (browser.profile_dir)", ErrAddProfileNoProfile)
	}
	opts := launchOptions{browser: m.browserCfg, meet: m.meetCfg, forMeet: false, userData: profileDir, keepUserData: true}
	m.applyMediaEgress(&opts)

	b, release, err := m.launch(opts)
	if err != nil {
		m.unregisterAddProfile(clean)
		return nil, fmt.Errorf("%w: %w", ErrAddProfileNoProfile, err)
	}
	sess := &AddProfileSession{browser: b, release: release, profileDir: profileDir, mgr: m, owner: clean}
	if err := sess.open(ctx); err != nil {
		sess.Close()
		return nil, err
	}
	m.log.Infof("[PIPELINE:addprofile] sign-in browser started for owner %q on persistent profile %s", clean, profileDir)
	return sess, nil
}

// open creates the sign-in tab and navigates it to accounts.google.com.
func (s *AddProfileSession) open(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	page, err := s.browser.Page(proto.TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		return fmt.Errorf("open sign-in tab: %w", err)
	}
	s.page = page
	if err := page.Context(ctx).Navigate(AddProfileStartURL); err != nil {
		return fmt.Errorf("navigate to Google sign-in: %w", err)
	}
	// Google's sign-in page is heavy; WaitLoad can time out on a slow
	// link while the page is still usable. The screenshot loop is the
	// real readiness signal, so a timeout here is not fatal.
	_ = page.Timeout(60 * time.Second).WaitLoad()
	return nil
}

// Screenshot returns the current sign-in tab as a PNG.
func (s *AddProfileSession) Screenshot() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.page == nil {
		return nil, errors.New("add-profile: browser closed")
	}
	shot, err := s.page.Screenshot(false, &proto.PageCaptureScreenshot{Format: proto.PageCaptureScreenshotFormatPng})
	if err != nil {
		return nil, fmt.Errorf("capture sign-in screen: %w", err)
	}
	return shot, nil
}

// Click forwards a mouse click at viewport coordinates (x, y).
func (s *AddProfileSession) Click(x, y float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.page == nil {
		return errors.New("add-profile: browser closed")
	}
	if x < 0 || y < 0 || x > 10000 || y > 10000 {
		return errors.New("add-profile: click coordinates out of range")
	}
	if err := s.page.Mouse.MoveTo(proto.Point{X: x, Y: y}); err != nil {
		return fmt.Errorf("move mouse: %w", err)
	}
	if err := s.page.Mouse.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return fmt.Errorf("click: %w", err)
	}
	return nil
}

// TypeText forwards typed text to the focused element — keystroke by
// keystroke, never logged, never stored. The text lives only in this
// call's argument and in Chromium's input pipeline.
func (s *AddProfileSession) TypeText(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.page == nil {
		return errors.New("add-profile: browser closed")
	}
	runes := []rune(text)
	if len(runes) == 0 {
		return errors.New("add-profile: nothing to type")
	}
	if len(runes) > addProfileMaxTypeLen {
		return fmt.Errorf("add-profile: text too long (%d characters, max %d)", len(runes), addProfileMaxTypeLen)
	}
	keys := make([]input.Key, 0, len(runes))
	for _, r := range runes {
		keys = append(keys, input.Key(r))
	}
	if err := s.page.Keyboard.Type(keys...); err != nil {
		return fmt.Errorf("type text: %w", err)
	}
	return nil
}

// addProfileKeys maps the named keys the page may forward.
var addProfileKeys = map[string]input.Key{
	"Enter":      input.Enter,
	"Tab":        input.Tab,
	"Backspace":  input.Backspace,
	"Escape":     input.Escape,
	"ArrowDown":  input.ArrowDown,
	"ArrowUp":    input.ArrowUp,
	"ArrowLeft":  input.ArrowLeft,
	"ArrowRight": input.ArrowRight,
}

// PressKey forwards one named control key (Enter, Tab, Backspace,
// Escape, arrows). Anything else is rejected: the page only ever needs
// these to complete a Google sign-in.
func (s *AddProfileSession) PressKey(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.page == nil {
		return errors.New("add-profile: browser closed")
	}
	key, ok := addProfileKeys[name]
	if !ok {
		return fmt.Errorf("add-profile: unsupported key %q", name)
	}
	if err := s.page.Keyboard.Press(key); err != nil {
		return fmt.Errorf("press key: %w", err)
	}
	return nil
}

// CheckSignedIn reports whether the live browser now holds a Google
// session. Detection is by cookie presence only (SID + a corroborating
// session cookie, all unexpired) — never by reading anything the user
// typed. Identity is Google's own displayed identity on the account
// page, best effort.
func (s *AddProfileSession) CheckSignedIn() (AddProfileIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.page == nil {
		return AddProfileIdentity{}, errors.New("add-profile: browser closed")
	}
	cookies, err := s.page.Cookies([]string{"https://accounts.google.com", "https://google.com"})
	if err != nil {
		return AddProfileIdentity{}, fmt.Errorf("read Google cookies: %w", err)
	}
	signedIn := addProfileCookiesSignedIn(cookies, time.Now())
	if !signedIn {
		return AddProfileIdentity{SignedIn: false}, nil
	}
	ident := AddProfileIdentity{SignedIn: true}
	if name, email := s.readIdentityLocked(); email != "" || name != "" {
		ident.Name, ident.Email = name, email
	}
	return ident, nil
}

// addProfileCookiesSignedIn is the pure cookie test: SID present and
// unexpired plus at least one corroborating session cookie. Only names
// and expiry are inspected — values are never read here.
func addProfileCookiesSignedIn(cookies []*proto.NetworkCookie, now time.Time) bool {
	sidOK := false
	corroborated := false
	for _, c := range cookies {
		if c == nil || strings.TrimSpace(c.Name) == "" {
			continue
		}
		if cookieExpired(c, now) {
			continue
		}
		domain := strings.ToLower(strings.TrimPrefix(c.Domain, "."))
		if domain != "google.com" && domain != "accounts.google.com" && domain != "meet.google.com" {
			continue
		}
		switch c.Name {
		case "SID":
			sidOK = true
		case "HSID", "SSID", "SAPISID", "APISID", "__Secure-1PSID", "__Secure-3PSID":
			corroborated = true
		}
	}
	return sidOK && corroborated
}

var addProfileEmailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)

// readIdentityLocked reads the signed-in identity Google displays on
// the account page. Caller holds s.mu. It inspects only the page's own
// rendered account chip — never form fields, never typed input.
func (s *AddProfileSession) readIdentityLocked() (name, email string) {
	res, err := s.page.Timeout(10 * time.Second).Eval(`() => {
		const el = document.querySelector('[data-email]') || document.querySelector('header') || document.body;
		return el ? el.innerText.slice(0, 2000) : '';
	}`)
	if err != nil || res == nil {
		return "", ""
	}
	raw := res.Value.Str()
	if m := addProfileEmailRe.FindString(raw); m != "" {
		email = m
	}
	// The account chip usually renders "Name\nemail": take the line
	// above the email as the display name when it looks like one.
	lines := strings.Split(raw, "\n")
	for i, ln := range lines {
		ln = strings.TrimSpace(ln)
		if strings.Contains(ln, email) && email != "" && i > 0 {
			if cand := strings.TrimSpace(lines[i-1]); cand != "" && len(cand) < 100 && !strings.Contains(cand, "@") {
				name = cand
			}
			break
		}
	}
	return name, email
}

// Close destroys the live browser: the tab and the Chromium process.
// Idempotent; safe to call from the expiry sweeper and the HTTP
// handlers alike. The persistent profile is KEPT — closing the browser
// is what commits the sign-in to disk; deleting the dir would destroy
// it. Close also releases the profile lock so a later session (or a
// fresh sign-in link) can open the profile.
func (s *AddProfileSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.page != nil {
		_ = s.page.Close()
		s.page = nil
	}
	if s.release != nil {
		s.release()
	}
	if s.mgr != nil && s.owner != "" {
		s.mgr.unregisterAddProfile(s.owner)
	}
	return nil
}
