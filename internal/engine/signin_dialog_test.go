package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Sign-in dialog join fix (2026-12-03, session s-6b7d9068). Root cause, proven
// by the live log and by grep: the bot had NO code for Google's sign-in
// dialog — "Continue as guest" appeared ZERO times in the repo — so the
// classifier read the dialog as prejoin (the prejoin screen shows through
// the modal), the bot filled the name and clicked Join now behind the modal,
// Google ignored the click (no guest identity was ever established) and
// served the blocked page, and the loop then waited out 5 minutes on a gate
// that could never lift, reporting the bot's own inference ("Meeting not
// open yet: waiting for host to start it") as Google's fact. Each test below
// names the pre-fix behaviour it pins; fail-before was verified by running
// the same tests against the pre-fix code (git stash of the fix, tests kept).

// fakeSigninDialogPage mimics Google's sign-in dialog over the prejoin
// screen, transcribed from the parent's own browser check (2026-12-03
// ~22:38 Tehran, signed-out guest, did NOT join): "To join this meeting,
// sign in to the email account where you received the invite" with
// "Continue as guest" / "Sign in with Google". The prejoin screen (name
// input + Join now, disabled until the name is filled) sits behind the
// modal. A Join click made while the dialog is visible is IGNORED — that
// is the live behaviour the old loop tripped over — while "Continue as
// guest" dismisses the dialog and reveals the prejoin screen.
const fakeSigninDialogPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body>
  <div id="dialog">
    <p>To join this meeting, sign in to the email account where you received the invite</p>
    <button id="guest" aria-label="Continue as guest">Continue as guest</button>
    <button id="signin" aria-label="Sign in with Google">Sign in with Google</button>
  </div>
  <div id="prejoin">
    <input id="name" placeholder="Your name" aria-label="Your name">
    <button id="join" aria-label="Join now" disabled>Join now</button>
  </div>
  <div id="call" style="display:none">
    <button id="leave" aria-label="Leave call">Leave call</button>
  </div>
<script>
  window.__guestClicks = 0;
  window.__joinClicks = 0;
  document.getElementById('name').addEventListener('input', function () {
    document.getElementById('join').disabled = this.value.trim() === '';
  });
  document.getElementById('guest').addEventListener('click', function () {
    window.__guestClicks++;
    document.getElementById('dialog').style.display = 'none';
  });
  document.getElementById('join').addEventListener('click', function () {
    if (document.getElementById('dialog').style.display !== 'none') return;
    window.__joinClicks++;
    document.getElementById('prejoin').style.display = 'none';
    document.getElementById('call').style.display = 'block';
    window.__tmPCs = [` + fakeTransportPC + `];
  });
</script>
</body></html>`

// fakeBlockedSigninPage is a blocked page that demands a sign-in: Google
// refuses the guest outright. No host arrival clears this — the guest flow
// cannot supply a sign-in — so the join must fail fast with the honest
// reason, never wait out the admit window blaming the host gate.
const fakeBlockedSigninPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body>
  <div id="blocked">You can't join this video call. Sign in with your Google account to join this meeting.</div>
</body></html>`

// fakeBlockedNeverLiftsPage is the classic host-gated page that never lifts:
// the gate wording is Google's own, but it never says the meeting hasn't
// started — so the timeout error must quote the page, not assert a host
// who hasn't started.
const fakeBlockedNeverLiftsPage = `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body>
  <div id="gate">You can't join this video call &nbsp; No one can join a meeting unless invited or admitted by the host &nbsp; Return to home screen</div>
</body></html>`

// recordingLogger captures engine log lines so a test can assert on what the
// loop actually logged (not just on its verdict).
type recordingLogger struct {
	mu   sync.Mutex
	msgs []string
}

func (l *recordingLogger) add(f string, a ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, fmt.Sprintf(f, a...))
}

func (l *recordingLogger) Debugf(f string, a ...interface{}) { l.add("[dbg] "+f, a...) }
func (l *recordingLogger) Infof(f string, a ...interface{})  { l.add(f, a...) }
func (l *recordingLogger) Warnf(f string, a ...interface{})  { l.add("[warn] "+f, a...) }
func (l *recordingLogger) Errorf(f string, a ...interface{}) { l.add("[err] "+f, a...) }

func (l *recordingLogger) contains(substr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range l.msgs {
		if strings.Contains(m, substr) {
			return true
		}
	}
	return false
}

// TestIntegrationSigninDialogClassifiesBeforePrejoin (T1): the sign-in dialog
// over the prejoin screen must classify as signin-dialog, not prejoin — the
// prejoin text ("Join now", name input) is visible behind the modal, so a
// prejoin-first classifier reads the dialog as the prejoin screen. Pre-fix
// this classified as prejoin.
func TestIntegrationSigninDialogClassifiesBeforePrejoin(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakeSigninDialogPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 30, 30, t)

	if stage, info := s.meetStage(); stage != "signin-dialog" {
		t.Fatalf("stage = %q (%s), want signin-dialog — the dialog over the prejoin screen must not read as prejoin", stage, info)
	}
}

// TestIntegrationSigninDialogGuestClickJoins (T2): the full flow — the bot
// must click "Continue as guest" exactly once, then fill the name and click
// Join now exactly once, and land in the meeting. Pre-fix the bot filled the
// name and clicked Join behind the modal (the fake ignores that click, like
// Google), so the join never landed and the loop timed out.
func TestIntegrationSigninDialogGuestClickJoins(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakeSigninDialogPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 30, 30, t)

	start := time.Now()
	if err := s.joinMeeting(); err != nil {
		t.Fatalf("joinMeeting failed on a sign-in dialog over an open meeting: %v", err)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("sign-in dialog join took %v; Continue as guest must clear the dialog fast", d)
	}
	if got := evaluate(t, page, `String(window.__guestClicks)`); got != "1" {
		t.Fatalf("Continue as guest clicked %s times, want exactly 1", got)
	}
	if got := evaluate(t, page, `String(window.__joinClicks)`); got != "1" {
		t.Fatalf("Join now clicked %s times, want exactly 1 (after the dialog cleared, never behind it)", got)
	}
	if got := evaluate(t, page, `document.getElementById('name').value`); got != "TeleMeet Bot" {
		t.Fatalf("name field = %q after joining, want the guest name", got)
	}
}

// TestBlockedEntryKind pins the split of a blocked excerpt into the three
// kinds the join loop must not conflate: only Google's own "hasn't started"
// wording may be reported as waiting for the host to start it; sign-in /
// permission wording is a guest refusal no host arrival clears; everything
// else is the classic waitable host gate.
func TestBlockedEntryKind(t *testing.T) {
	cases := []struct {
		name   string
		detail string
		want   string
	}{
		{"classic host gate", gMeetBlockedArticle, "host-gated"},
		{"no-one-can-join only", "no one can join a meeting unless invited or admitted by the host", "host-gated"},
		{"meeting has not started", "this meeting hasn't started yet — please wait for the host", "host-not-started"},
		{"waiting for host to start", "waiting for the host to start the meeting", "host-not-started"},
		{"host has not joined", "the host has not joined yet", "host-not-started"},
		{"sign-in demanded", "you can't join this video call. sign in with your google account to join this meeting.", "guest-refused"},
		{"signed-in account needed", "this meeting requires a signed in account", "guest-refused"},
		{"permission needed", "you need permission to join this meeting", "guest-refused"},
		{"not invited", "you're not invited to this meeting", "guest-refused"},
		{"empty", "", "host-gated"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := blockedEntryKind(tc.detail); got != tc.want {
				t.Fatalf("blockedEntryKind(%q) = %q, want %q", tc.detail, got, tc.want)
			}
		})
	}
}

// TestIntegrationBlockedSigninFailsFastHonestly (T3): a blocked page that
// demands a sign-in must fail fast with an error naming the guest refusal —
// never wait out the admit window and never blame the host gate. Pre-fix
// the loop waited the whole admit window and timed out with the host-gate
// error.
func TestIntegrationBlockedSigninFailsFastHonestly(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakeBlockedSigninPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 10, 10, t)

	start := time.Now()
	err := s.joinMeeting()
	if err == nil {
		t.Fatal("joinMeeting succeeded on a blocked page demanding a sign-in")
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Fatalf("sign-in refusal took %v to fail; it must fail fast, not wait out the admit window", d)
	}
	lower := strings.ToLower(err.Error())
	if !strings.Contains(lower, "guest entry") && !strings.Contains(lower, "sign-in") {
		t.Fatalf("error = %v, want it to name the guest-entry refusal", err)
	}
	if strings.Contains(lower, "host gate") || strings.Contains(lower, "waiting for host to start") {
		t.Fatalf("error = %v, must not blame the host gate for a sign-in refusal", err)
	}
}

// TestIntegrationReentryReclassifiesFresh (T4): every re-entry reload must
// leave a FRESH classification in the log. Session s-6b7d9068 logged one
// classification and then 19 reloads with no fresh page dump, so nobody
// could tell from the log what the page showed after each reload. Pre-fix
// the join still recovers (the loop re-read the page, it just never logged
// it) — this test pins the fresh observation line itself.
func TestIntegrationReentryReclassifiesFresh(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakeHostGatedPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")

	rec := &recordingLogger{}
	s := &Session{
		ID:       "s-reentry",
		MeetURL:  srv.URL + "/lookup/abc-defg-hij",
		state:    StateJoining,
		ctx:      context.Background(),
		meetPage: page,
		log:      rec,
		mgr: &Manager{
			meetCfg: MeetOptions{
				GuestName:          "TeleMeet Bot",
				PresentMode:        "tab",
				JoinTimeoutSeconds: 30,
				AdmitWaitSeconds:   30,
			},
			log:      testLogger{t},
			events:   make(chan Event, 128),
			sessions: map[SessionID]*Session{},
		},
	}

	if err := s.joinMeeting(); err != nil {
		t.Fatalf("joinMeeting failed on a host-gated meeting: %v", err)
	}
	if !rec.contains("re-entry attempt") || !rec.contains("fresh page stage=") {
		t.Fatalf("no fresh re-entry classification in the log; re-entry reloads must each leave a fresh page observation (log has %d lines)", len(rec.msgs))
	}
}

// TestIntegrationHostGateTimeoutIsHonest (T5): a host-gated page that never
// lifts must time out with an error that quotes Google's page and names
// BOTH configured budgets — never the old hardcoded "Google's host gate
// refused every entry attempt", which presented the bot's inference as
// Google's fact. Pre-fix the error carried exactly that hardcoded text.
func TestIntegrationHostGateTimeoutIsHonest(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakeBlockedNeverLiftsPage))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 5, 5, t)

	start := time.Now()
	err := s.joinMeeting()
	if err == nil {
		t.Fatal("joinMeeting succeeded on a host-gated meeting that never lifts")
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("host-gate timeout took %v; it must end at the configured budgets", d)
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "refused every entry attempt") {
		t.Fatalf("error = %v, must not present the bot's inference as Google's fact", err)
	}
	if !strings.Contains(msg, "join timeout 5s") || !strings.Contains(msg, "host-gate patience 5s") {
		t.Fatalf("error = %v, want it to name both configured budgets (join timeout + host-gate patience)", err)
	}
	if !strings.Contains(lower, "no one can join") {
		t.Fatalf("error = %v, want it to quote what Google's page actually said", err)
	}
}

// TestRecordDownloadDurationReplacesTagSpan pins the s-6b7d9068 download
// misattribution: the stage tracker times step 1 by "[N/6]" tags, but the
// tags fire out of order across the concurrent legs, so the tag span closed
// at 4.8s (the Chromium-launch time) while the real fetch took 29.6s. A
// measured fetch duration replaces the tag span on the card.
func TestRecordDownloadDurationReplacesTagSpan(t *testing.T) {
	s := newTrackedSession()
	s.mu.Lock()
	s.trackStageLocked(1)
	time.Sleep(5 * time.Millisecond)
	s.trackStageLocked(3) // closes 1 at ~5ms: the tag span, not the download
	s.mu.Unlock()

	if got := s.StageTimings()[0].Seconds; got > 1 {
		t.Fatalf("tag span for step 1 = %vs, want a few ms (setup check)", got)
	}
	s.recordStageDuration(1, 29600*time.Millisecond)
	tims := s.StageTimings()
	if len(tims) < 1 {
		t.Fatalf("timings = %+v, want at least step 1", tims)
	}
	if got := tims[0].Seconds; got < 29 || got > 30 {
		t.Fatalf("step 1 = %vs, want the measured download duration (~29.6s), not the tag span", got)
	}
}

// TestIntegrationSigninDialogGuestClickFromBackgroundTab (2026-12-23,
// session s-0f7b8964): the media tab was foreground and the Meet tab
// backgrounded; Google ignored all 3 "Continue as guest" clicks made on
// the hidden tab, and the join failed with "dialog would not dismiss".
// Proven live: the same click works the moment the Meet tab is brought
// to the front. The fake mirrors that: the guest click only counts while
// the document has focus. Pre-fix the handler never activated the Meet
// tab, so every click was swallowed; the fix activates it before clicking.
func TestIntegrationSigninDialogGuestClickFromBackgroundTab(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	pageHTML := strings.Replace(fakeSigninDialogPage,
		"document.getElementById('guest').addEventListener('click', function () {\n    window.__guestClicks++;",
		"document.getElementById('guest').addEventListener('click', function () {\n    if (!document.hasFocus()) return;\n    window.__guestClicks++;", 1)
	if pageHTML == fakeSigninDialogPage {
		t.Fatal("fake page patch did not apply")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(pageHTML))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	// The media leg's tab takes the foreground, backgrounding Meet —
	// exactly the s-0f7b8964 arrangement.
	media := openPage(t, b, srv.URL+"/media")
	if _, err := media.Activate(); err != nil {
		t.Fatalf("activate media tab: %v", err)
	}
	s := newJoinTestSession(page, srv.URL+"/lookup/abc-defg-hij", 30, 30, t)

	if err := s.joinMeeting(); err != nil {
		t.Fatalf("joinMeeting failed with Meet tab backgrounded behind media tab: %v", err)
	}
	if got := evaluate(t, page, `String(window.__guestClicks)`); got != "1" {
		t.Fatalf("Continue as guest effective clicks = %s, want exactly 1", got)
	}
	if got := evaluate(t, page, `String(window.__joinClicks)`); got != "1" {
		t.Fatalf("Join now clicked %s times, want exactly 1", got)
	}
}
