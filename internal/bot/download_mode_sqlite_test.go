package bot

// Download-mode split-brain regression (PR #97 second half, B1): the
// mode:/lang: pickers used to write ONLY the legacy JSON store while the
// launch path read SQLite, so the toast lied ("Saved: Download & Stream")
// and the engine still got "browser". With a real SQLite UserStore wired
// in (the production shape: WithSettings as in cmd/telemeetbot/main.go),
// tapping mode:download must land in SQLite, reach the engine request, and
// agree with the confirmation card.

import (
	"strings"
	"testing"
)

// TestMediaModeTapPersistsToSQLiteAndReachesEngine taps Download in the
// picker and launches: the SQLite row, the engine StartRequest and the
// confirmation card must all say "download".
func TestMediaModeTapPersistsToSQLiteAndReachesEngine(t *testing.T) {
	h := newHarnessWithSettings(t, []int64{42}, 2)

	// Tap Download in the picker (the exact callback the button sends).
	h.callback(42, "mode:download")
	if got := h.bot.userSettings(42).MediaMode; got != "download" {
		t.Fatalf("userSettings().MediaMode = %q, want %q (the tap must land in the store the launch reads)", got, "download")
	}

	// The confirmation card must agree with the engine request.
	h.message(42, "/new")
	h.message(42, "meet.google.com/abc-defg-hij")
	h.message(42, "https://example.com/clip.mp4")
	sent := h.api.lastSent()
	if !strings.Contains(sent.text, "Download &amp; Stream") {
		t.Fatalf("confirmation card does not show Download & Stream: %q", sent.text)
	}

	// Launch: the engine must receive PlayMode "download".
	h.callback(42, cbLaunch)
	if len(h.eng.requests) != 1 {
		t.Fatalf("expected one Start request, got %d", len(h.eng.requests))
	}
	if got := h.eng.requests[0].PlayMode; got != "download" {
		t.Fatalf("StartRequest.PlayMode = %q, want %q", got, "download")
	}
}

// TestAudioLangTapPersistsToSQLite is the sibling check for the lang:
// picker, which had the same split-brain bug.
func TestAudioLangTapPersistsToSQLite(t *testing.T) {
	h := newHarnessWithSettings(t, []int64{42}, 2)

	h.callback(42, "lang:en")
	if got := h.bot.userSettings(42).AudioLang; got != "en" {
		t.Fatalf("userSettings().AudioLang = %q, want %q", got, "en")
	}
	h.launchSession(42)
	if len(h.eng.requests) != 1 {
		t.Fatalf("expected one Start request, got %d", len(h.eng.requests))
	}
	if got := h.eng.requests[0].AudioLang; got != "en" {
		t.Fatalf("StartRequest.AudioLang = %q, want %q", got, "en")
	}
}
