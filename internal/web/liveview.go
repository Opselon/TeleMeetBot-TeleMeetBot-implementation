// Live view of a session's Meet tab (/live).
//
// The operator mints a link with /live in Telegram and opens it to watch
// the session's REAL Chromium Meet tab live — every frame is a screenshot
// captured from the actual session browser (CDP Page.captureScreenshot),
// never a staged, replayed or rebuilt UI. If the bot reloads the page,
// the viewer sees the reload happening; if a sign-in dialog appears, the
// viewer sees it and can complete it himself by clicking and typing into
// the live tab (same input-forwarding pattern as the retired add-profile
// link: the operator types his own password / 2FA there, it is never
// logged or stored).
//
// The view follows the whole session lifecycle: the link may be opened
// before the session starts (it waits, showing "no active session") or
// mid-session (it shows the current real state and keeps following it,
// including reloads and re-entry attempts).
//
// Real-page guarantee: nothing here caches a browser target. Every
// screenshot, click, keystroke and status read re-resolves the live Meet
// tab through the backend on THAT request (Manager.ActiveForOwner ->
// Session.meetTab), so a re-entry that closes the tab and opens a new one
// can never leave the viewer staring at a dead page: the next frame comes
// from the new tab. A frame that fails mid-navigation simply keeps the
// previous frame on screen (the page swaps images only on a successful
// fetch).
//
// Security, non-negotiable (same token pattern as the retired add-profile
// link):
//   - Token: 128-bit crypto-random, hex in the URL; only its SHA-256 is
//     stored. Short expiry: 30 minutes by default.
//   - One active link per user at a time.
//   - The token binds to the session it first finds; when THAT session
//     ends the link dies with it (410). A link opened before any session
//     starts stays unbound until a session appears.
//   - HTTPS only: plain HTTP (and a missing X-Forwarded-Proto: https
//     behind the TLS-terminating proxy) is refused.
//   - Interaction goes ONLY to the session's Meet tab: clicks and typing
//     never touch the media tab or any other tab, and there is no
//     navigation — the page cannot steer the browser anywhere.
//   - Keystrokes, passwords and cookie values are never logged: handlers
//     log only the token-hash prefix, the event kind and (for typing) the
//     character count. Screenshots are in-memory PNG bytes only; no frame
//     is ever written to disk.
package web

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Opselon/TeleMeetBot/internal/engine"
)

// DefaultLiveTTL is how long a generated link stays valid.
const DefaultLiveTTL = 30 * time.Minute

// liveMaxInputBytes bounds one input POST (typed text is capped at 512
// characters by the engine; this leaves room for the JSON envelope).
const liveMaxInputBytes = 8 << 10

// LiveSession is the session behind one link. Satisfied by an adapter
// over *engine.Session; tests use fakes.
type LiveSession interface {
	ID() string
	MeetURL() string
	// State returns the session's own state machine reading (state,
	// detail) — always available, no CDP involved.
	State() (state, detail string)
	MeetScreenshot() ([]byte, error)
	MeetClick(x, y float64) error
	MeetType(text string) error
	MeetPressKey(name string) error
	// MeetRead is the bot's own live reading of the Meet page
	// (classifier stage + visible controls).
	MeetRead() engine.MeetReading
}

// LiveBackend finds the running session for one owner.
type LiveBackend interface {
	ActiveForOwner(owner string) LiveSession
}

// engineLiveSession adapts *engine.Session to LiveSession.
type engineLiveSession struct {
	s *engine.Session
}

func (l engineLiveSession) ID() string { return string(l.s.ID) }
func (l engineLiveSession) MeetURL() string {
	return l.s.MeetURL
}
func (l engineLiveSession) State() (string, string) {
	st := l.s.Snapshot()
	return st.State, st.Detail
}
func (l engineLiveSession) MeetScreenshot() ([]byte, error) { return l.s.MeetScreenshot() }
func (l engineLiveSession) MeetClick(x, y float64) error    { return l.s.MeetClick(x, y) }
func (l engineLiveSession) MeetType(text string) error      { return l.s.MeetType(text) }
func (l engineLiveSession) MeetPressKey(name string) error  { return l.s.MeetPressKey(name) }
func (l engineLiveSession) MeetRead() engine.MeetReading    { return l.s.MeetRead() }

// engineLiveBackend adapts *engine.Manager to LiveBackend.
type engineLiveBackend struct {
	mgr *engine.Manager
}

func (b engineLiveBackend) ActiveForOwner(owner string) LiveSession {
	s := b.mgr.ActiveForOwner(owner)
	if s == nil {
		return nil
	}
	return engineLiveSession{s}
}

// NewEngineLiveBackend adapts the engine manager to the web service's
// backend interface. Main wires this; web tests use fakes.
func NewEngineLiveBackend(mgr *engine.Manager) LiveBackend {
	return engineLiveBackend{mgr: mgr}
}

// LiveService owns the one-time live-view links.
type LiveService struct {
	backend LiveBackend
	baseURL string
	log     Logger

	ttl time.Duration

	mu     sync.Mutex
	tokens map[string]*liveToken // keyed by token SHA-256 hex
	byUser map[int64]string      // userID -> token SHA-256 hex
}

type liveToken struct {
	userID     int64
	rawToken   string // in-memory only, never persisted or logged; needed to rebuild the URL on reuse
	hash       string // SHA-256 hex of the token (the token itself is never stored)
	hashPrefix string // first 8 chars of hash, for logs
	expiresAt  time.Time
	dead       bool
	// sessionID binds the link to the session it first found ("" =
	// unbound: no session had started yet). When the bound session ends,
	// the link dies with it.
	sessionID string
	timer     *time.Timer
}

// NewLiveService builds the service. baseURL must be the public https
// origin users open (e.g. https://googlemeet.legoten.com); an http base
// is refused so a link can never be generated over plain HTTP.
func NewLiveService(backend LiveBackend, baseURL string, log Logger) (*LiveService, error) {
	if backend == nil {
		return nil, errors.New("live view: backend is nil")
	}
	if log == nil {
		log = nopLogger{}
	}
	base := strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("live view: public base URL must be an https origin, got %q", baseURL)
	}
	return &LiveService{
		backend: backend,
		baseURL: base,
		log:     log,
		ttl:     DefaultLiveTTL,
		tokens:  map[string]*liveToken{},
		byUser:  map[int64]string{},
	}, nil
}

// ErrLiveLinkActive is returned by CreateLink when the user already has
// a live link: the existing link is returned alongside it.
var ErrLiveLinkActive = errors.New("live view: you already have an active link")

// CreateLink generates (or reuses, when one is still active) the link
// for userID. The returned URL is the only place the raw token exists;
// the service stores only its hash.
func (s *LiveService) CreateLink(userID int64) (string, time.Time, error) {
	if userID <= 0 {
		return "", time.Time{}, errors.New("live view: invalid user id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if hash, ok := s.byUser[userID]; ok {
		if tok, ok := s.tokens[hash]; ok && !tok.dead && time.Now().Before(tok.expiresAt) {
			s.log.Infof("[PIPELINE:liveview] user %d: reusing active link %s… (expires %s)", userID, tok.hashPrefix, tok.expiresAt.Format(time.RFC3339))
			return s.linkURL(tok), tok.expiresAt, ErrLiveLinkActive
		}
	}
	raw := make([]byte, 16) // 128 bits
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, fmt.Errorf("live view: generate token: %w", err)
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	tok := &liveToken{
		userID:     userID,
		rawToken:   hex.EncodeToString(raw),
		hash:       hash,
		hashPrefix: hash[:8],
		expiresAt:  time.Now().Add(s.ttl),
	}
	tok.timer = time.AfterFunc(s.ttl, func() { s.expire(hash, "expired") })
	s.tokens[hash] = tok
	s.byUser[userID] = hash
	s.log.Infof("[PIPELINE:liveview] user %d: link %s… created, valid until %s", userID, tok.hashPrefix, tok.expiresAt.Format(time.RFC3339))
	return s.linkURL(tok), tok.expiresAt, nil
}

func (s *LiveService) linkURL(tok *liveToken) string {
	// The raw token lives only in process memory (tok.rawToken) and in
	// the URL handed to the user; it is never persisted or logged.
	return s.baseURL + "/live?t=" + tok.rawToken
}

// lookup resolves the token from the request: missing/unknown -> 404,
// expired/used -> 410. It never logs the token itself.
func (s *LiveService) lookup(r *http.Request) (*liveToken, int) {
	raw := strings.TrimSpace(r.URL.Query().Get("t"))
	if raw == "" {
		return nil, http.StatusNotFound
	}
	rawBytes, err := hex.DecodeString(raw)
	if err != nil || len(rawBytes) != 16 {
		return nil, http.StatusNotFound
	}
	sum := sha256.Sum256(rawBytes)
	hash := hex.EncodeToString(sum[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	tok, ok := s.tokens[hash]
	if !ok {
		return nil, http.StatusNotFound
	}
	if tok.dead {
		return nil, http.StatusGone
	}
	if time.Now().After(tok.expiresAt) {
		// Lazy expiry: the timer normally handles this, but a request
		// racing it must see the same answer.
		go s.expire(hash, "expired")
		return nil, http.StatusGone
	}
	return tok, http.StatusOK
}

func liveHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self' blob:; connect-src 'self'")
	w.Header().Set("Cache-Control", "no-store")
}

// requireHTTPSLive refuses plain HTTP. Behind Caddy (TLS termination)
// the request arrives over loopback HTTP with X-Forwarded-Proto: https;
// a direct plain-HTTP hit has neither TLS nor that header.
func requireHTTPSLive(w http.ResponseWriter, r *http.Request) bool {
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		return true
	}
	http.Error(w, "this link must be opened over HTTPS", http.StatusUpgradeRequired)
	return false
}

// liveResolve finds the token's session, binding the token to it on
// first use. It re-resolves the session on EVERY call — the session (and
// its Meet tab) can be replaced by a re-entry between polls, so no
// result is ever cached. Caller holds s.mu; the backend call is a map
// scan, no CDP — the CDP calls happen in the handlers after unlock.
// Returns the session and a status: "ok", "nosession" (no session yet,
// token unbound), "ended" (the bound session is gone — the link dies
// with it).
func (s *LiveService) liveResolve(tok *liveToken) (LiveSession, string) {
	sess := s.backend.ActiveForOwner(fmt.Sprintf("%d", tok.userID))
	if sess == nil {
		if tok.sessionID != "" {
			return nil, "ended"
		}
		return nil, "nosession"
	}
	if tok.sessionID == "" {
		tok.sessionID = sess.ID()
		s.log.Infof("[PIPELINE:liveview] link %s…: bound to session %s", tok.hashPrefix, tok.sessionID)
	}
	if sess.ID() != tok.sessionID {
		return nil, "ended"
	}
	return sess, "ok"
}

// destroyLocked invalidates the token. Caller holds s.mu. Idempotent.
// The map entry is KEPT as a tombstone until the expiry timer fires: a
// dead link must still answer 410 "already used", not 404 "never
// existed".
func (s *LiveService) destroyLocked(tok *liveToken, reason string) {
	if tok.dead {
		return
	}
	tok.dead = true
	if s.byUser[tok.userID] == tok.hash {
		delete(s.byUser, tok.userID)
	}
	s.log.Infof("[PIPELINE:liveview] link %s…: destroyed (%s) for user %d", tok.hashPrefix, reason, tok.userID)
}

// expire destroys an expired (or otherwise dead) token from its timer.
// The tombstone stays in the map for a grace window so a late request
// still answers 410 instead of 404, then is dropped so the map does not
// grow forever.
func (s *LiveService) expire(hash, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if tok, ok := s.tokens[hash]; ok {
		s.destroyLocked(tok, reason)
		time.AfterFunc(5*time.Minute, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.tokens, hash)
		})
	}
}

// handlePage serves the live view page.
func (s *LiveService) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireHTTPSLive(w, r) {
		return
	}
	tok, code := s.lookup(r)
	if tok == nil {
		if code == http.StatusGone {
			liveHeaders(w)
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(liveDeadHTML("This link has expired, or the session it was watching has ended. Ask the bot in Telegram for a new one — /live.")))
			return
		}
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	_, status := s.liveResolve(tok)
	expiresIn := int(time.Until(tok.expiresAt).Seconds())
	if status == "ended" {
		s.destroyLocked(tok, "session ended")
		s.mu.Unlock()
		liveHeaders(w)
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write([]byte(liveDeadHTML("The session this link was watching has ended. Ask the bot in Telegram for a new one — /live.")))
		return
	}
	s.mu.Unlock()
	liveHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(livePageHTML(r.URL.Query().Get("t"), expiresIn, status == "nosession")))
}

// handleShot serves the live screenshot (PNG) of the session's Meet tab.
// The tab is re-resolved on every frame: a re-entry that replaced the
// tab is followed, never a stale target. A frame that fails (tab
// mid-reload, no tab yet) answers 502/404 and the page keeps showing
// the last good frame.
func (s *LiveService) handleShot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireHTTPSLive(w, r) {
		return
	}
	tok, code := s.lookup(r)
	if tok == nil {
		w.WriteHeader(code)
		return
	}
	s.mu.Lock()
	sess, status := s.liveResolve(tok)
	if status == "ended" {
		s.destroyLocked(tok, "session ended")
		s.mu.Unlock()
		w.WriteHeader(http.StatusGone)
		return
	}
	s.mu.Unlock()
	if sess == nil {
		// No session yet (unbound link): the page keeps polling.
		w.WriteHeader(http.StatusNotFound)
		return
	}
	shot, err := sess.MeetScreenshot()
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	liveHeaders(w)
	w.Header().Set("Content-Type", "image/png")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(shot)
}

// liveStatus is the JSON the page polls for the stage panel.
type liveStatus struct {
	State        string   `json:"state"`
	Detail       string   `json:"detail"`
	MeetStage    string   `json:"meet_stage"`
	MeetInfo     string   `json:"meet_info"`
	Elements     []string `json:"elements"`
	ElementsOK   bool     `json:"elements_ok"`
	SessionID    string   `json:"session_id"`
	MeetURL      string   `json:"meet_url"`
	ExpiresInSec int      `json:"expires_in_secs"`
}

// handleStatus reports what the bot currently sees: the session state
// machine (always available, no CDP) plus the bot's own live reading of
// the Meet page (classifier stage + visible controls, best effort — a
// read that times out while the join loop holds the page reports
// elements_ok=false instead of stalling the poll).
func (s *LiveService) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireHTTPSLive(w, r) {
		return
	}
	tok, code := s.lookup(r)
	if tok == nil {
		w.WriteHeader(code)
		return
	}
	s.mu.Lock()
	sess, status := s.liveResolve(tok)
	expiresIn := int(time.Until(tok.expiresAt).Seconds())
	if status == "ended" {
		s.destroyLocked(tok, "session ended")
		s.mu.Unlock()
		w.WriteHeader(http.StatusGone)
		return
	}
	s.mu.Unlock()
	if sess == nil {
		liveHeaders(w)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(liveStatus{State: "no_session", Detail: "No session is running yet.", ExpiresInSec: expiresIn})
		return
	}
	state, detail := sess.State()
	reading := sess.MeetRead()
	liveHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(liveStatus{
		State:        state,
		Detail:       detail,
		MeetStage:    reading.Stage,
		MeetInfo:     reading.Info,
		Elements:     reading.Elements,
		ElementsOK:   reading.OK,
		SessionID:    sess.ID(),
		MeetURL:      sess.MeetURL(),
		ExpiresInSec: expiresIn,
	})
}

// liveInput is the forwarded-input envelope. Text is NEVER logged:
// only the kind and (for typing) the character count reach the logs.
// Click coordinates are viewport pixels in the Meet tab (the page scales
// displayed-image coordinates to screenshot pixels).
type liveInput struct {
	Kind string  `json:"kind"` // "click" | "type" | "key"
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Text string  `json:"text"`
	Key  string  `json:"key"`
}

// handleInput forwards one click / typing / control key to the session's
// Meet tab — and to that tab only. There is no navigation: the page
// cannot steer the browser anywhere.
func (s *LiveService) handleInput(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireHTTPSLive(w, r) {
		return
	}
	tok, code := s.lookup(r)
	if tok == nil {
		w.WriteHeader(code)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, liveMaxInputBytes))
	if err != nil {
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	var in liveInput
	if err := json.Unmarshal(body, &in); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	sess, status := s.liveResolve(tok)
	if status == "ended" {
		s.destroyLocked(tok, "session ended")
		s.mu.Unlock()
		w.WriteHeader(http.StatusGone)
		return
	}
	s.mu.Unlock()
	if sess == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// Log the kind only — never coordinates' meaning, never text, never
	// the key's identity beyond its class (a password's Enter is still
	// just "key").
	switch in.Kind {
	case "click":
		s.log.Infof("[PIPELINE:liveview] link %s…: input click", tok.hashPrefix)
		err = sess.MeetClick(in.X, in.Y)
	case "type":
		n := len([]rune(in.Text))
		s.log.Infof("[PIPELINE:liveview] link %s…: input type (%d chars)", tok.hashPrefix, n)
		err = sess.MeetType(in.Text)
	case "key":
		s.log.Infof("[PIPELINE:liveview] link %s…: input key", tok.hashPrefix)
		err = sess.MeetPressKey(in.Key)
	default:
		http.Error(w, "unknown input kind", http.StatusBadRequest)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	liveHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// liveDeadHTML renders the expired/ended page.
func liveDeadHTML(msg string) string {
	return `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Link expired — TeleMeetBot</title><style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:#0f172a;color:#f8fafc;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;padding:1rem}
.card{background:#1e293b;border:1px solid #475569;border-radius:12px;padding:2rem;max-width:480px;width:100%;text-align:center}
h1{font-size:1.3rem} p{color:#94a3b8;line-height:1.5}
</style></head><body><div class="card"><h1>🔗 This link is no longer valid</h1><p>` + templateEscape(msg) + `</p></div></body></html>`
}

// livePageHTML renders the live view page. The token is embedded once
// (HTML-escaped). Screenshots are fetched as blobs every 1.5s and the
// image is swapped only on a successful fetch, so a reload or a
// re-entry never blanks the view — the last real frame stays until the
// next real frame arrives. Status polls every 2s. Clicks are scaled from
// displayed size to screenshot (viewport) size.
func livePageHTML(token string, expiresIn int, noSession bool) string {
	t := templateEscape(token)
	mins := expiresIn / 60
	secs := expiresIn % 60
	waitNote := ""
	if noSession {
		waitNote = `<div class="card"><div id="waiting">⏳ No session is running yet — start one from Telegram and this page will follow it live.</div></div>`
	}
	return `<!DOCTYPE html>
<html lang="fa" dir="rtl"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Live view — TeleMeetBot</title><style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,Tahoma,sans-serif;background:#0f172a;color:#f8fafc;margin:0;padding:1rem}
.wrap{max-width:900px;margin:0 auto}
h1{font-size:1.2rem;margin:.2rem 0}
p{color:#94a3b8;line-height:1.6;font-size:.95rem}
.card{background:#1e293b;border:1px solid #334155;border-radius:12px;padding:1rem;margin:.75rem 0}
#scr{width:100%;border-radius:8px;border:1px solid #475569;cursor:pointer;display:block;background:#020617;min-height:200px}
.row{display:flex;gap:.5rem;flex-wrap:wrap;align-items:center}
input[type=text]{flex:1;min-width:200px;padding:.6rem .8rem;border-radius:8px;border:1px solid #475569;background:#0f172a;color:#f8fafc;font-size:1rem}
button{padding:.6rem 1rem;border-radius:8px;border:1px solid #475569;background:#334155;color:#f8fafc;font-size:.95rem;cursor:pointer}
button.primary{background:#2563eb;border-color:#2563eb}
#state{font-weight:600}
#detail{color:#cbd5e1}
#elements{margin:.5rem 0 0;padding-right:1.2rem;color:#cbd5e1;font-size:.92rem;line-height:1.7}
#elements li{margin:.1rem 0}
.ok{color:#4ade80}.warn{color:#fbbf24}.bad{color:#f87171}
small{color:#64748b}
.mono{font-family:monospace;font-size:.85rem;direction:ltr;text-align:left}
</style></head><body><div class="wrap">
<h1>🔴 مشاهده زنده — مرورگر سشن</h1>
<p>این تصویرِ زنده‌ی تبِ Meet در مرورگر سرور است — همان صفحه‌ی واقعی که ربات می‌بیند. روی تصویر کلیک کنید تا دکمه‌ها را خودتان بزنید (Join now / Ask to join / Continue as guest). اگر صفحه‌ی ورود گوگل آمد، روی فیلد کلیک کنید و اینجا تایپ کنید. اعتبار لینک حدود ` + fmt.Sprintf("%d:%02d", mins, secs) + ` دقیقه است و با پایان سشن می‌میرد.</p>
<p><small>This is the live Meet tab of the session's server browser — the real page the bot sees. Click the image to press buttons yourself. If a Google sign-in appears, click the field, then type here. Valid for about ` + fmt.Sprintf("%d:%02d", mins, secs) + ` minutes; dies when the session ends.</small></p>
<div class="card"><div id="state" class="warn">⏳ Connecting…</div><div id="detail"></div></div>
<div class="card"><div><b>ربات چه می‌بیند — What the bot sees</b></div><div id="meetstage" class="mono"></div><ul id="elements"></ul></div>
` + waitNote + `
<div class="card"><img id="scr" alt="Session browser — live view"></div>
<div class="card"><div class="row">
<input id="txt" type="text" autocomplete="off" autocapitalize="off" spellcheck="false" placeholder="Type here — goes to the Meet tab">
<button class="primary" id="send">Type ⌨️</button>
<button id="enter">Enter ↵</button><button id="tab">Tab ↹</button><button id="bksp">⌫</button>
</div><p><small>اول روی فیلد در تصویر کلیک کنید، بعد اینجا تایپ کنید و Type را بزنید. رمز عبور شما فقط داخل همین مرورگر تایپ می‌شود؛ هیچ‌جا ذخیره یا ثبت نمی‌شود.</small></p></div>
</div>
<script>
const T = "` + t + `";
const img = document.getElementById('scr');
const stateEl = document.getElementById('state');
const detailEl = document.getElementById('detail');
const stageEl = document.getElementById('meetstage');
const elsEl = document.getElementById('elements');
const txt = document.getElementById('txt');
let done = false;
let curURL = null;
async function shot(){
  if(done) return;
  try{
    const r = await fetch('/live/shot?t='+encodeURIComponent(T)+'&n='+Date.now());
    if(!r.ok){ if(r.status === 410){ end('🔴 Session ended — ask the bot for a new link with /live.'); } return; }
    const b = await r.blob();
    const u = URL.createObjectURL(b);
    img.src = u;
    if(curURL) URL.revokeObjectURL(curURL);
    curURL = u;
  }catch(e){}
}
async function poll(){
  if(done) return;
  try{
    const r = await fetch('/live/status?t='+encodeURIComponent(T));
    if(r.status === 410){ end('🔴 Session ended — ask the bot for a new link with /live.'); return; }
    if(!r.ok) return;
    const j = await r.json();
    if(j.state === 'no_session'){
      stateEl.textContent = '⏳ No session is running yet — start one from Telegram and this page will follow it live.';
      stateEl.className = 'warn';
      detailEl.textContent = '';
      stageEl.textContent = '';
      elsEl.innerHTML = '';
      return;
    }
    stateEl.textContent = '🟢 ' + j.state + (j.session_id ? ' — session ' + j.session_id : '');
    stateEl.className = j.state === 'error' ? 'bad' : 'ok';
    detailEl.textContent = j.detail || '';
    stageEl.textContent = j.meet_stage ? ('Meet: ' + j.meet_stage + (j.meet_info ? ' — ' + j.meet_info : '')) : '';
    elsEl.innerHTML = '';
    if(j.elements_ok === false){
      const li = document.createElement('li');
      li.textContent = '… reading the page (the join loop is holding it right now)';
      elsEl.appendChild(li);
    } else {
      (j.elements || []).forEach(function(e){
        const li = document.createElement('li');
        li.textContent = e;
        elsEl.appendChild(li);
      });
      if(!(j.elements || []).length){
        const li = document.createElement('li');
        li.textContent = 'No buttons or fields detected on the page right now.';
        elsEl.appendChild(li);
      }
    }
  }catch(e){}
}
function end(msg){
  done = true;
  stateEl.textContent = msg;
  stateEl.className = 'bad';
}
async function send(kind, extra){
  try{
    const r = await fetch('/live/input?t='+encodeURIComponent(T), {method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify(Object.assign({kind}, extra||{}))});
    if(r.status === 410){ end('🔴 Session ended — ask the bot for a new link with /live.'); }
  }catch(e){}
}
img.addEventListener('click', e => {
  const r = img.getBoundingClientRect();
  const sx = img.naturalWidth / r.width, sy = img.naturalHeight / r.height;
  send('click', {x: (e.clientX - r.left) * sx, y: (e.clientY - r.top) * sy});
});
document.getElementById('send').addEventListener('click', () => { if(txt.value){ send('type', {text: txt.value}); txt.value=''; txt.focus(); } });
txt.addEventListener('keydown', e => { if(e.key === 'Enter'){ e.preventDefault(); if(txt.value){ send('type', {text: txt.value}); txt.value=''; } else { send('key', {key:'Enter'}); } } });
document.getElementById('enter').addEventListener('click', () => send('key', {key:'Enter'}));
document.getElementById('tab').addEventListener('click', () => send('key', {key:'Tab'}));
document.getElementById('bksp').addEventListener('click', () => send('key', {key:'Backspace'}));
setInterval(shot, 1500); setInterval(poll, 2000); shot(); poll();
</script></body></html>`
}
