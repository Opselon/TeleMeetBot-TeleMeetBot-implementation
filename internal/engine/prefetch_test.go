package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod"

	mediateam "github.com/Opselon/TeleMeetBot/internal/media"
)

// fakeBGDownloader stands in for the media-manager fetch. It records every
// start, can block (honouring ctx), emit progress, create a partial file
// before blocking/failing, and registers completed files with the real
// media manager so lease/free behaviour is the production one.
type fakeBGDownloader struct {
	mu        sync.Mutex
	dir       string
	mgr       *mediateam.Manager
	started   []string
	maxBytes  []int64
	partials  []string
	block     chan struct{} // when non-nil, downloads wait for close or ctx
	blockOnly int           // only the first N downloads block (0 = all)
	err       error
	progress  []mediateam.Progress
	// partialGoneAtStart records, for each start after the first, whether
	// the previous partial was already deleted when this download began.
	partialGoneAtStart []bool
}

func (f *fakeBGDownloader) run(ctx context.Context, target MediaTarget, dlID string, maxBytes int64, progress func(mediateam.Progress)) (*downloadResult, error) {
	f.mu.Lock()
	f.started = append(f.started, target.URL)
	f.maxBytes = append(f.maxBytes, maxBytes)
	call := len(f.started)
	if call > 1 && len(f.partials) > 0 {
		_, statErr := os.Stat(f.partials[len(f.partials)-1])
		f.partialGoneAtStart = append(f.partialGoneAtStart, os.IsNotExist(statErr))
	}
	block := f.block
	if f.blockOnly > 0 && call > f.blockOnly {
		block = nil
	}
	err := f.err
	events := append([]mediateam.Progress{}, f.progress...)
	f.mu.Unlock()

	for _, ev := range events {
		ev.ID = dlID
		ev.URL = target.URL
		progress(ev)
	}
	// A partial file exists while the download runs, like a real fetch.
	partial := filepath.Join(f.dir, dlID+".mp4.part")
	_ = os.WriteFile(partial, []byte("partial"), 0o600)
	f.mu.Lock()
	f.partials = append(f.partials, partial)
	f.mu.Unlock()

	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	final := filepath.Join(f.dir, dlID+".mp4")
	body := make([]byte, 2048)
	if werr := os.WriteFile(final, body, 0o600); werr != nil {
		return nil, werr
	}
	_ = os.Remove(partial)
	localURL := "http://127.0.0.1/media/" + dlID
	if f.mgr != nil {
		if u, rerr := f.mgr.RegisterLocal(dlID, final, target.URL, "video/mp4", int64(len(body))); rerr == nil && u != "" {
			localURL = u
		}
	}
	return &downloadResult{ID: dlID, LocalURL: localURL, Path: final, Bytes: int64(len(body)), Via: "test"}, nil
}

func (f *fakeBGDownloader) startedURLs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.started...)
}

func (f *fakeBGDownloader) setErr(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

// newPrefetchSession builds a Download-mode streaming session with a real
// media manager, a registered current local file, and the fake fetcher.
func newPrefetchSession(t *testing.T) (*Session, *fakeBGDownloader, *switchRecorder, string) {
	t.Helper()
	dir := t.TempDir()
	mgr := newDownloadManager(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	rec := newSwitchRecorder()
	s := &Session{
		ID:        "s-prefetch",
		MediaURL:  "https://example.com/current.mp4",
		MediaKind: MediaDirect,
		TabTitle:  "TeleMeet Media",
		state:     StateStreaming,
		detail:    "[6/6] Streaming live",
		created:   time.Now(),
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
		mediaPage: &rod.Page{},
		playMode:  mediateam.ModeDownload,
		mgr:       mgr,
		switchRun: rec.run,
	}
	// Current track: a real registered, leased local file.
	curPath := filepath.Join(dir, "ses-s-prefetch.mp4")
	if err := os.WriteFile(curPath, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	mm := mgr.MediaManager()
	curURL, err := mm.RegisterLocal("ses-s-prefetch", curPath, s.MediaURL, "video/mp4", 4096)
	if err != nil {
		t.Fatal(err)
	}
	s.localFile = &localMedia{id: "ses-s-prefetch", url: curURL, path: curPath, bytes: 4096, via: "test"}
	s.leaseMedia(&downloadResult{ID: "ses-s-prefetch"})
	s.InitQueue(s.MediaURL, nil)

	fake := &fakeBGDownloader{dir: dir, mgr: mm}
	s.bgDownloadRun = fake.run
	s.bgFreeBytes = func() (int64, bool) { return 100 * 1024 * 1024 * 1024, true }
	return s, fake, rec, curPath
}

func waitPendingPhase(t *testing.T, s *Session, phase string) PendingSwitch {
	t.Helper()
	var ps PendingSwitch
	waitFor(t, func() bool {
		ps = s.Snapshot().PendingSwitch
		return ps.Active && ps.Phase == phase
	}, "pending never reached phase "+phase)
	return ps
}

// Enqueueing during playback starts the background download of the
// next-up item immediately — and only that one, however many items are
// queued behind it (current + one pending invariant).
func TestEnqueueStartsPrefetchImmediatelyOnlyNextUp(t *testing.T) {
	s, fake, _, _ := newPrefetchSession(t)
	fake.block = make(chan struct{})

	urls := []string{
		"https://example.com/next1.mp4",
		"https://example.com/next2.mp4",
		"https://example.com/next3.mp4",
		"https://example.com/next4.mp4",
		"https://example.com/next5.mp4",
	}
	if _, err := s.Enqueue(urls...); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	// Download began without any switch tap, for the next-up item only.
	waitFor(t, func() bool { return len(fake.startedURLs()) == 1 }, "prefetch never started on enqueue")
	if got := fake.startedURLs()[0]; got != urls[0] {
		t.Fatalf("prefetching %q, want next-up %q", got, urls[0])
	}
	ps := waitPendingPhase(t, s, PendingDownloading)
	if ps.URL != urls[0] || ps.SwitchWhenReady {
		t.Fatalf("pending = %+v, want plain prefetch of next-up", ps)
	}
	if got := s.Snapshot().MediaURL; got != "https://example.com/current.mp4" {
		t.Fatalf("current changed during prefetch: %q", got)
	}
	close(fake.block)
	waitPendingPhase(t, s, PendingReady)
	// Ready does not cascade into prefetching the rest of the queue.
	time.Sleep(50 * time.Millisecond)
	if got := fake.startedURLs(); len(got) != 1 {
		t.Fatalf("started %v, want exactly one pending download with 5 queued", got)
	}
}

// Switch now on a ready prefetch is instant: no download at tap time,
// previous file deleted after the switch, and the following item starts
// prefetching.
func TestSwitchNowInstantWhenPrefetchedReady(t *testing.T) {
	s, fake, rec, curPath := newPrefetchSession(t)
	if _, err := s.Enqueue("https://example.com/next1.mp4", "https://example.com/next2.mp4"); err != nil {
		t.Fatal(err)
	}
	waitPendingPhase(t, s, PendingReady)

	if err := s.JumpTo(1); err != nil {
		t.Fatalf("JumpTo: %v", err)
	}
	if _, cur := s.QueueSnapshot(); cur != 1 {
		t.Fatalf("cursor = %d, want 1 after instant switch", cur)
	}
	if got := s.Snapshot().MediaURL; got != "https://example.com/next1.mp4" {
		t.Fatalf("MediaURL = %q", got)
	}
	if len(rec.urls()) != 1 {
		t.Fatalf("switch attempts = %v, want one", rec.urls())
	}
	if _, err := os.Stat(curPath); !os.IsNotExist(err) {
		t.Fatalf("previous file not deleted after switch: %v", err)
	}
	s.mu.RLock()
	newPath := ""
	if s.localFile != nil {
		newPath = s.localFile.path
	}
	s.mu.RUnlock()
	if newPath == "" {
		t.Fatal("no local file adopted after switch")
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("adopted file missing: %v", err)
	}
	// Keep prefetching: the new next-up item starts downloading, and the
	// switched-to item was downloaded exactly once overall.
	waitFor(t, func() bool { return len(fake.startedURLs()) == 2 }, "next-up after advance never prefetched")
	if got := fake.startedURLs(); got[0] != "https://example.com/next1.mp4" || got[1] != "https://example.com/next2.mp4" {
		t.Fatalf("downloads = %v, want [next1 next2] (no re-download at tap)", got)
	}
	waitPendingPhase(t, s, PendingReady)
}

// Switch now while the prefetch is still downloading shows progress and
// switches automatically when ready — the download does not restart.
func TestSwitchNowWaitsWithProgressAndAutoSwitches(t *testing.T) {
	s, fake, _, curPath := newPrefetchSession(t)
	fake.block = make(chan struct{})
	fake.progress = []mediateam.Progress{{Bytes: 500, Total: 1000, Speed: 100, Percent: 50, ETA: 5}}
	if _, err := s.Enqueue("https://example.com/next1.mp4"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(fake.startedURLs()) == 1 }, "prefetch never started")

	if err := s.JumpTo(1); err != nil {
		t.Fatalf("JumpTo (deferred): %v", err)
	}
	if _, cur := s.QueueSnapshot(); cur != 0 {
		t.Fatalf("cursor moved before download ready: %d", cur)
	}
	ps := s.Snapshot().PendingSwitch
	if !ps.Active || ps.Phase != PendingDownloading || !ps.SwitchWhenReady {
		t.Fatalf("pending = %+v, want armed downloading", ps)
	}
	if ps.Percent != 50 || ps.Bytes != 500 || ps.Total != 1000 || ps.Speed != 100 || ps.ETASeconds != 5 {
		t.Fatalf("progress = %+v, want 50%% 500/1000 speed 100 eta 5", ps)
	}
	if got := s.Snapshot().MediaURL; got != "https://example.com/current.mp4" {
		t.Fatalf("current stopped playing during download: %q", got)
	}

	close(fake.block)
	waitFor(t, func() bool {
		_, cur := s.QueueSnapshot()
		return cur == 1 && s.Snapshot().MediaURL == "https://example.com/next1.mp4"
	}, "auto-switch on ready never landed")
	if got := fake.startedURLs(); len(got) != 1 {
		t.Fatalf("downloads = %v, want the original prefetch only", got)
	}
	if _, err := os.Stat(curPath); !os.IsNotExist(err) {
		t.Fatalf("previous file not deleted after auto-switch: %v", err)
	}
}

// Auto-advance at the end of the current track uses the prefetched file.
func TestAutoAdvanceUsesPrefetchAndDeletesPrevious(t *testing.T) {
	s, fake, _, curPath := newPrefetchSession(t)
	if _, err := s.Enqueue("https://example.com/next1.mp4"); err != nil {
		t.Fatal(err)
	}
	waitPendingPhase(t, s, PendingReady)

	if action := s.handleQueueEnded(); action != queueEndNext {
		t.Fatalf("queue end action = %v, want next", action)
	}
	waitFor(t, func() bool {
		_, cur := s.QueueSnapshot()
		return cur == 1
	}, "auto-advance never landed")
	if got := fake.startedURLs(); len(got) != 1 {
		t.Fatalf("downloads = %v, want prefetch only (no download at advance)", got)
	}
	if _, err := os.Stat(curPath); !os.IsNotExist(err) {
		t.Fatalf("previous file not deleted after auto-advance: %v", err)
	}
}

// Cancel deletes the partial and leaves current playback untouched.
func TestCancelBackgroundSwitchCleansPartialKeepsCurrent(t *testing.T) {
	s, fake, _, curPath := newPrefetchSession(t)
	fake.block = make(chan struct{})
	if _, err := s.Enqueue("https://example.com/next1.mp4"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(fake.startedURLs()) == 1 }, "prefetch never started")
	waitFor(t, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.partials) == 1
	}, "partial never created")
	fake.mu.Lock()
	partial := fake.partials[0]
	fake.mu.Unlock()

	if !s.CancelBackgroundSwitch() {
		t.Fatal("CancelBackgroundSwitch = false, want true")
	}
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("partial not deleted on cancel: %v", err)
	}
	if ps := s.Snapshot().PendingSwitch; ps.Active {
		t.Fatalf("pending still active after cancel: %+v", ps)
	}
	st := s.Snapshot()
	if st.MediaURL != "https://example.com/current.mp4" || st.State != StateStreaming {
		t.Fatalf("current disturbed by cancel: %q %q", st.MediaURL, st.State)
	}
	if _, err := os.Stat(curPath); err != nil {
		t.Fatalf("current file deleted by cancel: %v", err)
	}
}

// A newer explicit target supersedes the pending download: its partial
// is deleted before the new download starts.
func TestSupersedeDeletesPartialBeforeNewDownload(t *testing.T) {
	s, fake, _, _ := newPrefetchSession(t)
	fake.block = make(chan struct{})
	fake.blockOnly = 1
	if err := s.StartBackgroundSwitch("https://example.com/first.mp4"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(fake.startedURLs()) == 1 }, "first download never started")

	if err := s.StartBackgroundSwitch("https://example.com/second.mp4"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		return s.Snapshot().MediaURL == "https://example.com/second.mp4"
	}, "superseding switch never landed")
	fake.mu.Lock()
	gone := append([]bool{}, fake.partialGoneAtStart...)
	partials := append([]string{}, fake.partials...)
	fake.mu.Unlock()
	if len(gone) != 1 || !gone[0] {
		t.Fatalf("previous partial was not deleted before the new download started (gone=%v)", gone)
	}
	if _, err := os.Stat(partials[0]); !os.IsNotExist(err) {
		t.Fatalf("superseded partial still on disk: %v", err)
	}
	if got := fake.startedURLs(); len(got) != 2 {
		t.Fatalf("downloads = %v, want [first second]", got)
	}
}

// A link that becomes next-up (EnqueueNext) supersedes the old prefetch.
func TestEnqueueNextSupersedesPrefetch(t *testing.T) {
	s, fake, _, _ := newPrefetchSession(t)
	fake.block = make(chan struct{})
	fake.blockOnly = 1
	if _, err := s.Enqueue("https://example.com/queued.mp4"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(fake.startedURLs()) == 1 }, "prefetch never started")
	if _, err := s.EnqueueNext("https://example.com/playnext.mp4"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(fake.startedURLs()) == 2 }, "new next-up never started downloading")
	if got := fake.startedURLs()[1]; got != "https://example.com/playnext.mp4" {
		t.Fatalf("second download = %q, want the new next-up", got)
	}
	fake.mu.Lock()
	gone := append([]bool{}, fake.partialGoneAtStart...)
	fake.mu.Unlock()
	if len(gone) != 1 || !gone[0] {
		t.Fatalf("old prefetch partial not deleted before new download (gone=%v)", gone)
	}
	waitPendingPhase(t, s, PendingReady)
	if got := s.Snapshot().MediaURL; got != "https://example.com/current.mp4" {
		t.Fatalf("current disturbed: %q", got)
	}
}

// Download failure keeps the current track playing, records the failure,
// deletes the partial, and Switch now retries.
func TestDownloadFailureKeepsPlayingAndRetryOnSwitchNow(t *testing.T) {
	s, fake, _, curPath := newPrefetchSession(t)
	fake.setErr(errors.New("connection reset by peer"))
	if _, err := s.Enqueue("https://example.com/next1.mp4"); err != nil {
		t.Fatal(err)
	}
	ps := waitPendingPhase(t, s, PendingFailed)
	if ps.Error == "" {
		t.Fatal("failed pending carries no error for the card")
	}
	st := s.Snapshot()
	if st.MediaURL != "https://example.com/current.mp4" || st.State != StateStreaming {
		t.Fatalf("current disturbed by failure: %q %q", st.MediaURL, st.State)
	}
	if _, err := os.Stat(curPath); err != nil {
		t.Fatalf("current file deleted by failure: %v", err)
	}
	fake.mu.Lock()
	partial := fake.partials[0]
	fake.mu.Unlock()
	if _, err := os.Stat(partial); !os.IsNotExist(err) {
		t.Fatalf("failed partial not deleted: %v", err)
	}

	// Retry via Switch now.
	fake.setErr(nil)
	if err := s.JumpTo(1); err != nil {
		t.Fatalf("JumpTo retry: %v", err)
	}
	waitFor(t, func() bool {
		_, cur := s.QueueSnapshot()
		return cur == 1
	}, "retry switch never landed")
}

// Disk budget: too little room fails fast, before downloading, with the
// sizes in the message; current keeps playing.
func TestDiskBudgetRefusalFailFastWithSizes(t *testing.T) {
	s, fake, _, _ := newPrefetchSession(t)
	s.bgFreeBytes = func() (int64, bool) { return 100 * 1024 * 1024, true }
	if _, err := s.Enqueue("https://example.com/next1.mp4"); err != nil {
		t.Fatal(err)
	}
	ps := waitPendingPhase(t, s, PendingFailed)
	for _, want := range []string{"100.0MiB free", "safety margin", "need at least", "keeps playing"} {
		if !strings.Contains(ps.Error, want) {
			t.Fatalf("budget error %q missing %q", ps.Error, want)
		}
	}
	if got := fake.startedURLs(); len(got) != 0 {
		t.Fatalf("download started despite budget refusal: %v", got)
	}
	if got := s.Snapshot().MediaURL; got != "https://example.com/current.mp4" {
		t.Fatalf("current disturbed: %q", got)
	}
}

// Playlist and non-downloadable explicit switches are honest immediate
// errors with no fake progress.
func TestNonDownloadableAndPlaylistHonestError(t *testing.T) {
	s, fake, _, _ := newPrefetchSession(t)
	err := s.StartBackgroundSwitch("https://www.youtube.com/playlist?list=PL123456")
	if err == nil || !strings.Contains(err.Error(), "playlist") {
		t.Fatalf("playlist switch err = %v, want honest playlist error", err)
	}
	err = s.StartBackgroundSwitch("https://example.com/slides")
	if err == nil || !strings.Contains(err.Error(), "not downloadable") {
		t.Fatalf("page switch err = %v, want not-downloadable error", err)
	}
	if ps := s.Snapshot().PendingSwitch; ps.Active {
		t.Fatalf("fake progress pending after honest rejection: %+v", ps)
	}
	if got := fake.startedURLs(); len(got) != 0 {
		t.Fatalf("download started for non-downloadable: %v", got)
	}
	if got := s.Snapshot().MediaURL; got != "https://example.com/current.mp4" {
		t.Fatalf("current disturbed: %q", got)
	}
}

// Explicit background switch downloads immediately, reports unknown-total
// progress honestly, and auto-switches on completion.
func TestStartBackgroundSwitchImmediateAndAutoSwitches(t *testing.T) {
	s, fake, _, curPath := newPrefetchSession(t)
	fake.block = make(chan struct{})
	fake.progress = []mediateam.Progress{{Bytes: 12345, Total: 0, Speed: 999, Percent: -1, ETA: -1}}
	if err := s.StartBackgroundSwitch("https://example.com/newtrack.mp4"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(fake.startedURLs()) == 1 }, "background download never started")
	ps := s.Snapshot().PendingSwitch
	if ps.Phase != PendingDownloading || !ps.SwitchWhenReady || ps.Percent != -1 || ps.Bytes != 12345 || ps.Total != 0 {
		t.Fatalf("pending = %+v, want armed downloading with unknown total", ps)
	}
	if got := s.Snapshot().MediaURL; got != "https://example.com/current.mp4" {
		t.Fatalf("current stopped during background download: %q", got)
	}
	close(fake.block)
	waitFor(t, func() bool {
		return s.Snapshot().MediaURL == "https://example.com/newtrack.mp4"
	}, "auto-switch never landed")
	if _, err := os.Stat(curPath); !os.IsNotExist(err) {
		t.Fatalf("previous file not deleted after switch: %v", err)
	}
}

// Session stop cancels the pending download and cleans its partial.
func TestStopCancelsPendingAndCleansPartial(t *testing.T) {
	s, fake, _, _ := newPrefetchSession(t)
	fake.block = make(chan struct{})
	if _, err := s.Enqueue("https://example.com/next1.mp4"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return len(fake.startedURLs()) == 1 }, "prefetch never started")
	waitFor(t, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return len(fake.partials) == 1
	}, "partial never created")
	fake.mu.Lock()
	partial := fake.partials[0]
	fake.mu.Unlock()

	s.Stop()
	waitFor(t, func() bool {
		_, err := os.Stat(partial)
		return os.IsNotExist(err)
	}, "partial not cleaned on stop")
	if ps := s.Snapshot().PendingSwitch; ps.Active {
		t.Fatalf("pending still active after stop: %+v", ps)
	}
}
