package engine

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// TestReloadIntervalBounds pins the fast-join re-entry ladder: the first
// re-request comes after ~2s and the cadence caps at 10s (old ladder was
// 2.5/4/6/10/15s). The jitter is 0..500ms on top of each base.
func TestReloadIntervalBounds(t *testing.T) {
	cases := []struct {
		attempts int
		lo, hi   time.Duration
	}{
		{0, 2 * time.Second, 2500 * time.Millisecond},
		{1, 3 * time.Second, 3500 * time.Millisecond},
		{2, 5 * time.Second, 5500 * time.Millisecond},
		{4, 8 * time.Second, 8500 * time.Millisecond},
		{5, 10 * time.Second, 10500 * time.Millisecond},
		{50, 10 * time.Second, 10500 * time.Millisecond},
	}
	for _, c := range cases {
		d := reloadInterval(c.attempts)
		if d < c.lo || d > c.hi {
			t.Fatalf("reloadInterval(%d) = %v, want [%v, %v]", c.attempts, d, c.lo, c.hi)
		}
	}
}

// pollerTestSession is the minimal Session the name-fill poller installer
// needs: the configured guest name and a logger. No browser session, no
// manager lifecycle — the poller itself is installed on a bare test page.
func pollerTestSession() *Session {
	return &Session{
		ID:  "s-poller-test",
		mgr: &Manager{meetCfg: MeetOptions{GuestName: "TeleMeet Bot"}},
		log: dummyLogger{},
	}
}

// waitInputValue polls a page expression until it equals want or the
// timeout passes, and reports the last value seen.
func waitInputValue(t *testing.T, p *rod.Page, js, want string, timeout time.Duration) (string, bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		last = evaluate(t, p, js)
		if last == want {
			return last, true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return last, false
}

func TestNameFillPollerFillsOnAppear(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	// The name field renders late (React): it appears 300ms after load.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body>
<script>setTimeout(() => { const i = document.createElement('input'); i.placeholder = 'Your name'; document.body.appendChild(i); }, 300);</script>
</body></html>`))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	p, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	// Install exactly like openMeet does, before the navigation.
	pollerTestSession().installNameFillPoller(p)
	if err := p.Timeout(30 * time.Second).Navigate(srv.URL); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	_ = p.WaitLoad()

	// The Go-side fill is never called here: if the value becomes the
	// name, only the in-page poller could have filled it.
	if last, ok := waitInputValue(t, p, `document.querySelector('input') ? document.querySelector('input').value : ''`, "TeleMeet Bot", 5*time.Second); !ok {
		t.Fatalf("name field was not filled in-page within 5s; last value %q", last)
	}
}

func TestNameFillPollerSkipsPasswordAndTypedText(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body>
<input type="password" placeholder="Password">
<input placeholder="Your name" value="Somebody Else">
</body></html>`))
	}))
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	p, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	pollerTestSession().installNameFillPoller(p)
	if err := p.Timeout(30 * time.Second).Navigate(srv.URL); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	_ = p.WaitLoad()
	time.Sleep(1500 * time.Millisecond)

	if v := evaluate(t, p, `document.querySelector('input[type="password"]').value`); v != "" {
		t.Fatalf("poller filled the password field: %q", v)
	}
	if v := evaluate(t, p, `document.querySelector('input[placeholder="Your name"]').value`); v != "Somebody Else" {
		t.Fatalf("poller clobbered user-typed text: got %q, want %q", v, "Somebody Else")
	}
}

func TestNameFillPollerSurvivesNavigation(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body><input placeholder="Your name"></body></html>`))
	})
	mux.HandleFunc("/b", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!doctype html><html><body><input placeholder="Your name"></body></html>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	b, closeFn := newTestBrowser(t)
	defer closeFn()
	p, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		t.Fatalf("new page: %v", err)
	}
	// Installed once, before the first navigation — like openMeet.
	pollerTestSession().installNameFillPoller(p)
	if err := p.Timeout(30 * time.Second).Navigate(srv.URL + "/a"); err != nil {
		t.Fatalf("navigate /a: %v", err)
	}
	_ = p.WaitLoad()
	if last, ok := waitInputValue(t, p, `document.querySelector('input') ? document.querySelector('input').value : ''`, "TeleMeet Bot", 5*time.Second); !ok {
		t.Fatalf("name field on /a was not filled in-page; last value %q", last)
	}
	// Same tab, new document — the re-entry path (reopenMeet navigates
	// the same tab). The poller must still be live without re-installing.
	if err := p.Timeout(30 * time.Second).Navigate(srv.URL + "/b"); err != nil {
		t.Fatalf("navigate /b: %v", err)
	}
	_ = p.WaitLoad()
	if last, ok := waitInputValue(t, p, `document.querySelector('input') ? document.querySelector('input').value : ''`, "TeleMeet Bot", 5*time.Second); !ok {
		t.Fatalf("name field on /b was not filled in-page after navigation; last value %q", last)
	}
}
