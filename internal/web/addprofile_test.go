package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAddProfileSession is a controllable stand-in for the engine's live
// browser. No Chromium, no real cookies: values are clearly fake.
type fakeAddProfileSession struct {
	mu         sync.Mutex
	closed     int
	shots      int
	typed      []string
	clicks     [][2]float64
	keys       []string
	signedIn   bool
	identity   AddProfileIdentity
	shotBytes  []byte
	exportErr  error
	cookiesOut []byte
}

func (f *fakeAddProfileSession) Screenshot() ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shots++
	if f.shotBytes != nil {
		return f.shotBytes, nil
	}
	return []byte("\x89PNG\r\n\x1a\nfake-png"), nil
}

func (f *fakeAddProfileSession) Click(x, y float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clicks = append(f.clicks, [2]float64{x, y})
	return nil
}

func (f *fakeAddProfileSession) TypeText(text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.typed = append(f.typed, text)
	return nil
}

func (f *fakeAddProfileSession) PressKey(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = append(f.keys, name)
	return nil
}

func (f *fakeAddProfileSession) CheckSignedIn() (AddProfileIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.signedIn {
		return f.identity, nil
	}
	return AddProfileIdentity{}, nil
}

func (f *fakeAddProfileSession) ExportCookies() ([]byte, error) {
	if f.exportErr != nil {
		return nil, f.exportErr
	}
	return f.cookiesOut, nil
}

func (f *fakeAddProfileSession) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

func (f *fakeAddProfileSession) closeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

type fakeAddProfileBackend struct {
	mu       sync.Mutex
	sessions []*fakeAddProfileSession
	startErr error
}

func (b *fakeAddProfileBackend) StartAddProfile(ctx context.Context, owner string) (AddProfileSession, error) {
	_ = ctx
	_ = owner
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.startErr != nil {
		return nil, b.startErr
	}
	s := &fakeAddProfileSession{cookiesOut: []byte("# Netscape HTTP Cookie File\n.fake.test\tTRUE\t/\tTRUE\t9999999999\tSID\tfake-test-value\n")}
	b.sessions = append(b.sessions, s)
	return s, nil
}

func (b *fakeAddProfileBackend) lastSession() *fakeAddProfileSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.sessions) == 0 {
		return nil
	}
	return b.sessions[len(b.sessions)-1]
}

// recordingLogger captures every log line for the no-sensitive-logging test.
type recordingLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *recordingLogger) Infof(format string, args ...interface{}) {
	l.add("INFO " + fmt.Sprintf(format, args...))
}
func (l *recordingLogger) Warnf(format string, args ...interface{}) {
	l.add("WARN " + fmt.Sprintf(format, args...))
}
func (l *recordingLogger) Errorf(format string, args ...interface{}) {
	l.add("ERROR " + fmt.Sprintf(format, args...))
}

func (l *recordingLogger) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
}

func (l *recordingLogger) dump() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

type addProfileTestRig struct {
	svc     *AddProfileService
	backend *fakeAddProfileBackend
	log     *recordingLogger
	server  *httptest.Server

	completedMu sync.Mutex
	completed   []completedCall
}

type completedCall struct {
	userID      int64
	name, email string
	cookies     []byte
}

func newAddProfileRig(t *testing.T) *addProfileTestRig {
	t.Helper()
	backend := &fakeAddProfileBackend{}
	log := &recordingLogger{}
	rig := &addProfileTestRig{backend: backend, log: log}
	svc, err := NewAddProfileService(backend, "https://googlemeet.legoten.com", log, func(userID int64, name, email string, cookies []byte) {
		rig.completedMu.Lock()
		defer rig.completedMu.Unlock()
		rig.completed = append(rig.completed, completedCall{userID, name, email, cookies})
	})
	if err != nil {
		t.Fatal(err)
	}
	rig.svc = svc
	// Serve the handler directly: httptest over the mux.
	rig.server = httptest.NewServer(svcHandlerForTest(svc))
	return rig
}

// svcHandlerForTest exposes the add-profile routes the same way Server
// registers them, without the health snapshot dependency.
func svcHandlerForTest(svc *AddProfileService) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/add-profile", svc.handlePage)
	mux.HandleFunc("/auth/add-profile/shot", svc.handleShot)
	mux.HandleFunc("/auth/add-profile/input", svc.handleInput)
	mux.HandleFunc("/auth/add-profile/status", svc.handleStatus)
	mux.HandleFunc("/auth/add-profile/cancel", svc.handleCancel)
	return mux
}

// httpsGet performs a GET with the forwarded-proto header Caddy sets.
func (r *addProfileTestRig) httpsGet(t *testing.T, path string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, r.server.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (r *addProfileTestRig) httpGet(t *testing.T, path string) *http.Response {
	t.Helper()
	resp, err := http.Get(r.server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func (r *addProfileTestRig) linkFor(t *testing.T, userID int64) (string, string) {
	t.Helper()
	link, _, err := r.svc.CreateLink(userID)
	if err != nil && err != ErrAddProfileLinkActive {
		t.Fatalf("CreateLink: %v", err)
	}
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	return link, u.Query().Get("t")
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAddProfileLinkFormat(t *testing.T) {
	rig := newAddProfileRig(t)
	defer rig.server.Close()

	link, token := rig.linkFor(t, 5094837833)
	if !strings.HasPrefix(link, "https://googlemeet.legoten.com/auth/add-profile?t=") {
		t.Fatalf("link = %q, want the https add-profile URL format", link)
	}
	if len(token) != 32 {
		t.Fatalf("token = %q (%d hex chars), want 32 hex chars = 128 bits", token, len(token))
	}
	for _, c := range token {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			t.Fatalf("token %q is not lowercase hex", token)
		}
	}
	// One active link per user: the second call reuses the same link.
	link2, token2 := rig.linkFor(t, 5094837833)
	if link2 != link || token2 != token {
		t.Fatalf("second CreateLink = %q, want reuse of the active link %q", link2, link)
	}
	// A different user gets a different token.
	_, token3 := rig.linkFor(t, 123456789)
	if token3 == token {
		t.Fatal("different users must get different tokens")
	}
}

func TestAddProfileRejectsHTTPBaseURL(t *testing.T) {
	if _, err := NewAddProfileService(&fakeAddProfileBackend{}, "http://googlemeet.legoten.com", &recordingLogger{}, func(int64, string, string, []byte) {}); err == nil {
		t.Fatal("an http base URL must be refused")
	}
	if _, err := NewAddProfileService(&fakeAddProfileBackend{}, "https://googlemeet.legoten.com", &recordingLogger{}, func(int64, string, string, []byte) {}); err != nil {
		t.Fatalf("an https base URL must be accepted: %v", err)
	}
}

func TestAddProfileHTTPRejected(t *testing.T) {
	rig := newAddProfileRig(t)
	defer rig.server.Close()
	_, token := rig.linkFor(t, 5094837833)

	resp := rig.httpGet(t, "/auth/add-profile?t="+token)
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("plain HTTP status = %d, want %d", resp.StatusCode, http.StatusUpgradeRequired)
	}
	_ = readBody(t, resp)
	// The token must still be alive: the rejection must not consume it.
	resp2 := rig.httpsGet(t, "/auth/add-profile?t="+token)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("HTTPS retry status = %d, want 200 (rejection must not kill the link)", resp2.StatusCode)
	}
	_ = readBody(t, resp2)
}

func TestAddProfileUnknownToken404(t *testing.T) {
	rig := newAddProfileRig(t)
	defer rig.server.Close()
	resp := rig.httpsGet(t, "/auth/add-profile?t=00000000000000000000000000000000")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown token status = %d, want 404", resp.StatusCode)
	}
	_ = readBody(t, resp)
}

func TestAddProfileExpiry(t *testing.T) {
	rig := newAddProfileRig(t)
	defer rig.server.Close()
	rig.svc.ttl = 60 * time.Millisecond
	_, token := rig.linkFor(t, 5094837833)
	// Open it once so a browser starts (expiry must destroy the browser).
	resp := rig.httpsGet(t, "/auth/add-profile?t="+token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page status = %d, want 200", resp.StatusCode)
	}
	_ = readBody(t, resp)
	sess := rig.backend.lastSession()
	if sess == nil {
		t.Fatal("opening the page must start the sign-in browser")
	}
	time.Sleep(150 * time.Millisecond)
	resp2 := rig.httpsGet(t, "/auth/add-profile?t="+token)
	if resp2.StatusCode != http.StatusGone {
		t.Fatalf("expired token status = %d, want 410", resp2.StatusCode)
	}
	_ = readBody(t, resp2)
	if got := sess.closeCount(); got != 1 {
		t.Fatalf("expired link closed the browser %d times, want 1", got)
	}
}

func TestAddProfileInputDoesNotLogSensitiveContent(t *testing.T) {
	rig := newAddProfileRig(t)
	defer rig.server.Close()
	_, token := rig.linkFor(t, 5094837833)
	resp := rig.httpsGet(t, "/auth/add-profile?t="+token)
	_ = readBody(t, resp)

	secret := "s3cr3t-Pa55w0rd-VALUE-7f3a9"
	req, err := http.NewRequest(http.MethodPost, rig.server.URL+"/auth/add-profile/input?t="+token,
		strings.NewReader(`{"kind":"type","text":"`+secret+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Content-Type", "application/json")
	post, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if post.StatusCode != http.StatusOK {
		t.Fatalf("input status = %d, want 200", post.StatusCode)
	}
	_ = readBody(t, post)

	sess := rig.backend.lastSession()
	if sess == nil || len(sess.typed) != 1 || sess.typed[0] != secret {
		t.Fatalf("typed = %v, want the secret forwarded once to the browser", sess.typed)
	}
	// The secret must appear NOWHERE in any log line, and neither must
	// any fragment of it. The token itself must not appear either.
	logs := rig.log.dump()
	for _, needle := range []string{secret, "s3cr3t", "Pa55w0rd", token} {
		if strings.Contains(logs, needle) {
			t.Fatalf("log contains sensitive value %q:\n%s", needle, logs)
		}
	}
	// But the input event itself IS logged (kind + length only).
	if !strings.Contains(logs, "input type (27 chars)") {
		t.Fatalf("expected an 'input type (N chars)' log line, got:\n%s", logs)
	}
}

func TestAddProfileInputForwarding(t *testing.T) {
	rig := newAddProfileRig(t)
	defer rig.server.Close()
	_, token := rig.linkFor(t, 5094837833)
	_ = readBody(t, rig.httpsGet(t, "/auth/add-profile?t="+token))

	post := func(body string) int {
		req, err := http.NewRequest(http.MethodPost, rig.server.URL+"/auth/add-profile/input?t="+token, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = readBody(t, resp)
		return resp.StatusCode
	}
	if code := post(`{"kind":"click","x":120,"y":240}`); code != http.StatusOK {
		t.Fatalf("click status = %d, want 200", code)
	}
	if code := post(`{"kind":"key","key":"Enter"}`); code != http.StatusOK {
		t.Fatalf("key status = %d, want 200", code)
	}
	if code := post(`{"kind":"dance"}`); code != http.StatusBadRequest {
		t.Fatalf("unknown kind status = %d, want 400", code)
	}
	sess := rig.backend.lastSession()
	if len(sess.clicks) != 1 || sess.clicks[0] != [2]float64{120, 240} {
		t.Fatalf("clicks = %v, want one click at (120,240)", sess.clicks)
	}
	if len(sess.keys) != 1 || sess.keys[0] != "Enter" {
		t.Fatalf("keys = %v, want [Enter]", sess.keys)
	}
}

func TestAddProfileSignInDetectionAndSingleUse(t *testing.T) {
	rig := newAddProfileRig(t)
	defer rig.server.Close()
	_, token := rig.linkFor(t, 5094837833)
	_ = readBody(t, rig.httpsGet(t, "/auth/add-profile?t="+token))
	sess := rig.backend.lastSession()
	if sess == nil {
		t.Fatal("no browser started")
	}

	// Not signed in yet: status says waiting/ready, link stays alive.
	body := readBody(t, rig.httpsGet(t, "/auth/add-profile/status?t="+token))
	var st map[string]interface{}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if st["signed_in"] != false {
		t.Fatalf("status before sign-in = %+v, want signed_in=false", st)
	}

	// The user signs in inside the server browser.
	sess.mu.Lock()
	sess.signedIn = true
	sess.identity = AddProfileIdentity{SignedIn: true, Name: "Test User", Email: "test-user@example.invalid"}
	sess.mu.Unlock()

	body = readBody(t, rig.httpsGet(t, "/auth/add-profile/status?t="+token))
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if st["signed_in"] != true || st["email"] != "test-user@example.invalid" {
		t.Fatalf("status after sign-in = %+v, want signed_in=true with the identity", st)
	}
	// The browser must be destroyed exactly once.
	if got := sess.closeCount(); got != 1 {
		t.Fatalf("browser closed %d times after sign-in, want 1", got)
	}
	// onCompleted must fire (async) with the exported cookies.
	deadline := time.Now().Add(2 * time.Second)
	for {
		rig.completedMu.Lock()
		n := len(rig.completed)
		rig.completedMu.Unlock()
		if n == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rig.completedMu.Lock()
	defer rig.completedMu.Unlock()
	if len(rig.completed) != 1 {
		t.Fatalf("onCompleted calls = %d, want 1", len(rig.completed))
	}
	c := rig.completed[0]
	if c.userID != 5094837833 || c.email != "test-user@example.invalid" || c.name != "Test User" {
		t.Fatalf("onCompleted = %+v, want the signed-in identity", c)
	}
	if !strings.Contains(string(c.cookies), "SID") {
		t.Fatalf("onCompleted cookies = %q, want the exported jar", string(c.cookies))
	}

	// Second use of the same link is rejected: single-use.
	resp := rig.httpsGet(t, "/auth/add-profile?t="+token)
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("second use status = %d, want 410", resp.StatusCode)
	}
	_ = readBody(t, resp)
	resp = rig.httpsGet(t, "/auth/add-profile/status?t="+token)
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("second status status = %d, want 410", resp.StatusCode)
	}
	_ = readBody(t, resp)
}

func TestAddProfileCancelDestroysBrowser(t *testing.T) {
	rig := newAddProfileRig(t)
	defer rig.server.Close()
	_, token := rig.linkFor(t, 5094837833)
	_ = readBody(t, rig.httpsGet(t, "/auth/add-profile?t="+token))
	sess := rig.backend.lastSession()

	req, err := http.NewRequest(http.MethodPost, rig.server.URL+"/auth/add-profile/cancel?t="+token, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200", resp.StatusCode)
	}
	_ = readBody(t, resp)
	if got := sess.closeCount(); got != 1 {
		t.Fatalf("browser closed %d times after cancel, want 1", got)
	}
	resp2 := rig.httpsGet(t, "/auth/add-profile?t="+token)
	if resp2.StatusCode != http.StatusGone {
		t.Fatalf("cancelled token status = %d, want 410", resp2.StatusCode)
	}
	_ = readBody(t, resp2)
	// A fresh link can be created after a cancel.
	link3, _ := rig.linkFor(t, 5094837833)
	if link3 == "" {
		t.Fatal("a new link must be creatable after cancel")
	}
}

func TestAddProfileShotServesPNG(t *testing.T) {
	rig := newAddProfileRig(t)
	defer rig.server.Close()
	_, token := rig.linkFor(t, 5094837833)
	resp := rig.httpsGet(t, "/auth/add-profile/shot?t="+token)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("shot status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/png" {
		t.Fatalf("shot content-type = %q, want image/png", ct)
	}
	body := readBody(t, resp)
	if !strings.HasPrefix(body, "\x89PNG") {
		t.Fatalf("shot body = %q, want PNG bytes", body)
	}
}
