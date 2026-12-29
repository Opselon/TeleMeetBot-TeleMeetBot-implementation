package bot

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-rod/rod"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/Opselon/TeleMeetBot/internal/engine"
	"github.com/Opselon/TeleMeetBot/internal/media"
)

// Progress rendering: known total shows percent + sizes + speed + ETA;
// unknown total shows downloaded bytes + speed with no invented percent.
func TestPendingSwitchLineRendering(t *testing.T) {
	known := engine.Status{ID: "s-1", PendingSwitch: engine.PendingSwitch{
		Active: true, Phase: engine.PendingDownloading, Title: "next.mp4",
		Bytes: 512 * 1024 * 1024, Total: 1024 * 1024 * 1024, Speed: 5 * 1024 * 1024,
		Percent: 50, ETASeconds: 102, SwitchWhenReady: true,
	}}
	line := pendingSwitchLine(known)
	for _, want := range []string{"Next downloading", "50%", "512.0 MiB / 1.00 GiB", "5.0 MiB/s", "ETA", "switches automatically"} {
		if !strings.Contains(line, want) {
			t.Errorf("known-total line %q missing %q", line, want)
		}
	}
	if card := sessionCardText(known); !strings.Contains(card, "Next downloading") {
		t.Errorf("session card missing pending progress:\n%s", card)
	}

	unknown := engine.Status{ID: "s-1", PendingSwitch: engine.PendingSwitch{
		Active: true, Phase: engine.PendingDownloading, Title: "next.mp4",
		Bytes: 123 * 1024 * 1024, Total: 0, Speed: 2 * 1024 * 1024,
		Percent: -1, ETASeconds: -1,
	}}
	line = pendingSwitchLine(unknown)
	if !strings.Contains(line, "123.0 MiB downloaded") || !strings.Contains(line, "2.0 MiB/s") {
		t.Errorf("unknown-total line = %q", line)
	}
	if strings.Contains(line, "%") {
		t.Errorf("unknown-total line invents a percent: %q", line)
	}

	ready := engine.Status{ID: "s-1", PendingSwitch: engine.PendingSwitch{
		Active: true, Phase: engine.PendingReady, Title: "next.mp4", Bytes: 2048, Percent: 100,
	}}
	if line := pendingSwitchLine(ready); !strings.Contains(line, "Next ready") || !strings.Contains(line, "instant") {
		t.Errorf("ready line = %q", line)
	}
	failed := engine.Status{ID: "s-1", PendingSwitch: engine.PendingSwitch{
		Active: true, Phase: engine.PendingFailed, Title: "next.mp4", Error: "not enough disk space: 100.0MiB free",
	}}
	if line := pendingSwitchLine(failed); !strings.Contains(line, "Background download failed") || !strings.Contains(line, "keeps playing") {
		t.Errorf("failed line = %q", line)
	}
	if line := pendingSwitchLine(engine.Status{ID: "s-1"}); line != "" {
		t.Errorf("inactive pending rendered %q", line)
	}
}

// The Cancel button rides the session card while a background download
// is pending, and only then.
func TestSessionCardCancelSwitchButton(t *testing.T) {
	hasCancel := func(kb *tgbotapi.InlineKeyboardMarkup) bool {
		for _, row := range kb.InlineKeyboard {
			for _, btn := range row {
				if btn.CallbackData != nil && *btn.CallbackData == "act:s-1:cancelswitch" {
					return true
				}
			}
		}
		return false
	}
	pending := engine.Status{ID: "s-1", State: engine.StateStreaming, PendingSwitch: engine.PendingSwitch{
		Active: true, Phase: engine.PendingDownloading, SwitchWhenReady: true,
	}}
	if !hasCancel(sessionCardKB(pending)) {
		t.Fatal("no cancelswitch button while pending")
	}
	if hasCancel(sessionCardKB(engine.Status{ID: "s-1", State: engine.StateStreaming})) {
		t.Fatal("cancelswitch button with nothing pending")
	}
}

// End to end at the bot layer: sending a link during playback enqueues
// it and starts the background download immediately; Switch now while
// downloading arms the auto-switch; a playlist link gets the honest
// message and queues nothing.
func TestBotEnqueueStartsBackgroundDownload(t *testing.T) {
	h := newHarness(t, []int64{42}, 2)
	dir := t.TempDir()
	s := &engine.Session{ID: "s-bg", MediaURL: "https://example.com/current.mp4", MediaKind: engine.MediaDirect}
	s.SetStopForTesting()
	s.SetMediaPageForTesting(&rod.Page{})
	s.SetSwitchRunForTesting(func(target engine.MediaTarget, stale func() bool) error { return nil })
	if err := s.SetPlaybackMode(media.ModeDownload); err != nil {
		t.Fatal(err)
	}
	s.InitQueue("https://example.com/current.mp4", nil)

	var mu sync.Mutex
	var started []string
	release := make(chan struct{})
	s.SetBackgroundDownloadForTesting(
		func(ctx context.Context, target engine.MediaTarget, dlID string, maxBytes int64, progress func(media.Progress)) (string, int64, error) {
			mu.Lock()
			started = append(started, target.URL)
			mu.Unlock()
			progress(media.Progress{ID: dlID, URL: target.URL, Bytes: 250, Total: 1000, Speed: 50, Percent: 25, ETA: 15})
			select {
			case <-release:
			case <-ctx.Done():
				return "", 0, ctx.Err()
			}
			path := filepath.Join(dir, dlID+".mp4")
			if err := os.WriteFile(path, make([]byte, 1000), 0o600); err != nil {
				return "", 0, err
			}
			return path, 1000, nil
		},
		func() (int64, bool) { return 100 * 1024 * 1024 * 1024, true },
	)
	h.eng.addSession(s)

	// Playlist first: honest message, nothing queued, nothing downloaded.
	h.message(42, "https://www.youtube.com/playlist?list=PL123456")
	if all := h.api.allSentText(); !strings.Contains(all, "playlist link") {
		t.Fatalf("playlist reply missing honest message:\n%s", all)
	}
	if items, _ := s.QueueSnapshot(); len(items) != 1 {
		t.Fatalf("playlist was queued: %d items", len(items))
	}

	// A real link: enqueued AND background download starts immediately.
	h.message(42, "https://example.com/next.mp4")
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(started)
		mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background download never started on enqueue")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if all := h.api.allSentText(); !strings.Contains(all, "Enqueued 1 item") || !strings.Contains(all, "Next downloading") {
		t.Fatalf("enqueue reply missing progress:\n%s", all)
	}
	if items, cur := s.QueueSnapshot(); len(items) != 2 || cur != 0 {
		t.Fatalf("queue = %d items cur %d, want 2/0", len(items), cur)
	}

	// Switch now while downloading: armed, progress on card, no restart.
	items, _ := s.QueueSnapshot()
	h.callback(42, "q:jump:s-bg:"+items[1].ID)
	if ps := s.Snapshot().PendingSwitch; !ps.SwitchWhenReady || ps.Phase != engine.PendingDownloading {
		t.Fatalf("pending after Switch now = %+v, want armed downloading", ps)
	}
	mu.Lock()
	if len(started) != 1 {
		t.Fatalf("Switch now restarted the download: %v", started)
	}
	mu.Unlock()

	close(release)
	deadline = time.Now().Add(5 * time.Second)
	for {
		_, cur := s.QueueSnapshot()
		if cur == 1 && s.Snapshot().MediaURL == "https://example.com/next.mp4" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("auto-switch after download never landed")
		}
		time.Sleep(2 * time.Millisecond)
	}
}
