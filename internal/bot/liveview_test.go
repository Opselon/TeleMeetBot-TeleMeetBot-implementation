package bot

import (
	"strings"
	"testing"
	"time"
)

func TestLiveCommandMintsLink(t *testing.T) {
	h := newHarness(t, []int64{42}, 2)
	h.bot.liveLink = func(userID int64) (string, time.Time, error) {
		if userID != 42 {
			t.Fatalf("liveLink userID = %d, want 42", userID)
		}
		return "https://googlemeet.legoten.com/live?t=" + strings.Repeat("a", 32),
			time.Now().Add(30 * time.Minute), nil
	}

	h.message(42, "/live")
	last := h.api.lastSent()
	if !strings.Contains(last.text, "https://googlemeet.legoten.com/live?t=") {
		t.Fatalf("expected the live link in text, got: %s", last.text)
	}
	if !strings.Contains(last.text, "مشاهده زنده") {
		t.Fatalf("expected the Persian live-view title in text, got: %s", last.text)
	}
	if !strings.Contains(last.text, "دقیقه") {
		t.Fatalf("expected the validity window in text, got: %s", last.text)
	}
}

func TestLiveCommandUnavailable(t *testing.T) {
	h := newHarness(t, []int64{42}, 2)
	// liveLink is nil: the installation has no public base URL.

	h.message(42, "/live")
	last := h.api.lastSent()
	if !strings.Contains(last.text, "unavailable") {
		t.Fatalf("expected unavailable, got: %s", last.text)
	}
}
