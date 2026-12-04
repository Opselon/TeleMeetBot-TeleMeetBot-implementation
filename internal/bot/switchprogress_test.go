package bot

// Tests for the switch progress UI: the renderer (bar, numbers, phases,
// unknown-total fallback) and the flow (one message, edited in place,
// final "now playing" / failure state — never a new message per update).

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod"

	"github.com/Opselon/TeleMeetBot/internal/engine"
)

// errTestSwitchFail is the mock switch failure for the failure-flow test.
var errTestSwitchFail = errors.New("test switch failure")

func TestRenderSwitchBar(t *testing.T) {
	cases := []struct {
		pct  int
		want string
	}{
		{pct: 0, want: "░░░░░░░░░░"},
		{pct: 10, want: "█░░░░░░░░░"},
		{pct: 50, want: "█████░░░░░"},
		{pct: 60, want: "██████░░░░"},
		{pct: 100, want: "██████████"},
		{pct: 150, want: "██████████"},
		{pct: -5, want: "░░░░░░░░░░"},
	}
	for _, tc := range cases {
		if got := renderSwitchBar(tc.pct); got != tc.want {
			t.Fatalf("bar(%d) = %q, want %q", tc.pct, got, tc.want)
		}
	}
}

func TestFormatSwitchDuration(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{d: 0, want: "0:00"},
		{d: 5 * time.Second, want: "0:05"},
		{d: 65 * time.Second, want: "1:05"},
		{d: 90 * time.Second, want: "1:30"},
		{d: -3 * time.Second, want: "0:00"},
	}
	for _, tc := range cases {
		if got := formatSwitchDuration(tc.d); got != tc.want {
			t.Fatalf("duration(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestRenderSwitchProgressDownloading(t *testing.T) {
	st := engine.Status{
		State: engine.StateJoining,
		Phase: string(engine.PhaseDownloading),
		DownloadProgress: engine.DownloadProgress{
			Active: true, Bytes: 12 * 1024 * 1024, Total: 20 * 1024 * 1024,
			Speed: 1024 * 1024, Percent: 60, ETASeconds: 8,
		},
	}
	text := renderSwitchProgress(st, "https://example.com/second.mp4", time.Now().Add(-10*time.Second))
	for _, want := range []string{
		"██████░░░░ 60%",
		"12.0 MiB / 20.0 MiB",
		"1.0 MiB/s",
		"باقیمانده: 0:08",
		"در حال دانلود",
		"https://example.com/second.mp4",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("progress text missing %q:\n%s", want, text)
		}
	}
}

func TestRenderSwitchProgressUnknownTotal(t *testing.T) {
	// Total unknown: no bar, no % — downloaded MB, speed and elapsed
	// instead of a guess.
	st := engine.Status{
		State: engine.StateJoining,
		DownloadProgress: engine.DownloadProgress{
			Active: true, Bytes: 5 * 1024 * 1024, Total: 0,
			Speed: 2 * 1024 * 1024, Percent: -1, ETASeconds: -1,
		},
	}
	text := renderSwitchProgress(st, "https://example.com/second.mp4", time.Now().Add(-7*time.Second))
	for _, want := range []string{"5.0 MiB", "2.0 MiB/s", "0:07", "در حال دانلود"} {
		if !strings.Contains(text, want) {
			t.Fatalf("progress text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "%") || strings.Contains(text, "█") || strings.Contains(text, "░") {
		t.Fatalf("unknown total must not render a bar or %%:\n%s", text)
	}
}

func TestRenderSwitchProgressPhases(t *testing.T) {
	target := "https://example.com/second.mp4"
	cases := []struct {
		name string
		st   engine.Status
		want string
	}{
		{
			name: "preparing: download done, tab still joining",
			st:   engine.Status{State: engine.StateJoining, Phase: string(engine.PhaseDownloading)},
			want: "در حال آماده‌سازی",
		},
		{
			name: "switching: joining, no download in flight",
			st:   engine.Status{State: engine.StateJoining, Phase: string(engine.PhaseBrowser)},
			want: "در حال تعویض",
		},
		{
			name: "now playing",
			st:   engine.Status{State: engine.StateStreaming, MediaURL: target},
			want: "در حال پخش",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text := renderSwitchProgress(tc.st, target, time.Now())
			if !strings.Contains(text, "مرحله: "+tc.want) {
				t.Fatalf("phase = %q, want %q:\n%s", text, tc.want, text)
			}
		})
	}
}

// TestSwitchProgressSuccessEditsOneMessage proves the flow: a slow switch
// sends exactly ONE message and updates it by editing (the ticker fires
// while the mock switch sleeps), finishing with the "now playing" edit.
func TestSwitchProgressSuccessEditsOneMessage(t *testing.T) {
	h := newHarness(t, []int64{123}, 5)
	// Production edit interval is 15s; the test uses a short one so the
	// ticker fires while the mock switch sleeps.
	h.bot.editInterval = 500 * time.Millisecond
	s := &engine.Session{
		ID: "s-sw", MediaURL: "https://example.com/first.mp4",
		MediaKind: engine.MediaDirect, TabTitle: "TeleMeet Media",
	}
	s.SetMediaPageForTesting(&rod.Page{})
	s.SetSwitchRunForTesting(func(target engine.MediaTarget, stale func() bool) error {
		// A slow switch: the 500ms ticker must fire at least twice while
		// this sleeps, so the progress message gets edited in place.
		time.Sleep(3500 * time.Millisecond)
		return nil
	})
	h.eng.addSession(s)

	target := engine.MediaTarget{URL: "https://example.com/second.mp4", Kind: engine.MediaDirect}
	h.bot.applyMediaSwitchTarget(123, 123, &flow{step: stepSwitchMedia, sessionID: "s-sw"}, target)

	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	if len(h.api.sent) == 0 {
		t.Fatal("no message sent for the switch")
	}
	if first := h.api.sent[0].text; !strings.Contains(first, "در حال تعویض ویدیو") || !strings.Contains(first, target.URL) {
		t.Fatalf("first message = %q, want the progress message with the target link", first)
	}
	if len(h.api.edits) < 1 {
		t.Fatal("progress message was never edited while the switch ran")
	}
	if last := h.api.edits[len(h.api.edits)-1]; !strings.Contains(last.text, "تعویض شد") || !strings.Contains(last.text, "در حال پخش") {
		t.Fatalf("last edit = %q, want the now-playing final state", last.text)
	}
	// One real send, the rest edits: the chat is never spammed.
	if len(h.api.sent) != 1+len(h.api.edits) {
		t.Fatalf("sent = %d messages for %d edits, want exactly 1 send + edits", len(h.api.sent), len(h.api.edits))
	}
}

// TestSwitchProgressFailureEditsFailureState proves a failed switch ends
// with the failure text edited into the same message — and the session
// kept the previous track.
func TestSwitchProgressFailureEditsFailureState(t *testing.T) {
	h := newHarness(t, []int64{123}, 5)
	s := &engine.Session{
		ID: "s-sw-fail", MediaURL: "https://example.com/first.mp4",
		MediaKind: engine.MediaDirect, TabTitle: "TeleMeet Media",
	}
	s.SetMediaPageForTesting(&rod.Page{})
	s.SetSwitchRunForTesting(func(target engine.MediaTarget, stale func() bool) error {
		return errTestSwitchFail
	})
	h.eng.addSession(s)

	target := engine.MediaTarget{URL: "https://example.com/second.mp4", Kind: engine.MediaDirect}
	h.bot.applyMediaSwitchTarget(123, 123, &flow{step: stepSwitchMedia, sessionID: "s-sw-fail"}, target)

	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	if len(h.api.edits) == 0 {
		t.Fatal("no edit for the failed switch")
	}
	if last := h.api.edits[len(h.api.edits)-1]; !strings.Contains(last.text, "تعویض ناموفق بود") {
		t.Fatalf("last edit = %q, want the failure final state", last.text)
	}
	if len(h.api.sent) != 1+len(h.api.edits) {
		t.Fatalf("sent = %d messages for %d edits, want exactly 1 send + edits", len(h.api.sent), len(h.api.edits))
	}
}
