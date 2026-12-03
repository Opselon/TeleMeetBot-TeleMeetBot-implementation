// Live "add profile" link (the primary signed-in path; manual cookie
// export stays only as a fallback in /account).
//
// Flow: the user taps "Add Google profile (live link)" in /account, the
// bot generates a single-use link
// https://<public-base>/auth/add-profile?t=<token> and sends it in
// Telegram. The page shows the server Chromium's LIVE screen (screenshots
// polled from the engine's dedicated sign-in browser) and forwards the
// user's clicks/typing to it, so he signs into Google himself inside the
// server's browser — on his PERSISTENT profile, so the sign-in IS the
// profile. The bot detects success by cookie presence (SID +
// corroborator), closes the browser (the profile dir is kept),
// kills the link and tells him in Telegram who he signed in as.
// Nothing is exported: there is no cookie jar any more, and the sign-in
// cannot be faked by a replay — the browser holds only what the user
// typed into it. If the profile is already signed in when the link
// opens, success is detected on the first poll.
//
// Security, non-negotiable:
//   - Token: 128-bit crypto-random, hex in the URL; only its SHA-256 is
//     stored. Single-use: it dies on completion, cancel or expiry.
//   - Short expiry: 15 minutes by default.
//   - HTTPS only: plain HTTP (and a missing X-Forwarded-Proto: https
//     behind the TLS-terminating proxy) is refused. The bot's own server
//     listens on loopback; Caddy terminates TLS in front of it.
//   - The live browser is destroyed when the flow ends for ANY reason;
//     the persistent profile directory is kept (it IS the sign-in).
//   - Keystrokes, passwords and cookie VALUES are never logged: handlers
//     log only the token-hash prefix, the event kind and (for typing) the
//     character count. No cookie values ever leave the browser: there
//     is no export, and onCompleted carries only the identity.
//   - One active link per user at a time; per-user profile isolation is
//     the engine's (one Chromium user-data-dir per Telegram user id).
package web

import (
	"context"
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

// DefaultAddProfileTTL is how long a generated link stays valid.
const DefaultAddProfileTTL = 15 * time.Minute

// addProfileMaxInputBytes bounds one input POST (typed text is capped at
// 512 characters by the engine; this leaves room for the JSON envelope).
const addProfileMaxInputBytes = 8 << 10

// AddProfileIdentity is the signed-in identity as Google displays it.
// Best effort: Name/Email may be empty while SignedIn is true.
type AddProfileIdentity struct {
	SignedIn bool
	Name     string
	Email    string
}

// AddProfileSession is the live sign-in browser behind one link.
// Satisfied by *engine.AddProfileSession (via engineSession below) and by
// fakes in tests.
type AddProfileSession interface {
	Screenshot() ([]byte, error)
	Click(x, y float64) error
	TypeText(text string) error
	PressKey(name string) error
	CheckSignedIn() (AddProfileIdentity, error)
	Close() error
}

// AddProfileBackend starts a live sign-in browser for one owner.
type AddProfileBackend interface {
	StartAddProfile(ctx context.Context, owner string) (AddProfileSession, error)
}

// engineSession adapts *engine.AddProfileSession to AddProfileSession
// (the engine reports identity as its own struct).
type engineSession struct {
	*engine.AddProfileSession
}

func (s engineSession) CheckSignedIn() (AddProfileIdentity, error) {
	id, err := s.AddProfileSession.CheckSignedIn()
	return AddProfileIdentity{SignedIn: id.SignedIn, Name: id.Name, Email: id.Email}, err
}

// engineBackend adapts *engine.Manager to AddProfileBackend.
type engineBackend struct {
	mgr *engine.Manager
}

func (b engineBackend) StartAddProfile(ctx context.Context, owner string) (AddProfileSession, error) {
	s, err := b.mgr.StartAddProfile(ctx, owner)
	if err != nil {
		return nil, err
	}
	return engineSession{s}, nil
}

// NewEngineAddProfileBackend adapts the engine manager to the web
// service's backend interface. Main wires this; web tests use fakes.
func NewEngineAddProfileBackend(mgr *engine.Manager) AddProfileBackend {
	return engineBackend{mgr: mgr}
}

// AddProfileCompletedFunc runs when a sign-in succeeds: the caller
// notifies the user in Telegram. Only the identity travels here —
// the sign-in itself stays in the persistent profile on disk, and no
// cookie values are ever exported or logged.
type AddProfileCompletedFunc func(userID int64, name, email string)

// AddProfileService owns the one-time links and their browsers.
type AddProfileService struct {
	backend     AddProfileBackend
	baseURL     string
	log         Logger
	onCompleted AddProfileCompletedFunc

	ttl time.Duration

	mu     sync.Mutex
	tokens map[string]*addProfileToken // keyed by token SHA-256 hex
	byUser map[int64]string            // userID -> token SHA-256 hex
}

type addProfileToken struct {
	userID     int64
	rawToken   string // in-memory only, never persisted or logged; needed to rebuild the URL on reuse
	hash       string // SHA-256 hex of the token (the token itself is never stored)
	hashPrefix string // first 8 chars of hash, for logs
	expiresAt  time.Time
	used       bool
	dead       bool // browser closed + token invalidated (completed/cancelled/expired)

	session AddProfileSession
	started bool
	timer   *time.Timer
	once    sync.Once // completion finalization runs exactly once
}

// NewAddProfileService builds the service. baseURL must be the public
// https origin users open (e.g. https://googlemeet.legoten.com); an
// http base is refused so a link can never be generated over plain HTTP.
func NewAddProfileService(backend AddProfileBackend, baseURL string, log Logger, onCompleted AddProfileCompletedFunc) (*AddProfileService, error) {
	if backend == nil {
		return nil, errors.New("add-profile: backend is nil")
	}
	if onCompleted == nil {
		return nil, errors.New("add-profile: onCompleted is nil")
	}
	if log == nil {
		log = nopLogger{}
	}
	base := strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("add-profile: public base URL must be an https origin, got %q", baseURL)
	}
	return &AddProfileService{
		backend:     backend,
		baseURL:     base,
		log:         log,
		onCompleted: onCompleted,
		ttl:         DefaultAddProfileTTL,
		tokens:      map[string]*addProfileToken{},
		byUser:      map[int64]string{},
	}, nil
}

// ErrAddProfileLinkActive is returned by CreateLink when the user already
// has a live link: the existing link is returned alongside it.
var ErrAddProfileLinkActive = errors.New("add-profile: you already have an active link")

// CreateLink generates (or reuses, when one is still active) the
// one-time link for userID. The returned URL is the only place the
// raw token exists; the service stores only its hash.
func (s *AddProfileService) CreateLink(userID int64) (string, time.Time, error) {
	if userID <= 0 {
		return "", time.Time{}, errors.New("add-profile: invalid user id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if hash, ok := s.byUser[userID]; ok {
		if tok, ok := s.tokens[hash]; ok && !tok.used && !tok.dead && time.Now().Before(tok.expiresAt) {
			s.log.Infof("[PIPELINE:addprofile] user %d: reusing active link %s… (expires %s)", userID, tok.hashPrefix, tok.expiresAt.Format(time.RFC3339))
			return s.linkURL(tok), tok.expiresAt, ErrAddProfileLinkActive
		}
	}
	raw := make([]byte, 16) // 128 bits
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, fmt.Errorf("add-profile: generate token: %w", err)
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	tok := &addProfileToken{
		userID:     userID,
		rawToken:   hex.EncodeToString(raw),
		hash:       hash,
		hashPrefix: hash[:8],
		expiresAt:  time.Now().Add(s.ttl),
	}
	tok.timer = time.AfterFunc(s.ttl, func() { s.expire(hash, "expired") })
	s.tokens[hash] = tok
	s.byUser[userID] = hash
	s.log.Infof("[PIPELINE:addprofile] user %d: link %s… created, valid until %s", userID, tok.hashPrefix, tok.expiresAt.Format(time.RFC3339))
	return s.linkURL(tok), tok.expiresAt, nil
}

func (s *AddProfileService) linkURL(tok *addProfileToken) string {
	// The raw token lives only in process memory (tok.rawToken) and in
	// the URL handed to the user; it is never persisted or logged.
	return s.baseURL + "/auth/add-profile?t=" + tok.rawToken
}

// lookup resolves the token from the request: missing/unknown -> 404,
// expired/used -> 410. It never logs the token itself.
func (s *AddProfileService) lookup(r *http.Request) (*addProfileToken, int) {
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
	if tok.dead || tok.used {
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

// requireHTTPS refuses plain HTTP. Behind Caddy (TLS termination) the
// request arrives over loopback HTTP with X-Forwarded-Proto: https; a
// direct plain-HTTP hit has neither TLS nor that header.
func requireHTTPS(w http.ResponseWriter, r *http.Request) bool {
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		return true
	}
	http.Error(w, "this link must be opened over HTTPS", http.StatusUpgradeRequired)
	return false
}

func addProfileHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src 'self'; connect-src 'self'")
	w.Header().Set("Cache-Control", "no-store")
}

// startLocked launches the sign-in browser on first use (lazy: a link
// the user never opens costs no browser). Caller holds s.mu.
func (s *AddProfileService) startLocked(tok *addProfileToken) error {
	if tok.started {
		return nil
	}
	owner := fmt.Sprintf("%d", tok.userID)
	sess, err := s.backend.StartAddProfile(context.Background(), owner)
	if err != nil {
		return err
	}
	tok.session = sess
	tok.started = true
	s.log.Infof("[PIPELINE:addprofile] link %s…: sign-in browser started for user %d", tok.hashPrefix, tok.userID)
	return nil
}

// destroyLocked closes the browser and invalidates the token. Caller
// holds s.mu. Idempotent. The map entry is KEPT as a tombstone until
// the expiry timer fires (see expire): a completed/cancelled link must
// still answer 410 "already used", not 404 "never existed".
func (s *AddProfileService) destroyLocked(tok *addProfileToken, reason string) {
	if tok.dead {
		return
	}
	tok.dead = true
	if tok.session != nil {
		_ = tok.session.Close()
		tok.session = nil
	}
	if s.byUser[tok.userID] == tok.hash {
		delete(s.byUser, tok.userID)
	}
	s.log.Infof("[PIPELINE:addprofile] link %s…: destroyed (%s) for user %d", tok.hashPrefix, reason, tok.userID)
}

// expire destroys an expired (or otherwise dead) token from its timer.
// The tombstone stays in the map for a grace window so a late request
// still answers 410 "already used/expired" instead of 404, then is
// dropped so the map does not grow forever.
func (s *AddProfileService) expire(hash, reason string) {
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

// checkCompletionLocked asks the live browser whether Google now holds a
// session. On success it finalizes exactly once: kill the link, close
// the browser (keeping the profile dir — the profile IS the sign-in),
// notify via onCompleted (async — the HTTP response must not wait on
// Telegram). Caller holds s.mu; the browser calls happen under it, but
// CheckSignedIn is a single cheap CDP round trip, not the screenshot
// stream.
func (s *AddProfileService) checkCompletionLocked(tok *addProfileToken) (signedIn bool, name, email string) {
	if !tok.started || tok.session == nil || tok.dead || tok.used {
		return false, "", ""
	}
	ident, err := tok.session.CheckSignedIn()
	if err != nil {
		s.log.Warnf("[PIPELINE:addprofile] link %s…: sign-in check failed: %v", tok.hashPrefix, err)
		return false, "", ""
	}
	if !ident.SignedIn {
		return false, "", ""
	}
	// Finalize exactly once even if shot + status race. The sign-in
	// lives in the persistent profile on disk: closing the browser
	// (destroyLocked) is what commits it, and there is nothing to
	// export — so there is no failure mode between detection and
	// finalization any more.
	tok.once.Do(func() {
		tok.used = true
		userID, name, email := tok.userID, ident.Name, ident.Email
		s.destroyLocked(tok, "signed in")
		s.log.Infof("[PIPELINE:addprofile] link %s…: user %d signed in (identity shown, no cookies exported)", tok.hashPrefix, userID)
		go s.onCompleted(userID, name, email)
	})
	return true, ident.Name, ident.Email
}

// handlePage serves the live sign-in page.
func (s *AddProfileService) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireHTTPS(w, r) {
		return
	}
	tok, code := s.lookup(r)
	if tok == nil {
		if code == http.StatusGone {
			addProfileHeaders(w)
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(addProfileDeadHTML("This link has expired or was already used. Ask the bot in Telegram for a new one — /account → Add Google profile (live link).")))
			return
		}
		http.NotFound(w, r)
		return
	}
	s.mu.Lock()
	err := s.startLocked(tok)
	expiresIn := int(time.Until(tok.expiresAt).Seconds())
	s.mu.Unlock()
	addProfileHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err != nil {
		s.log.Warnf("[PIPELINE:addprofile] link %s…: browser start failed: %v", tok.hashPrefix, err)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(addProfileDeadHTML("Could not start the sign-in browser on the server. Close this page and ask the bot for a new link.")))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(addProfilePageHTML(r.URL.Query().Get("t"), expiresIn)))
}

// handleShot serves the live screenshot (PNG).
func (s *AddProfileService) handleShot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireHTTPS(w, r) {
		return
	}
	tok, code := s.lookup(r)
	if tok == nil {
		w.WriteHeader(code)
		return
	}
	s.mu.Lock()
	if err := s.startLocked(tok); err != nil {
		s.mu.Unlock()
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	sess := tok.session
	// Detect a sign-in that completed since the last poll: the shot
	// loop is the page's heartbeat, so this is where success is
	// usually noticed first.
	signedIn, _, _ := s.checkCompletionLocked(tok)
	s.mu.Unlock()
	if signedIn {
		w.WriteHeader(http.StatusGone)
		return
	}
	shot, err := sess.Screenshot()
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	addProfileHeaders(w)
	w.Header().Set("Content-Type", "image/png")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(shot)
}

// handleStatus reports the flow state and detects sign-in.
func (s *AddProfileService) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireHTTPS(w, r) {
		return
	}
	tok, code := s.lookup(r)
	if tok == nil {
		w.WriteHeader(code)
		return
	}
	s.mu.Lock()
	signedIn, name, email := s.checkCompletionLocked(tok)
	expiresIn := int(time.Until(tok.expiresAt).Seconds())
	started := tok.started
	s.mu.Unlock()
	addProfileHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	state := "waiting"
	if started {
		state = "ready"
	}
	if signedIn {
		state = "signed_in"
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"state":           state,
		"signed_in":       signedIn,
		"name":            name,
		"email":           email,
		"expires_in_secs": expiresIn,
	})
}

// addProfileInput is the forwarded-input envelope. Text is NEVER logged:
// only the kind and (for typing) the character count reach the logs.
type addProfileInput struct {
	Kind string  `json:"kind"` // "click" | "type" | "key"
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Text string  `json:"text"`
	Key  string  `json:"key"`
}

func (s *AddProfileService) handleInput(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireHTTPS(w, r) {
		return
	}
	tok, code := s.lookup(r)
	if tok == nil {
		w.WriteHeader(code)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, addProfileMaxInputBytes))
	if err != nil {
		http.Error(w, "unreadable body", http.StatusBadRequest)
		return
	}
	var in addProfileInput
	if err := json.Unmarshal(body, &in); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	sess := tok.session
	started := tok.started
	s.mu.Unlock()
	if !started || sess == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	// Log the kind only — never coordinates' meaning, never text, never
	// the key's identity beyond its class (a password's Enter is still
	// just "key").
	switch in.Kind {
	case "click":
		s.log.Infof("[PIPELINE:addprofile] link %s…: input click", tok.hashPrefix)
		err = sess.Click(in.X, in.Y)
	case "type":
		n := len([]rune(in.Text))
		s.log.Infof("[PIPELINE:addprofile] link %s…: input type (%d chars)", tok.hashPrefix, n)
		err = sess.TypeText(in.Text)
	case "key":
		s.log.Infof("[PIPELINE:addprofile] link %s…: input key", tok.hashPrefix)
		err = sess.PressKey(in.Key)
	default:
		http.Error(w, "unknown input kind", http.StatusBadRequest)
		return
	}
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	addProfileHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// handleCancel aborts the flow: browser destroyed, link dead.
func (s *AddProfileService) handleCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireHTTPS(w, r) {
		return
	}
	tok, code := s.lookup(r)
	if tok == nil {
		w.WriteHeader(code)
		return
	}
	s.mu.Lock()
	s.destroyLocked(tok, "cancelled by user")
	s.mu.Unlock()
	addProfileHeaders(w)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// addProfileDeadHTML renders the expired/used/error page.
func addProfileDeadHTML(msg string) string {
	return `<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Link expired — TeleMeetBot</title><style>
body{font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;background:#0f172a;color:#f8fafc;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;padding:1rem}
.card{background:#1e293b;border:1px solid #475569;border-radius:12px;padding:2rem;max-width:480px;width:100%;text-align:center}
h1{font-size:1.3rem} p{color:#94a3b8;line-height:1.5}
</style></head><body><div class="card"><h1>🔗 This link is no longer valid</h1><p>` + templateEscape(msg) + `</p></div></body></html>`
}

// addProfilePageHTML renders the live remote-browser page. The token is
// embedded once (HTML-escaped); screenshots poll every 1.5s and status
// every 2s. Clicks are scaled from displayed size to screenshot size.
func addProfilePageHTML(token string, expiresIn int) string {
	t := templateEscape(token)
	mins := expiresIn / 60
	secs := expiresIn % 60
	return `<!DOCTYPE html>
<html lang="fa" dir="rtl"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Add Google profile — TeleMeetBot</title><style>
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
button.danger{background:#7f1d1d;border-color:#991b1b}
#status{font-weight:600}
.ok{color:#4ade80}.warn{color:#fbbf24}
small{color:#64748b}
</style></head><body><div class="wrap">
<h1>🔗 Add your Google profile</h1>
<p>این مرورگرِ سرور است — زنده. روی تصویر کلیک کنید، ایمیل و رمز خود را تایپ کنید و با حساب گوگل خود وارد شوید. رمز عبور شما فقط داخل همین مرورگر تایپ می‌شود؛ هیچ‌جا ذخیره یا ثبت نمی‌شود. بعد از ورود موفق، این صفحه بسته می‌شود و ربات در تلگرام خبر می‌دهد.</p>
<p><small>This is the server's live browser. Click the screen, type your Google email and password, and sign in. Your password is typed only into that browser — never stored or logged. Valid for about ` + fmt.Sprintf("%d:%02d", mins, secs) + ` minutes, one-time use.</small></p>
<div class="card"><div id="status" class="warn">⏳ Starting the server browser…</div></div>
<div class="card"><img id="scr" alt="Server browser — live view"></div>
<div class="card"><div class="row">
<input id="txt" type="text" autocomplete="off" autocapitalize="off" spellcheck="false" placeholder="Type here — goes to the server browser">
<button class="primary" id="send">Type ⌨️</button>
<button id="enter">Enter ↵</button><button id="tab">Tab ↹</button><button id="bksp">⌫</button>
</div><p><small>اول روی فیلد ایمیل/رمز در تصویر کلیک کنید، بعد اینجا تایپ کنید و Type را بزنید. برای رفتن به مرحله بعد Enter را بزنید.</small></p></div>
<div class="card"><div class="row"><button class="danger" id="cancel">✖️ Cancel — close the server browser</button></div></div>
</div>
<script>
const T = "` + t + `";
const img = document.getElementById('scr');
const statusEl = document.getElementById('status');
const txt = document.getElementById('txt');
let done = false;
async function shot(){
  if(done) return;
  try{ img.src = '/auth/add-profile/shot?t='+encodeURIComponent(T)+'&n='+Date.now(); }catch(e){}
}
async function poll(){
  if(done) return;
  try{
    const r = await fetch('/auth/add-profile/status?t='+encodeURIComponent(T));
    if(r.status === 410){ done = true; statusEl.textContent = '✅ Signed in! You can close this page — the bot will confirm in Telegram.'; statusEl.className='ok'; return; }
    if(!r.ok) return;
    const j = await r.json();
    if(j.signed_in){ done = true; statusEl.textContent = '✅ Signed in as '+(j.email||j.name||'your Google account')+' — you can close this page.'; statusEl.className='ok'; return; }
    statusEl.textContent = j.state === 'ready' ? '🟢 Browser ready — sign in to Google above.' : '⏳ Starting the server browser…';
  }catch(e){}
}
async function send(kind, extra){
  try{
    const r = await fetch('/auth/add-profile/input?t='+encodeURIComponent(T), {method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify(Object.assign({kind}, extra||{}))});
    if(r.status === 410){ done = true; statusEl.textContent = '✅ Signed in! You can close this page.'; statusEl.className='ok'; }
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
document.getElementById('cancel').addEventListener('click', async () => {
  await fetch('/auth/add-profile/cancel?t='+encodeURIComponent(T), {method:'POST'});
  done = true; statusEl.textContent = '✖️ Cancelled — the server browser is closed. Ask the bot for a new link if you change your mind.';
});
setInterval(shot, 1500); setInterval(poll, 2000); shot(); poll();
</script></body></html>`
}
