package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/Opselon/TeleMeetBot/internal/googleauth"
)

// The live add-profile link is the PRIMARY path to a signed-in join;
// manual cookie import stays only as the fallback. These tests pin the
// /account card order and wording, and the link-sending handler.

func TestAccountKBListsLiveLinkFirst(t *testing.T) {
	sum := googleauth.AccountSummary{}
	kb := accountKB(sum, "https://example.invalid/auth")
	if kb == nil || len(kb.InlineKeyboard) == 0 {
		t.Fatal("accountKB must not be empty")
	}
	// First row: the live link.
	first := kb.InlineKeyboard[0]
	if len(first) != 1 || first[0].CallbackData == nil || *first[0].CallbackData != cbAccountAddProfile {
		t.Fatalf("first keyboard row = %+v, want the live add-profile button (%q)", first, cbAccountAddProfile)
	}
	if !strings.Contains(first[0].Text, "Add Google profile") {
		t.Fatalf("live link button text = %q, want it to name the live link", first[0].Text)
	}
	// The manual import is still present, below the live link.
	found := false
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			if b.CallbackData != nil && *b.CallbackData == cbAccountCookiesImport {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("accountKB must still offer the manual cookie import as a fallback")
	}
}

func TestAccountTextPresentsLiveLinkFirst(t *testing.T) {
	sum := googleauth.AccountSummary{}
	text := accountText(sum)
	live := strings.Index(text, "Add Google profile (live link)")
	manual := strings.Index(text, "Import Google cookies")
	if live < 0 {
		t.Fatalf("accountText must present the live link, got:\n%s", text)
	}
	if manual < 0 {
		t.Fatalf("accountText must still mention the manual import fallback, got:\n%s", text)
	}
	if live > manual {
		t.Fatalf("live link (at %d) must be presented before the manual import (at %d)", live, manual)
	}
}

func TestAccountHelpPresentsLiveLinkFirst(t *testing.T) {
	text := accountHelpText()
	live := strings.Index(text, "Live Add-Profile Link")
	manual := strings.Index(text, "Cookie Import (fallback)")
	if live < 0 || manual < 0 {
		t.Fatalf("accountHelpText must cover both paths, got:\n%s", text)
	}
	if live > manual {
		t.Fatal("help must present the live link before the manual import fallback")
	}
}

func TestHandleAccountAddProfileSendsLink(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.bot.addProfileLink = func(userID int64) (string, time.Time, error) {
		if userID != 42 {
			t.Fatalf("addProfileLink called for user %d, want 42", userID)
		}
		return "https://googlemeet.legoten.com/auth/add-profile?t=fake-test-token", time.Now().Add(15 * time.Minute), nil
	}

	h.callback(42, cbAccountAddProfile)
	last := h.api.lastEdit()
	if !strings.Contains(last.text, "https://googlemeet.legoten.com/auth/add-profile?t=fake-test-token") {
		t.Fatalf("expected the live link in the edited message, got: %s", last.text)
	}
	if !strings.Contains(last.text, "one-time use") {
		t.Fatalf("expected the one-time-use note, got: %s", last.text)
	}
	// The fake Edit also records the sent message with its keyboard.
	sent := h.api.lastSent()
	if sent.kb == nil {
		t.Fatal("expected a keyboard with the open-link URL button")
	}
	foundURL := false
	for _, row := range sent.kb.InlineKeyboard {
		for _, b := range row {
			if b.URL != nil && strings.Contains(*b.URL, "/auth/add-profile?t=") {
				foundURL = true
			}
		}
	}
	if !foundURL {
		t.Fatal("expected a URL button opening the live sign-in page")
	}
}

func TestHandleAccountAddProfileUnavailable(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.bot.addProfileLink = nil

	h.callback(42, cbAccountAddProfile)
	last := h.api.lastSent()
	if !strings.Contains(last.text, "unavailable") {
		t.Fatalf("expected an unavailable notice, got: %s", last.text)
	}
	if !strings.Contains(last.text, "Import Google cookies") {
		t.Fatalf("expected the manual fallback to be named, got: %s", last.text)
	}
}

func TestNotifyAddProfile(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.bot.NotifyAddProfile(42, "Test User", "test-user@example.invalid", 7)
	last := h.api.lastSent()
	if !strings.Contains(last.text, "Google profile added") {
		t.Fatalf("expected the profile-added notice, got: %s", last.text)
	}
	if !strings.Contains(last.text, "test-user@example.invalid") || !strings.Contains(last.text, "7 Google session cookies") {
		t.Fatalf("expected identity + cookie count, got: %s", last.text)
	}
}
