package engine

// Integration tests for the "you are the only one here" stay handler:
// the detector and clicker run against a faithful DOM fixture of Meet's
// empty-call prompt in a real Chromium — the dialog text, the Stay/Leave
// buttons, and the re-appearance that the watch loop must answer again.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// aloneFixtureDoc renders a Meet-shaped page carrying the empty-call
// prompt. dialogText is the prompt's sentence, stayLabel / leaveLabel are
// the two buttons; clicking either records the choice in window.__clicked
// and hides the dialog (the way Meet dismisses it after an answer).
func aloneFixtureDoc(dialogText, stayLabel, leaveLabel string) string {
	return `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title>
<style>button{display:inline-block;margin:8px;padding:6px 12px}</style></head>
<body>
  <div id="meeting">
    <div id="alone-dialog" role="dialog" style="display:block">
      <div>` + dialogText + `</div>
      <div>Only you are in this meeting right now.</div>
      <button id="stay" onclick="window.__clicked='stay'; document.getElementById('alone-dialog').style.display='none'">` + stayLabel + `</button>
      <button id="leave" onclick="window.__clicked='leave'; document.getElementById('alone-dialog').style.display='none'">` + leaveLabel + `</button>
    </div>
  </div>
<script>window.__clicked='';</script>
</body></html>`
}

// aloneSession builds a session whose Meet tab is the fixture page.
func aloneSession(t *testing.T, doc string) (*Session, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(doc))
	}))
	t.Cleanup(srv.Close)

	b, closeFn := newTestBrowser(t)
	t.Cleanup(closeFn)
	page := openPage(t, b, srv.URL+"/lookup/abc-defg-hij")
	t.Cleanup(func() { _ = page.Close() })

	s := &Session{
		ID:       "s-alone",
		MeetURL:  srv.URL,
		meetPage: page,
		log:      testLogger{t},
		ctx:      context.Background(),
		state:    StateStreaming,
	}
	return s, srv
}

func clickedChoice(t *testing.T, s *Session) string {
	t.Helper()
	return evaluate(t, s.meetTab(), `window.__clicked || ""`)
}

// TestIntegrationAloneDialogStayIsClicked proves the handler answers the
// empty-call prompt with "Stay in call" — and never with "Leave call".
func TestIntegrationAloneDialogStayIsClicked(t *testing.T) {
	s, _ := aloneSession(t, aloneFixtureDoc("You're the only one here", "Stay in call", "Leave call"))

	st, ok := s.probeAloneDialog()
	if !ok || st == nil || !st.Alone {
		t.Fatalf("probe = %+v ok=%v, want alone=true", st, ok)
	}
	if st.StayLabel != "stay in call" {
		t.Fatalf("stayLabel = %q, want %q", st.StayLabel, "stay in call")
	}

	clicked, label := s.clickStayInCall()
	if !clicked || label != "stay in call" {
		t.Fatalf("click = (%v, %q), want (true, \"stay in call\")", clicked, label)
	}
	if got := clickedChoice(t, s); got != "stay" {
		t.Fatalf("clicked = %q, want \"stay\" (the leave button must never be pressed)", got)
	}

	// The dialog is gone after the answer: the next probe is quiet.
	after, ok := s.probeAloneDialog()
	if !ok || after == nil {
		t.Fatalf("probe after answer failed (ok=%v)", ok)
	}
	if after.Alone {
		t.Fatal("dialog still reported after it was answered")
	}
}

// TestIntegrationAloneDialogReappearsIsAnsweredAgain proves the watch
// loop's job: when the prompt comes back later in the session, it is
// answered again — the handler is stateless, the dialog's absence is the
// only state.
func TestIntegrationAloneDialogReappearsIsAnsweredAgain(t *testing.T) {
	s, _ := aloneSession(t, aloneFixtureDoc("You're the only one here", "Stay in call", "Leave call"))

	s.checkAloneDialog()
	if got := clickedChoice(t, s); got != "stay" {
		t.Fatalf("first answer clicked = %q, want \"stay\"", got)
	}
	// The prompt comes back (Meet re-shows it after a few minutes alone).
	_ = evaluate(t, s.meetTab(), `window.__clicked=''`)
	_ = evaluate(t, s.meetTab(), `document.getElementById('alone-dialog').style.display='block'`)
	s.checkAloneDialog()
	if got := clickedChoice(t, s); got != "stay" {
		t.Fatalf("second answer clicked = %q, want \"stay\"", got)
	}
}

// TestIntegrationAloneDialogLabelVariants proves the matcher is robust to
// the label shapes Meet actually uses: the long sentence form and the
// short "Stay in" button.
func TestIntegrationAloneDialogLabelVariants(t *testing.T) {
	cases := []struct {
		name      string
		text      string
		stay      string
		leave     string
		wantLabel string
	}{
		{name: "long sentence + short stay", text: "You are the only one here", stay: "Stay in", leave: "Leave now", wantLabel: "stay in"},
		{name: "short sentence + stay in the call", text: "You're the only one here", stay: "Stay in the call", leave: "Leave call", wantLabel: "stay in the call"},
		{name: "bare stay", text: "You're the only one here", stay: "Stay", leave: "Leave", wantLabel: "stay"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := aloneSession(t, aloneFixtureDoc(tc.text, tc.stay, tc.leave))
			clicked, label := s.clickStayInCall()
			if !clicked || label != tc.wantLabel {
				t.Fatalf("click = (%v, %q), want (true, %q)", clicked, label, tc.wantLabel)
			}
			if got := clickedChoice(t, s); got != "stay" {
				t.Fatalf("clicked = %q, want \"stay\"", got)
			}
		})
	}
}

// TestIntegrationAloneDialogAbsentIsNotAnError proves a meeting page with
// no prompt is left completely alone: no probe false positive, no click.
func TestIntegrationAloneDialogAbsentIsNotAnError(t *testing.T) {
	doc := `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body><div id="meeting"><button aria-label="Present now">Present now</button></div>
<script>window.__clicked='';</script></body></html>`
	s, _ := aloneSession(t, doc)

	st, ok := s.probeAloneDialog()
	if !ok || st == nil {
		t.Fatalf("probe failed (ok=%v)", ok)
	}
	if st.Alone {
		t.Fatal("false positive: no dialog, but probe says alone")
	}
	if clicked, label := s.clickStayInCall(); clicked || label != "" {
		t.Fatalf("click = (%v, %q) on a page with no dialog", clicked, label)
	}
	if got := clickedChoice(t, s); got != "" {
		t.Fatalf("clicked = %q on a clean page", got)
	}
	// checkAloneDialog is the watch entry point: it must be a no-op here.
	s.checkAloneDialog()
	if got := clickedChoice(t, s); got != "" {
		t.Fatalf("checkAloneDialog clicked %q on a clean page", got)
	}
}

// TestAloneDialogDetectorNeverMatchesLeave is the guard-rail unit test:
// a dialog with ONLY a leave button (no stay button) must never be
// clicked, whatever the text says. It runs against the detector's JS
// through the same probe path, with a stay-less fixture.
func TestIntegrationAloneDialogLeaveOnlyIsNeverClicked(t *testing.T) {
	doc := `<!doctype html>
<html><head><meta charset="utf-8"><title>Meet</title></head>
<body>
  <div role="dialog" style="display:block">
    <div>You're the only one here</div>
    <button id="leave" onclick="window.__clicked='leave'">Leave now</button>
  </div>
<script>window.__clicked='';</script>
</body></html>`
	s, _ := aloneSession(t, doc)

	st, ok := s.probeAloneDialog()
	if !ok || st == nil {
		t.Fatalf("probe failed (ok=%v)", ok)
	}
	if st.Alone {
		t.Fatal("probe says alone with no stay button present — the clicker would have nothing safe to press")
	}
	if clicked, _ := s.clickStayInCall(); clicked {
		t.Fatal("clicked something with no stay button on the page")
	}
	if got := clickedChoice(t, s); got != "" {
		t.Fatalf("clicked = %q with no stay button", got)
	}
}
