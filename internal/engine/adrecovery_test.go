package engine

// Browser tests for the ad-loop fix (PR #97 second half): an ad break must
// never cost a reload, a reload must resume where the video was, and a
// recovery that lands on an ad must not count as recovered.
//
// Every test drives a real Chromium against a loopback fixture page so the
// ad probe, the readiness wait and the playback verifier all run for real.
// The fixture server counts requests, which is how a test proves a reload
// did or did not happen: a navigation re-requests the page.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// adRecoveryDoc renders a YouTube-shaped watch page: #movie_player with a
// live canvas-stream video (real pixels, an advancing position), optionally
// an ad overlay, optionally no video element at all (the state an ad break
// leaves behind when it swaps the element out).
//
// adMs >= 0 mounts the overlay and removes it after adMs milliseconds;
// adMs < 0 means no ad surface at all.
func adRecoveryDoc(adMs int, withVideo bool) string {
	video := ""
	script := ""
	if withVideo {
		video = `<video id="v" muted playsinline style="width:900px;height:506px"></video>`
		script = `<script>
let frame = 0;
const c = document.createElement('canvas');
c.width = 640; c.height = 360;
const ctx = c.getContext('2d');
function draw() {
  frame++;
  const g = ctx.createLinearGradient(0, 0, c.width, c.height);
  const hue = (frame * 3) % 360;
  g.addColorStop(0, 'hsl(' + hue + ',70%,55%)');
  g.addColorStop(1, 'hsl(' + ((hue + 120) % 360) + ',70%,45%)');
  ctx.fillStyle = g; ctx.fillRect(0, 0, c.width, c.height);
  requestAnimationFrame(draw);
}
draw();
const v = document.getElementById('v');
v.srcObject = c.captureStream(30);
v.play().catch(() => {});
</script>`
	}
	overlay := ""
	if adMs >= 0 {
		overlay = `<div class="ytp-ad-player-overlay" style="position:absolute;inset:0;background:rgba(0,0,0,.25)"></div>`
		script += fmt.Sprintf(`<script>setTimeout(() => { const o = document.querySelector('.ytp-ad-player-overlay'); if (o) o.remove(); }, %d);</script>`, adMs)
	}
	return `<!doctype html><html><head><meta charset="utf-8"><title>TeleMeet Media</title>
<style>
 html,body{margin:0;background:#0f0f0f;overflow:hidden;color:#fff;font-family:sans-serif}
 #movie_player{position:relative;width:900px;height:506px;background:#000}
 #movie_player video{width:900px;height:506px;background:#000}
</style></head>
<body>
<div id="movie_player">` + video + overlay + `</div>` + script + `
</body></html>`
}

// countingServer serves adRecoveryDoc and counts requests. When firstBroken
// is set, the first request serves a page with no video element at all (the
// swapped-out state); later requests serve the playable page. The hit count
// is the test's proof of whether a reload happened.
type countingServer struct {
	srv         *httptest.Server
	mu          sync.Mutex
	count       int
	firstBroken bool
	adMs        int
}

func newCountingServer(t *testing.T, firstBroken bool, adMs int) *countingServer {
	t.Helper()
	cs := &countingServer{firstBroken: firstBroken, adMs: adMs}
	cs.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Count only the page itself: Chrome also asks for /favicon.ico,
		// which is not a reload.
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		cs.mu.Lock()
		cs.count++
		n := cs.count
		cs.mu.Unlock()
		w.Header().Set("Content-Type", "text/html")
		if cs.firstBroken && n == 1 {
			_, _ = w.Write([]byte(adRecoveryDoc(-1, false)))
			return
		}
		_, _ = w.Write([]byte(adRecoveryDoc(cs.adMs, true)))
	}))
	t.Cleanup(cs.srv.Close)
	return cs
}

func (cs *countingServer) hits() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.count
}

// TestIntegrationMediaHealthAdBreakIsNotUnhealthy drives mediaHealth against
// the exact live signature: a video element swapped out (no video at all)
// while a YouTube ad overlay is on screen. That must read as healthy (an
// ad, not a dead player); the same page without the overlay must read as
// unhealthy.
func TestIntegrationMediaHealthAdBreakIsNotUnhealthy(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	b, closeFn := newTestBrowser(t)
	defer closeFn()

	cfg := BrowserConfig{Executable: browserBin(t), Headless: true, WindowWidth: 1280, WindowHeight: 800}

	// With the ad overlay: healthy-but-in-ad, even with no video element.
	adURL, err := players.playerURL(adRecoveryDoc(60000, false))
	if err != nil {
		t.Fatalf("serve ad fixture: %v", err)
	}
	adPage := openPage(t, b, adURL)
	defer func() { _ = adPage.Close() }()
	s := &Session{
		ID: "s-ad-health", MediaKind: MediaYouTube,
		state: StateStreaming, log: testLogger{t},
		mediaPage: adPage,
		mgr:       &Manager{browserCfg: cfg, log: testLogger{t}},
	}
	if reason, st, err := s.mediaHealth(); err != nil {
		t.Fatalf("mediaHealth on an ad break: %v", err)
	} else if reason != "" {
		t.Fatalf("mediaHealth on an ad break = %q, want \"\" (an ad is not unhealth)", reason)
	} else if !st.Ad {
		t.Fatalf("mediaHealth on an ad break did not flag Ad: %+v", st)
	}

	// Without the overlay: the same missing video is genuinely unhealthy.
	plainURL, err := players.playerURL(adRecoveryDoc(-1, false))
	if err != nil {
		t.Fatalf("serve plain fixture: %v", err)
	}
	plainPage := openPage(t, b, plainURL)
	defer func() { _ = plainPage.Close() }()
	s.mediaPage = plainPage
	if reason, _, err := s.mediaHealth(); err != nil {
		t.Fatalf("mediaHealth without an ad: %v", err)
	} else if reason == "" {
		t.Fatal("mediaHealth without an ad returned healthy for a tab with no video element")
	} else if !strings.Contains(reason, "no video element") {
		t.Fatalf("mediaHealth without an ad = %q, want the no-video-element reason", reason)
	}
}

// TestIntegrationRecoverMediaNonSkippableAdWaitsItOutNoReload is the core
// ad-loop regression: a non-skippable ad (overlay, no skip button) must be
// waited out, not reloaded. The ad lasts 25s, longer than the old code's
// 20s waitMediaReady timeout: on the old code the wait expires and the tab
// is reloaded mid-ad (hits == 2); on the new code the ad is waited out
// (90s bound) and the tab is never reloaded (hits == 1). The request
// count proves no navigation happened.
func TestIntegrationRecoverMediaNonSkippableAdWaitsItOutNoReload(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	b, closeFn := newTestBrowser(t)
	defer closeFn()

	cfg := BrowserConfig{Executable: browserBin(t), Headless: true, WindowWidth: 1280, WindowHeight: 800}
	cs := newCountingServer(t, false, 25000)
	media := openPage(t, b, cs.srv.URL)
	defer func() { _ = media.Close() }()

	s := &Session{
		ID: "s-ad-wait", MediaURL: cs.srv.URL, MediaKind: MediaYouTube,
		state: StateStreaming, log: testLogger{t},
		mediaPage: media,
		mgr:       &Manager{browserCfg: cfg, log: testLogger{t}},
	}
	start := time.Now()
	if err := s.recoverMedia("test: non-skippable ad"); err != nil {
		t.Fatalf("recoverMedia during a non-skippable ad: %v", err)
	}
	if took := time.Since(start); took < 2*time.Second {
		t.Fatalf("recoverMedia returned after %s: it did not wait the ad out", took)
	}
	if got := cs.hits(); got != 1 {
		t.Fatalf("media page was requested %d times, want 1 (recovery must not reload for an ad)", got)
	}
	// The ad is gone and the content is playing again.
	if st, err := probeAdSkip(media); err != nil {
		t.Fatalf("probe after recovery: %v", err)
	} else if st.Ad {
		t.Fatalf("ad still reported after recovery: %s", st.describe())
	}
}

// TestIntegrationRecoverMediaNoAdStillUnreadyReloads proves the other side
// of the same decision: with NO ad playing, a tab that never becomes ready
// still gets the reload it always had. The first load is broken (no video
// element); the reload serves the playable page.
func TestIntegrationRecoverMediaNoAdStillUnreadyReloads(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	b, closeFn := newTestBrowser(t)
	defer closeFn()

	cfg := BrowserConfig{Executable: browserBin(t), Headless: true, WindowWidth: 1280, WindowHeight: 800}
	cs := newCountingServer(t, true, -1)
	media := openPage(t, b, cs.srv.URL)
	defer func() { _ = media.Close() }()

	s := &Session{
		ID: "s-reload", MediaURL: cs.srv.URL, MediaKind: MediaPage,
		state: StateStreaming, log: testLogger{t},
		mediaPage: media,
		mgr:       &Manager{browserCfg: cfg, log: testLogger{t}},
	}
	if err := s.recoverMedia("test: player never ready"); err != nil {
		t.Fatalf("recoverMedia on a broken tab: %v", err)
	}
	if got := cs.hits(); got < 2 {
		t.Fatalf("media page was requested %d times, want >= 2 (an unready tab with no ad must be reloaded)", got)
	}
}

// TestIntegrationRecoverMediaReloadResumesPosition proves a recovery reload
// seeks back to the last known-good position instead of restarting the
// video: the session was at 60s, so the reload must seek to 58s.
func TestIntegrationRecoverMediaReloadResumesPosition(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	b, closeFn := newTestBrowser(t)
	defer closeFn()

	cfg := BrowserConfig{Executable: browserBin(t), Headless: true, WindowWidth: 1280, WindowHeight: 800}
	cs := newCountingServer(t, true, -1)
	media := openPage(t, b, cs.srv.URL)
	defer func() { _ = media.Close() }()

	s := &Session{
		ID: "s-resume", MediaURL: cs.srv.URL, MediaKind: MediaPage,
		state: StateStreaming, log: testLogger{t},
		mediaPage: media,
		mgr:       &Manager{browserCfg: cfg, log: testLogger{t}},
	}
	s.mu.Lock()
	s.cur = 60
	s.lastGoodPos = 60
	s.mu.Unlock()
	var seekToArg float64 = -1
	s.SetMediaRunForTesting(func(action string, arg float64) (MediaStatus, error) {
		switch action {
		case "seekStatus":
			return MediaStatus{OK: true, Ready: 4, Seekable: 1, Duration: 120, CurrentTime: 60}, nil
		case "seekTo":
			seekToArg = arg
			return MediaStatus{OK: true, Ready: 4, Seekable: 1, Duration: 120, CurrentTime: arg}, nil
		default:
			return MediaStatus{OK: true, Ready: 4, Seekable: 1, Duration: 120, CurrentTime: 60}, nil
		}
	})
	if err := s.recoverMedia("test: player never ready, resume"); err != nil {
		t.Fatalf("recoverMedia on a broken tab: %v", err)
	}
	if got := cs.hits(); got < 2 {
		t.Fatalf("media page was requested %d times, want >= 2 (a reload must have happened)", got)
	}
	if seekToArg != 58 {
		t.Fatalf("resume seek target = %.1fs, want 58s (last good position 60s minus 2s)", seekToArg)
	}
}

// TestIntegrationPlayMediaSetsYouTubeVolume100 proves playMedia sets the
// YouTube volume explicitly to full: a video left at 30% by the profile
// must read back at 100% after play.
func TestIntegrationPlayMediaSetsYouTubeVolume100(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	b, closeFn := newTestBrowser(t)
	defer closeFn()

	cfg := BrowserConfig{Executable: browserBin(t), Headless: true, WindowWidth: 1280, WindowHeight: 800}
	mediaURL, err := players.playerURL(mediaPresentationDoc())
	if err != nil {
		t.Fatalf("serve media fixture: %v", err)
	}
	media := openPage(t, b, mediaURL)
	defer func() { _ = media.Close() }()

	if got := evaluate(t, media, `document.getElementById('v').volume = 0.3, document.getElementById('v').volume`); got != "0.3" {
		t.Fatalf("could not preset the video volume: %q", got)
	}
	s := &Session{
		ID: "s-volume", MediaURL: mediaURL, MediaKind: MediaYouTube, AudioLang: "fa",
		state: StateStreaming, log: testLogger{t},
		mediaPage: media,
		mgr:       &Manager{browserCfg: cfg, log: testLogger{t}},
	}
	if err := s.playMedia(); err != nil {
		t.Fatalf("playMedia: %v", err)
	}
	if got := evaluate(t, media, `document.getElementById('v').volume`); got != "1" {
		t.Fatalf("video volume after playMedia = %q, want 1 (100%%)", got)
	}
}
