package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// Meet-join hardening tests (2026-12-03). Scope note: live session
// s-1013c696 proved on 2026-12-03 that the join itself already works when
// the room is open (blocked-retry loop waited ~83s for the host, then
// botcheck cleared in ~2s and prejoin-to-meeting took ~1s) — so these tests
// pin hardening and honest errors, NOT a join fix. What they cover: the
// botcheck interstitial used to be a pure wait until the 5-minute host
// deadline (which then blamed the host gate), fillGuestName filled the
// first empty input whether or not it was the name field, the lobby never
// re-knocked a dropped knock, and the classifier read botcheck variants as
// the lobby. Each test below names the pre-fix behaviour it pins;
// fail-before was verified by running the same tests against the pre-fix
// code (git stash of the fix, tests kept). T7 (aria-only Join button +
// <label>-labelled name field) was REMOVED per the 2026-12-03 scope change:
// shadow-DOM/aria-only prejoin variants remain a known gap (see the
// classifier comment in meetctl.go), not a defect this PR claims to fix.

// overrideBotcheck shrinks the botcheck episode budget for a test and
// restores the production values afterwards.
func overrideBotcheck(t *testing.T, patience time.Duration, reloads int) {
	t.Helper()
	oldPatience, oldReloads := botcheckPatience, botcheckMaxReloads
	botcheckPatience, botcheckMaxReloads = patience, reloads
	t.Cleanup(func() { botcheckPatience, botcheckMaxReloads = oldPatience, oldReloads })
}

func newJoinTestSession(page *rod.Page, meetURL string, joinTimeout, admitWait int, t *testing.T) *Session {
	return &Session{
		ID:       "s-fix",
		MeetURL:  meetURL,
		state:    StateJoining,
		ctx:      context.Background(),
		meetPage: page,
		log:      testLogger{t},
		mgr: &Manager{
			meetCfg: MeetOptions{
				GuestName:          "TeleMeet Bot",
				PresentMode:        "tab",
				JoinTimeoutSeconds: joinTimeout,
				AdmitWaitSeconds:   admitWait,
			},
			log:      testLogger{t},
			events:   make(chan Event, 128),
			sessions: map[SessionID]*Session{},
		},
	}
}

// fakeStuckBotcheckPage is a bot-verification interstitial that never
// resolves: "Got it" dismisses the sign-in nudge, but the check itself
// stays. The join must reload it on a bounded cadence and then fail fast
// naming browser verification — never wait out the host deadline and blame
// the host gate for a stall no host could clear.
const fakeStuckBotcheckPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body>
  <div id="botcheck">
    <p>Getting ready...</p>
    <p>You'll be able to join in just a moment</p>
    <p>System info will be sent to confirm you're not a bot.</p>
    <div id="nudge">
      <p>Sign in with your Google account</p>
      <button id="gotit">Got it</button>
    </div>
  </div>
<script>
  document.getElementById('gotit').addEventListener('click', function () {
    document.getElementById('nudge').style.display = 'none';
  });
</script>
</body></html>`

// TestIntegrationStuckBotcheckReloadsThenFailsHonestly (T1): a botcheck that
// never resolves must be reloaded (bounded) and then fail fast with an error
// naming browser verification — with no "host gate" in it. Pre-fix the loop
// waited in botcheck until the host deadline and returned the host-gate
// timeout error.
func TestIntegrationStuckBotcheckReloadsThenFailsHonestly(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	overrideBotcheck(t, 5*time.Second, 2)
	var loads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loads.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakeStuckBotcheckPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 30, 30, t)

	start := time.Now()
	err := s.joinMeeting()
	if err == nil {
		t.Fatal("joinMeeting succeeded on a botcheck that never resolves")
	}
	if d := time.Since(start); d > 28*time.Second {
		t.Fatalf("stuck botcheck took %v to fail; it must fail fast after its reload budget, not wait out the join timeout", d)
	}
	lower := strings.ToLower(err.Error())
	if !strings.Contains(lower, "browser verification") {
		t.Fatalf("error = %v, want it to name browser verification", err)
	}
	if strings.Contains(lower, "host gate") {
		t.Fatalf("error = %v, must not blame the host gate for a browser-verification stall", err)
	}
	if got := loads.Load(); got < 3 {
		t.Fatalf("botcheck was reloaded %d times (loads=%d); want at least the initial load + 2 reloads", got-1, got)
	}
}

// TestIntegrationBotcheckResolvingOnlyAfterReloadJoins (T2): the check clears
// only after a reload (first load botcheck, later loads prejoin). The join
// must reload past the stuck episode and then join. Pre-fix the loop never
// reloaded, so it timed out in botcheck.
func TestIntegrationBotcheckResolvingOnlyAfterReloadJoins(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	overrideBotcheck(t, 4*time.Second, 3)
	var loads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if loads.Add(1) == 1 {
			_, _ = w.Write([]byte(fakeStuckBotcheckPage))
			return
		}
		_, _ = w.Write([]byte(fakeOpenMeetingPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 20, 10, t)

	if err := s.joinMeeting(); err != nil {
		t.Fatalf("joinMeeting failed on a botcheck that clears after one reload: %v", err)
	}
	if got := loads.Load(); got < 2 {
		t.Fatalf("joinMeeting never reloaded past the botcheck (loads=%d)", got)
	}
}

// fakePrejoinWithCodeFirst mimics a prejoin screen whose first empty input is
// NOT the name field (a code/link box), placed before the real name field.
// The name must land in the name field only.
const fakePrejoinWithCodeFirst = `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body>
  <div id="prejoin">
    <input id="code" placeholder="Enter a code or link">
    <input id="name" placeholder="Your name" aria-label="Your name">
    <button id="join" aria-label="Join now">Join now</button>
  </div>
</body></html>`

// TestIntegrationFillGuestNameSkipsNonNameEmptyInput (T3): fillGuestName must
// not fill a non-name empty input placed before the name input. Pre-fix it
// matched "placeholder contains name OR value is empty", so the code box
// swallowed the name.
func TestIntegrationFillGuestNameSkipsNonNameEmptyInput(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakePrejoinWithCodeFirst))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 30, 30, t)

	if !s.fillGuestName() {
		t.Fatal("fillGuestName failed on a prejoin with a real name field")
	}
	if got := evaluate(t, page, `document.getElementById('code').value`); got != "" {
		t.Fatalf("non-name code input was filled with %q; only the name field may take the name", got)
	}
	if got := evaluate(t, page, `document.getElementById('name').value`); got != "TeleMeet Bot" {
		t.Fatalf("name field = %q, want %q", got, "TeleMeet Bot")
	}
}

// fakePrejoinDisabledJoinPage mimics a prejoin where Join stays disabled
// until the name field holds a name: the button enables on the name field's
// input event, and the click is counted. The code/link box sits before the
// name field, as in T3.
const fakePrejoinDisabledJoinPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body>
  <div id="prejoin">
    <input id="code" placeholder="Enter a code or link">
    <input id="name" placeholder="Your name" aria-label="Your name">
    <button id="join" aria-label="Join now" disabled>Join now</button>
  </div>
  <div id="call" style="display:none">
    <button id="leave" aria-label="Leave call">Leave call</button>
  </div>
<script>
  window.__joinClicks = 0;
  document.getElementById('name').addEventListener('input', function () {
    document.getElementById('join').disabled = this.value.trim() === '';
  });
  document.getElementById('join').addEventListener('click', function () {
    window.__joinClicks++;
    document.getElementById('prejoin').style.display = 'none';
    document.getElementById('call').style.display = 'block';
    window.__tmPCs = [` + fakeTransportPC + `];
  });
</script>
</body></html>`

// TestIntegrationJoinDisabledUntilNameFilledJoins (T4): Join disabled until
// the name is filled must still join — with exactly one click, and with the
// name ONLY in the name field. Fail-before note: the join itself passed on
// pre-fix code (the old filler self-healed on its second pass, once the code
// box was non-empty it moved on to the name field), but the code-box
// assertion below failed — pre-fix the name landed in the code/link box
// too. The test pins the combined behaviour: no click while the name is
// empty, exactly one click, no name pollution of the wrong field.
func TestIntegrationJoinDisabledUntilNameFilledJoins(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakePrejoinDisabledJoinPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 30, 30, t)

	if err := s.joinMeeting(); err != nil {
		t.Fatalf("joinMeeting failed on a prejoin whose Join enables once the name is filled: %v", err)
	}
	if got := evaluate(t, page, `document.getElementById('name').value`); got != "TeleMeet Bot" {
		t.Fatalf("name field = %q after joining, want the guest name", got)
	}
	if got := evaluate(t, page, `document.getElementById('code').value`); got != "" {
		t.Fatalf("non-name code input holds %q after joining; the name belongs only in the name field", got)
	}
	if got := evaluate(t, page, `String(window.__joinClicks)`); got != "1" {
		t.Fatalf("join was clicked %s times, want exactly 1 (no click while the name was empty, no click storm)", got)
	}
}

// fakeStuckLobbyPage mimics a knock whose lobby never admits (dropped knock);
// fakeAdmittingLobbyPage is the same flow after a re-entry, admitting after
// two seconds. The server serves the stuck one on the first load only.
const fakeStuckLobbyPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body>
  <div id="prejoin">
    <input placeholder="Your name" aria-label="Your name">
    <button id="knock" aria-label="Ask to join">Ask to join</button>
  </div>
  <div id="lobby" style="display:none">Asking to be let in&hellip; You'll join when someone lets you in.</div>
  <div id="call" style="display:none">
    <button id="leave" aria-label="Leave call">Leave call</button>
  </div>
<script>
  document.getElementById('knock').addEventListener('click', function () {
    document.getElementById('prejoin').style.display = 'none';
    document.getElementById('lobby').style.display = 'block';
  });
</script>
</body></html>`

const fakeAdmittingLobbyPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body>
  <div id="prejoin">
    <input placeholder="Your name" aria-label="Your name">
    <button id="knock" aria-label="Ask to join">Ask to join</button>
  </div>
  <div id="lobby" style="display:none">Asking to be let in&hellip; You'll join when someone lets you in.</div>
  <div id="call" style="display:none">
    <button id="leave" aria-label="Leave call">Leave call</button>
  </div>
<script>
  document.getElementById('knock').addEventListener('click', function () {
    document.getElementById('prejoin').style.display = 'none';
    document.getElementById('lobby').style.display = 'block';
    setTimeout(function () {
      document.getElementById('lobby').style.display = 'none';
      document.getElementById('call').style.display = 'block';
      window.__tmPCs = [` + fakeTransportPC + `];
    }, 2000);
  });
</script>
</body></html>`

// TestIntegrationDroppedKnockIsReRequested (T5): a knock that lands in a
// lobby that never admits must be re-requested (reload + knock again) within
// a bounded time, and the join must then complete. Pre-fix the lobby case
// never reloaded, so the loop waited out the whole host deadline.
func TestIntegrationDroppedKnockIsReRequested(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	var loads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if loads.Add(1) == 1 {
			_, _ = w.Write([]byte(fakeStuckLobbyPage))
			return
		}
		_, _ = w.Write([]byte(fakeAdmittingLobbyPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 30, 15, t)

	start := time.Now()
	if err := s.joinMeeting(); err != nil {
		t.Fatalf("joinMeeting failed on a dropped knock that a re-entry would have fixed: %v", err)
	}
	if d := time.Since(start); d > 25*time.Second {
		t.Fatalf("dropped-knock recovery took %v; the re-knock must come on the blocked backoff cadence", d)
	}
	if got := loads.Load(); got < 2 {
		t.Fatalf("the lobby was never re-requested (loads=%d); a dropped knock must reload and knock again", got)
	}
}

// fakeBotcheckVariantPage is a bot-verification interstitial in different
// words: no "confirm you're not a bot", no "system info will be sent" —
// just "Verifying your browser" and "you're not a robot", plus the
// lobby-like "You'll be able to join". It must classify as botcheck, not
// as the lobby (a phantom lobby waits for an admission nobody can give).
const fakeBotcheckVariantPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body>
  <div id="botcheck">
    <p>Verifying your browser...</p>
    <p>You'll be able to join in just a moment</p>
    <p>Please wait while we check you're not a robot.</p>
  </div>
</body></html>`

// TestIntegrationBotcheckVariantIsNotLobby (T6): a botcheck variant whose
// verification wording differs from the canonical phrases must still not
// classify as lobby. Pre-fix the lobby regex matched "you'll be able to
// join" and the page read as the lobby.
func TestIntegrationBotcheckVariantIsNotLobby(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakeBotcheckVariantPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 30, 30, t)

	if stage, info := s.meetStage(); stage != "botcheck" {
		t.Fatalf("botcheck variant classified as %q (%s), want botcheck — the lobby reading would wait for an admission nobody can give", stage, info)
	}
}

// TestIntegrationPrejoinEntryActivatesMeetTab (T8): entering the prejoin
// screen must bring the Meet tab to the front. The test backgrounds the Meet
// tab behind a second tab, runs a knocking join, and asserts the Meet tab
// has focus once admitted. Pre-fix only the botcheck case activated, so a
// prejoin-first join never brought the tab forward.
func TestIntegrationPrejoinEntryActivatesMeetTab(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakeKnockPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 30, 30, t)

	other, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	if _, err := other.Activate(); err != nil {
		t.Fatalf("activate other tab: %v", err)
	}
	hasFocus := func() bool {
		res, err := page.Timeout(5 * time.Second).Eval(`() => document.hasFocus()`)
		if err != nil {
			t.Logf("hasFocus eval: %v", err)
			return false
		}
		return res.Value.Bool()
	}
	if hasFocus() {
		t.Fatal("meet tab already has focus after backgrounding it; the test cannot observe activation")
	}
	if err := s.joinMeeting(); err != nil {
		t.Fatalf("joinMeeting failed: %v", err)
	}
	if !hasFocus() {
		t.Fatal("meet tab does not have focus after joining from the prejoin screen — prejoin entry must activate the tab")
	}
}

// TestIntegrationWatchMeetHandlesBotcheck (T9): WatchMeet must handle the
// bot-verification screen instead of sleeping to "never joined": a stuck
// check fails fast naming browser verification, and a check that clears
// after a reload joins and watches.
func TestIntegrationWatchMeetHandlesBotcheck(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	bin := browserBin(t)

	t.Run("stuck fails honestly", func(t *testing.T) {
		overrideBotcheck(t, 5*time.Second, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(fakeStuckBotcheckPage))
		}))
		defer srv.Close()

		start := time.Now()
		_, err := WatchMeet(context.Background(),
			BrowserConfig{Executable: bin, Headless: true, WindowWidth: 1280, WindowHeight: 800},
			MeetOptions{PresentMode: "tab"},
			WatchOptions{MeetURL: srv.URL + "/lookup/abc-defg-hij", Name: "TeleMeet Viewer", Seconds: 5},
			testLogger{t})
		if err == nil {
			t.Fatal("WatchMeet succeeded on a botcheck that never resolves")
		}
		if d := time.Since(start); d > 60*time.Second {
			t.Fatalf("stuck botcheck took %v in WatchMeet; it must fail fast after its reload budget, not sleep to the 150s deadline", d)
		}
		lower := strings.ToLower(err.Error())
		if !strings.Contains(lower, "browser verification") {
			t.Fatalf("WatchMeet error = %v, want it to name browser verification", err)
		}
		if strings.Contains(lower, "host gate") {
			t.Fatalf("WatchMeet error = %v, must not blame the host gate", err)
		}
	})

	t.Run("resolving after reload joins", func(t *testing.T) {
		overrideBotcheck(t, 4*time.Second, 3)
		var loads atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if loads.Add(1) == 1 {
				_, _ = w.Write([]byte(fakeStuckBotcheckPage))
				return
			}
			_, _ = w.Write([]byte(fakeOpenMeetingPage))
		}))
		defer srv.Close()

		rep, err := WatchMeet(context.Background(),
			BrowserConfig{Executable: bin, Headless: true, WindowWidth: 1280, WindowHeight: 800},
			MeetOptions{PresentMode: "tab"},
			WatchOptions{MeetURL: srv.URL + "/lookup/abc-defg-hij", Name: "TeleMeet Viewer", Seconds: 5},
			testLogger{t})
		if err != nil {
			t.Fatalf("WatchMeet failed on a botcheck that clears after one reload: %v", err)
		}
		if !rep.Joined {
			t.Fatal("WatchMeet did not report Joined after the botcheck cleared")
		}
		if got := loads.Load(); got < 2 {
			t.Fatalf("WatchMeet never reloaded past the botcheck (loads=%d)", got)
		}
	})
}

// TestIntegrationBotcheckOnlyTimeoutNamesBrowserVerification (T10): when the
// join deadline hits on a botcheck-only stall (default patience, so no
// reload fires first), the timeout error must name browser verification and
// must not contain "host gate". Pre-fix the botcheck case started the host
// clock, so the deadline error was the host-gate text.
func TestIntegrationBotcheckOnlyTimeoutNamesBrowserVerification(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakeStuckBotcheckPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 12, 30, t)

	start := time.Now()
	err := s.joinMeeting()
	if err == nil {
		t.Fatal("joinMeeting succeeded on a botcheck that never resolves")
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("botcheck-only timeout took %v; without the host clock the deadline must stay at the join timeout", d)
	}
	lower := strings.ToLower(err.Error())
	if !strings.Contains(lower, "browser verification") {
		t.Fatalf("timeout error = %v, want it to name browser verification", err)
	}
	if strings.Contains(lower, "host gate") {
		t.Fatalf("timeout error = %v, must not blame the host gate for a browser-verification stall", err)
	}
}
