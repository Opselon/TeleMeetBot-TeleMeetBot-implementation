package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Opselon/TeleMeetBot/internal/engine"
	"github.com/Opselon/TeleMeetBot/internal/health"
)

// fakeLiveSession records what the handlers forward to the Meet tab.
type fakeLiveSession struct {
	id      string
	meetURL string
	state   string
	detail  string
	shot    []byte
	shotErr error
	reading engine.MeetReading

	clicks [][2]float64
	typed  []string
	keys   []string
}

func (f *fakeLiveSession) ID() string      { return f.id }
func (f *fakeLiveSession) MeetURL() string { return f.meetURL }
func (f *fakeLiveSession) State() (string, string) {
	return f.state, f.detail
}
func (f *fakeLiveSession) MeetScreenshot() ([]byte, error) {
	if f.shotErr != nil {
		return nil, f.shotErr
	}
	return f.shot, nil
}
func (f *fakeLiveSession) MeetClick(x, y float64) error {
	f.clicks = append(f.clicks, [2]float64{x, y})
	return nil
}
func (f *fakeLiveSession) MeetType(text string) error {
	f.typed = append(f.typed, text)
	return nil
}
func (f *fakeLiveSession) MeetPressKey(name string) error {
	f.keys = append(f.keys, name)
	return nil
}
func (f *fakeLiveSession) MeetRead() engine.MeetReading { return f.reading }

type fakeLiveBackend struct {
	byOwner map[string]LiveSession
}

func (b *fakeLiveBackend) ActiveForOwner(owner string) LiveSession {
	return b.byOwner[owner]
}

func testLiveService(t *testing.T, backend LiveBackend) *LiveService {
	t.Helper()
	svc, err := NewLiveService(backend, "https://googlemeet.legoten.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func testLiveServer(t *testing.T, svc *LiveService) *httptest.Server {
	t.Helper()
	snap := health.Snapshot{Version: "test", GoVersion: "go-test", MaxSessions: 4}
	s := New("127.0.0.1:0", func() health.Snapshot { return snap }, nil, WithLiveView(svc))
	return httptest.NewServer(s.handler())
}

// liveReq builds a request as Caddy would forward it (loopback HTTP +
// X-Forwarded-Proto: https).
func liveReq(t *testing.T, method, url, body string) *http.Request {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Forwarded-Proto", "https")
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func liveTokenParam(t *testing.T, link string) string {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	tok := u.Query().Get("t")
	if len(tok) != 32 {
		t.Fatalf("token in link = %q, want 32 hex chars", tok)
	}
	return tok
}

func TestLiveServiceRequiresHTTPSBase(t *testing.T) {
	be := &fakeLiveBackend{byOwner: map[string]LiveSession{}}
	if _, err := NewLiveService(be, "http://googlemeet.legoten.com", nil); err == nil {
		t.Fatal("http base must be refused")
	}
	if _, err := NewLiveService(nil, "https://googlemeet.legoten.com", nil); err == nil {
		t.Fatal("nil backend must be refused")
	}
	if _, err := NewLiveService(be, "https://googlemeet.legoten.com", nil); err != nil {
		t.Fatalf("https base: err = %v", err)
	}
}

func TestLiveCreateLinkMintReuseAndHashOnly(t *testing.T) {
	be := &fakeLiveBackend{byOwner: map[string]LiveSession{}}
	svc := testLiveService(t, be)

	if _, _, err := svc.CreateLink(0); err == nil {
		t.Fatal("user 0 must be refused")
	}
	link, exp, err := svc.CreateLink(123)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link, "https://googlemeet.legoten.com/live?t=") {
		t.Fatalf("link = %q", link)
	}
	if time.Until(exp) < 29*time.Minute || time.Until(exp) > 31*time.Minute {
		t.Fatalf("expiry = %v, want ~30m", exp)
	}
	raw := liveTokenParam(t, link)

	// Only the SHA-256 of the token is stored: no map key is the raw
	// token, and the key is exactly sha256(raw bytes).
	rawBytes, _ := hex.DecodeString(raw)
	sum := sha256.Sum256(rawBytes)
	wantHash := hex.EncodeToString(sum[:])
	svc.mu.Lock()
	if len(svc.tokens) != 1 {
		t.Fatalf("tokens = %d, want 1", len(svc.tokens))
	}
	if _, ok := svc.tokens[raw]; ok {
		t.Fatal("raw token stored as a key")
	}
	if _, ok := svc.tokens[wantHash]; !ok {
		t.Fatal("sha256(raw) is not the stored key")
	}
	svc.mu.Unlock()

	// Reuse: same user gets the same link back, with ErrLiveLinkActive.
	link2, _, err := svc.CreateLink(123)
	if err != ErrLiveLinkActive {
		t.Fatalf("reuse err = %v, want ErrLiveLinkActive", err)
	}
	if link2 != link {
		t.Fatalf("reused link = %q, want %q", link2, link)
	}
	// Another user gets a different link.
	link3, _, err := svc.CreateLink(456)
	if err != nil || link3 == link {
		t.Fatalf("other user link = %q err = %v", link3, err)
	}
}

func TestLiveLookupUnknownAndMalformed(t *testing.T) {
	svc := testLiveService(t, &fakeLiveBackend{byOwner: map[string]LiveSession{}})
	ts := testLiveServer(t, svc)
	defer ts.Close()

	for _, p := range []string{
		"/live?t=" + strings.Repeat("a", 32), // unknown token
		"/live?t=xyz",                        // malformed
		"/live",                              // missing
	} {
		resp, err := http.DefaultClient.Do(liveReq(t, "GET", ts.URL+p, ""))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", p, resp.StatusCode)
		}
	}
}

func TestLivePlainHTTPRefused(t *testing.T) {
	svc := testLiveService(t, &fakeLiveBackend{byOwner: map[string]LiveSession{}})
	link, _, err := svc.CreateLink(123)
	if err != nil {
		t.Fatal(err)
	}
	ts := testLiveServer(t, svc)
	defer ts.Close()
	// No X-Forwarded-Proto header and no TLS: plain HTTP must be refused.
	req, _ := http.NewRequest("GET", ts.URL+"/live?t="+liveTokenParam(t, link), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("plain HTTP = %d, want 426", resp.StatusCode)
	}
}

func TestLivePageNoSessionThenWithSession(t *testing.T) {
	be := &fakeLiveBackend{byOwner: map[string]LiveSession{}}
	svc := testLiveService(t, be)
	ts := testLiveServer(t, svc)
	defer ts.Close()
	link, _, err := svc.CreateLink(123)
	if err != nil {
		t.Fatal(err)
	}
	tok := liveTokenParam(t, link)

	// No session yet: the page waits instead of failing.
	resp, err := http.DefaultClient.Do(liveReq(t, "GET", ts.URL+"/live?t="+tok, ""))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("no-session page = %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "No session is running yet") {
		t.Fatalf("no-session page = %q", string(body))
	}

	// The session starts: the same link now shows the live page.
	be.byOwner["123"] = &fakeLiveSession{
		id: "s-1", meetURL: "https://meet.google.com/abc-defg-hij",
		state: "joining", detail: "[4/6] prejoin",
		shot: []byte{0x89, 0x50},
		reading: engine.MeetReading{Stage: "prejoin", Info: "prejoin screen",
			Elements: []string{"button: Join now", "field: Your name"}, OK: true},
	}
	resp, err = http.DefaultClient.Do(liveReq(t, "GET", ts.URL+"/live?t="+tok, ""))
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("live page = %d", resp.StatusCode)
	}
	for _, want := range []string{`id="scr"`, "What the bot sees", "Type ⌨️"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("live page missing %q", want)
		}
	}
}

func TestLiveShotAndStatus(t *testing.T) {
	png := []byte{0x89, 0x50, 0x4e, 0x47, 0x00}
	sess := &fakeLiveSession{
		id: "s-1", meetURL: "https://meet.google.com/abc-defg-hij",
		state: "waiting_for_admission", detail: "[4/6] waiting for host",
		shot: png,
		reading: engine.MeetReading{Stage: "lobby", Info: "in the lobby, host must admit",
			Elements: []string{"button: Ask to join"}, OK: true},
	}
	be := &fakeLiveBackend{byOwner: map[string]LiveSession{"123": sess}}
	svc := testLiveService(t, be)
	ts := testLiveServer(t, svc)
	defer ts.Close()
	link, _, err := svc.CreateLink(123)
	if err != nil {
		t.Fatal(err)
	}
	tok := liveTokenParam(t, link)

	resp, err := http.DefaultClient.Do(liveReq(t, "GET", ts.URL+"/live/shot?t="+tok, ""))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("shot = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !bytes.Equal(body, png) {
		t.Fatalf("shot body = %v, want the session PNG", body)
	}

	resp, err = http.DefaultClient.Do(liveReq(t, "GET", ts.URL+"/live/status?t="+tok, ""))
	if err != nil {
		t.Fatal(err)
	}
	var st liveStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if st.State != "waiting_for_admission" || st.Detail != "[4/6] waiting for host" {
		t.Fatalf("status state = %q detail = %q", st.State, st.Detail)
	}
	if st.MeetStage != "lobby" || !st.ElementsOK || len(st.Elements) != 1 || st.Elements[0] != "button: Ask to join" {
		t.Fatalf("status reading = %+v", st)
	}
	if st.SessionID != "s-1" || st.MeetURL != "https://meet.google.com/abc-defg-hij" {
		t.Fatalf("status identity = %+v", st)
	}
}

func TestLiveShotNoSessionIs404(t *testing.T) {
	be := &fakeLiveBackend{byOwner: map[string]LiveSession{}}
	svc := testLiveService(t, be)
	ts := testLiveServer(t, svc)
	defer ts.Close()
	link, _, err := svc.CreateLink(123)
	if err != nil {
		t.Fatal(err)
	}
	tok := liveTokenParam(t, link)

	resp, err := http.DefaultClient.Do(liveReq(t, "GET", ts.URL+"/live/shot?t="+tok, ""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("shot with no session = %d, want 404", resp.StatusCode)
	}

	resp, err = http.DefaultClient.Do(liveReq(t, "GET", ts.URL+"/live/status?t="+tok, ""))
	if err != nil {
		t.Fatal(err)
	}
	var st liveStatus
	_ = json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || st.State != "no_session" {
		t.Fatalf("status with no session = %d %+v", resp.StatusCode, st)
	}
}

func TestLiveInputForwardsToMeetTab(t *testing.T) {
	sess := &fakeLiveSession{id: "s-1", state: "joining", shot: []byte{1}}
	be := &fakeLiveBackend{byOwner: map[string]LiveSession{"123": sess}}
	svc := testLiveService(t, be)
	ts := testLiveServer(t, svc)
	defer ts.Close()
	link, _, err := svc.CreateLink(123)
	if err != nil {
		t.Fatal(err)
	}
	tok := liveTokenParam(t, link)

	post := func(body string) int {
		t.Helper()
		resp, err := http.DefaultClient.Do(liveReq(t, "POST", ts.URL+"/live/input?t="+tok, body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(`{"kind":"click","x":640,"y":360}`); code != http.StatusOK {
		t.Fatalf("click = %d", code)
	}
	if len(sess.clicks) != 1 || sess.clicks[0] != [2]float64{640, 360} {
		t.Fatalf("clicks = %v", sess.clicks)
	}
	if code := post(`{"kind":"type","text":"Mehrad"}`); code != http.StatusOK {
		t.Fatalf("type = %d", code)
	}
	if len(sess.typed) != 1 || sess.typed[0] != "Mehrad" {
		t.Fatalf("typed = %v", sess.typed)
	}
	if code := post(`{"kind":"key","key":"Enter"}`); code != http.StatusOK {
		t.Fatalf("key = %d", code)
	}
	if len(sess.keys) != 1 || sess.keys[0] != "Enter" {
		t.Fatalf("keys = %v", sess.keys)
	}
	if code := post(`{"kind":"bogus"}`); code != http.StatusBadRequest {
		t.Fatalf("unknown kind = %d, want 400", code)
	}
}

func TestLiveTokenExpiry(t *testing.T) {
	be := &fakeLiveBackend{byOwner: map[string]LiveSession{}}
	svc := testLiveService(t, be)
	svc.ttl = 50 * time.Millisecond
	ts := testLiveServer(t, svc)
	defer ts.Close()
	link, _, err := svc.CreateLink(123)
	if err != nil {
		t.Fatal(err)
	}
	tok := liveTokenParam(t, link)
	time.Sleep(150 * time.Millisecond)

	resp, err := http.DefaultClient.Do(liveReq(t, "GET", ts.URL+"/live?t="+tok, ""))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("expired link = %d, want 410", resp.StatusCode)
	}
	if !strings.Contains(string(body), "no longer valid") {
		t.Fatalf("expired page = %q", string(body))
	}
}

func TestLiveDiesWithSession(t *testing.T) {
	sess := &fakeLiveSession{id: "s-1", state: "joining", shot: []byte{1}}
	be := &fakeLiveBackend{byOwner: map[string]LiveSession{"123": sess}}
	svc := testLiveService(t, be)
	ts := testLiveServer(t, svc)
	defer ts.Close()
	link, _, err := svc.CreateLink(123)
	if err != nil {
		t.Fatal(err)
	}
	tok := liveTokenParam(t, link)

	// First use binds the link to s-1.
	resp, err := http.DefaultClient.Do(liveReq(t, "GET", ts.URL+"/live?t="+tok, ""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bound page = %d", resp.StatusCode)
	}

	// The session ends: the link dies with it.
	delete(be.byOwner, "123")
	for _, p := range []string{"/live?t=", "/live/shot?t=", "/live/status?t="} {
		resp, err := http.DefaultClient.Do(liveReq(t, "GET", ts.URL+p+tok, ""))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusGone {
			t.Fatalf("GET %s after session end = %d, want 410", p, resp.StatusCode)
		}
	}

	// A new session does not revive the dead link; the user mints a new one.
	be.byOwner["123"] = &fakeLiveSession{id: "s-2", state: "joining", shot: []byte{1}}
	resp, err = http.DefaultClient.Do(liveReq(t, "GET", ts.URL+"/live?t="+tok, ""))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("dead link with a new session = %d, want 410", resp.StatusCode)
	}
	link2, _, err := svc.CreateLink(123)
	if err != nil || link2 == link {
		t.Fatalf("new link after death = %q err = %v", link2, err)
	}
}

func TestLiveRoutesDoNotBreakHealth(t *testing.T) {
	svc := testLiveService(t, &fakeLiveBackend{byOwner: map[string]LiveSession{}})
	ts := testLiveServer(t, svc)
	defer ts.Close()
	for _, p := range []string{"/healthz", "/livez"} {
		resp, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d", p, resp.StatusCode)
		}
	}
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / = %d", resp.StatusCode)
	}
}
