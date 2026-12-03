package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/Opselon/TeleMeetBot/internal/googleauth"
)

// The live add-profile link is the ONLY path to a signed-in join: the
// user signs in inside the server's browser and the server keeps that
// browser's profile. There is no cookie import any more. These tests pin
// the /account card order and wording, and the link-sending handler.

func TestAccountKBListsLiveLinkFirst(t *testing.T) {
	sum := googleauth.AccountSummary{}
	kb := accountKB(sum, "https://example.invalid/auth", false)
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
	// No cookie import anywhere on the card any more.
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			if strings.Contains(b.Text, "Import Google cookies") {
				t.Fatal("accountKB must not offer the retired cookie import")
			}
		}
	}
	// With a profile stored, the card offers removing it.
	kb = accountKB(sum, "https://example.invalid/auth", true)
	found := false
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			if b.CallbackData != nil && *b.CallbackData == cbAccountRemoveProfile {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("accountKB must offer removing the stored profile")
	}
}

func TestAccountTextPresentsLiveLinkFirst(t *testing.T) {
	sum := googleauth.AccountSummary{}
	text := accountText(sum, false)
	live := strings.Index(text, "Add Google profile (live link)")
	if live < 0 {
		t.Fatalf("accountText must present the live link, got:\n%s", text)
	}
	if strings.Contains(text, "Import Google cookies") {
		t.Fatalf("accountText must not mention the retired cookie import, got:\n%s", text)
	}
	if !strings.Contains(text, "not added") {
		t.Fatalf("accountText must say the profile is not added, got:\n%s", text)
	}
	if !strings.Contains(accountText(sum, true), "stored") {
		t.Fatal("accountText must say the profile is stored when one exists")
	}
}

func TestAccountHelpPresentsLiveLink(t *testing.T) {
	text := accountHelpText()
	if !strings.Contains(text, "Live Add-Profile Link") {
		t.Fatalf("accountHelpText must cover the live add-profile link, got:\n%s", text)
	}
	if strings.Contains(text, "Import Google cookies") || strings.Contains(text, "Cookie Import") {
		t.Fatalf("accountHelpText must not mention the retired cookie import, got:\n%s", text)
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
	if strings.Contains(last.text, "Import Google cookies") {
		t.Fatalf("the retired cookie import must not be named, got: %s", last.text)
	}
}

func TestNotifyAddProfile(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.bot.NotifyAddProfile(42, "Test User", "test-user@example.invalid")
	last := h.api.lastSent()
	if !strings.Contains(last.text, "Google profile added") {
		t.Fatalf("expected the profile-added notice, got: %s", last.text)
	}
	if !strings.Contains(last.text, "test-user@example.invalid") {
		t.Fatalf("expected the signed-in identity, got: %s", last.text)
	}
	if strings.Contains(last.text, "cookies") {
		t.Fatalf("the notice must not mention stored cookies any more, got: %s", last.text)
	}
}

// TestLaunchRefusesWithoutProfile pins the no-guest-fallback rule at
// the bot boundary: a user with no stored profile gets the honest
// "add it first" message and no engine Start is attempted.
func TestLaunchRefusesWithoutProfile(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.eng.setProfile("42", false)
	h.bot.setFlow(42, &flow{
		step:  stepNone,
		meet:  "https://meet.google.com/abc-defg-hij",
		media: "https://example.com/audio.mp3",
	})
	h.bot.launch(42, 42)
	last := h.api.lastSent()
	if !strings.Contains(last.text, "No Google profile stored") {
		t.Fatalf("expected the no-profile refusal, got: %s", last.text)
	}
	if len(h.eng.requests) != 0 {
		t.Fatalf("no Start must be attempted without a profile, got %d requests", len(h.eng.requests))
	}
}

// TestHandleAccountRemoveProfile wipes the stored profile (fake) and
// re-renders the account card.
func TestHandleAccountRemoveProfile(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.eng.setProfile("42", true)
	h.callback(42, cbAccountRemoveProfile)
	if h.eng.HasPersistentProfile("42") {
		t.Fatal("the profile must be removed")
	}
	// The handler sends the confirmation, then re-renders the account
	// card (a second message in this harness): assert on all sent text.
	if !strings.Contains(h.api.allSentText(), "Google profile removed") {
		t.Fatalf("expected the removal confirmation among sent messages, got: %s", h.api.allSentText())
	}
}
