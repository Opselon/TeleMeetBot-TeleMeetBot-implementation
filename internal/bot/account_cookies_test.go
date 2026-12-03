package bot

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// All cookie values below are clearly fake ("TEST-..."); they are never
// sent anywhere and never touch a real Google account.
func testCookieExport(t *testing.T, expiry time.Time) string {
	t.Helper()
	return fmt.Sprintf("# Netscape HTTP Cookie File\n"+
		"#HttpOnly_.google.com\tTRUE\t/\tTRUE\t%d\tSID\tTEST-SID-VALUE\n"+
		".google.com\tTRUE\t/\tTRUE\t%d\tHSID\tTEST-HSID-VALUE\n"+
		".google.com\tTRUE\t/\tFALSE\t%d\tNID\tTEST-NID-VALUE\n"+
		".meet.google.com\tTRUE\t/\tTRUE\t%d\tSID\tTEST-MEET-SID-VALUE\n",
		expiry.Unix(), expiry.Unix(), expiry.Unix(), expiry.Unix())
}

func TestAccountShowsNoCookiesStored(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.message(42, "/account")
	last := h.api.lastSent()
	if !strings.Contains(last.text, "not stored") {
		t.Fatalf("expected 'not stored' cookie status, got: %s", last.text)
	}
	if !strings.Contains(last.text, "Import Google cookies") && last.kb == nil {
		t.Fatalf("expected an Import Google cookies button, got kb=%v", last.kb)
	}
}

func TestCookieImportViaPastedText(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.callback(42, cbAccountCookiesImport)
	if !strings.Contains(h.api.lastSent().text, "cookies.txt") {
		t.Fatalf("expected the export instructions, got: %s", h.api.lastSent().text)
	}
	h.message(42, testCookieExport(t, time.Now().Add(48*time.Hour)))
	last := h.api.lastSent()
	if !strings.Contains(last.text, "Google cookies imported") {
		t.Fatalf("expected import success, got: %s", last.text)
	}
	// Cookie values must never be echoed back to the chat.
	if strings.Contains(last.text, "TEST-SID-VALUE") || strings.Contains(h.api.allSentText(), "TEST-HSID-VALUE") {
		t.Fatal("import confirmation leaked a cookie value into the chat")
	}
	h.message(42, "/account")
	last = h.api.lastSent()
	if !strings.Contains(last.text, "stored ✅") || !strings.Contains(last.text, "4 cookies") {
		t.Fatalf("expected stored cookie status with count, got: %s", last.text)
	}
	if h.bot.getFlow(42) != nil && h.bot.getFlow(42).step == stepCookieImport {
		t.Fatal("a successful import must clear the import step")
	}
}

func TestCookieImportRejectsExpiredExport(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.callback(42, cbAccountCookiesImport)
	h.message(42, testCookieExport(t, time.Now().Add(-time.Hour)))
	last := h.api.lastSent()
	if !strings.Contains(last.text, "Cookie import failed") {
		t.Fatalf("expected an import failure, got: %s", last.text)
	}
	if strings.Contains(last.text, "TEST-SID-VALUE") {
		t.Fatal("a rejection must not echo cookie values")
	}
	// Nothing stored, and the step stays open so the user can retry.
	h.message(42, "/account")
	if !strings.Contains(h.api.lastSent().text, "not stored") {
		t.Fatalf("a rejected import must not leave cookies stored, got: %s", h.api.lastSent().text)
	}
}

func TestCookieImportViaDocument(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	export := testCookieExport(t, time.Now().Add(48*time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(export))
	}))
	t.Cleanup(srv.Close)
	h.api.srvURL = srv.URL
	h.api.filePath = "cookies.txt"

	h.callback(42, cbAccountCookiesImport)
	msg := &tgbotapi.Message{
		MessageID: 2,
		From:      &tgbotapi.User{ID: 42},
		Chat:      &tgbotapi.Chat{ID: 42, Type: "private"},
		Document:  &tgbotapi.Document{FileID: "cookies1", FileName: "cookies.txt", FileSize: len(export)},
	}
	h.bot.handleMessage(msg)
	if !strings.Contains(h.api.lastSent().text, "Google cookies imported") {
		t.Fatalf("expected document import success, got: %s", h.api.lastSent().text)
	}
	// The file must not have entered the media library as a playable file.
	if len(h.bot.getPending(42)) != 0 {
		t.Fatal("a cookies.txt attachment must never be staged as pending media")
	}
}

func TestLaunchAttachesStoredCookies(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	if _, err := h.bot.gauth.SaveCookies(42, []byte(testCookieExport(t, time.Now().Add(48*time.Hour)))); err != nil {
		t.Fatalf("save cookies: %v", err)
	}
	h.bot.setFlow(42, &flow{
		step:  stepNone,
		meet:  "https://meet.google.com/abc-defg-hij",
		media: "https://example.com/audio.mp3",
	})
	h.bot.launch(42, 42)
	if len(h.eng.requests) != 1 {
		t.Fatalf("expected one engine request, got %d", len(h.eng.requests))
	}
	req := h.eng.requests[0]
	// The launch carries the cookie STRING (session set only, canonical
	// order): the .google.com SID wins over the .meet.google.com SID,
	// NID is not a session cookie and is dropped.
	if req.GoogleCookies != "SID=TEST-SID-VALUE; HSID=TEST-HSID-VALUE" {
		t.Fatalf("launch must carry the stored jar as a cookie string, got %q", req.GoogleCookies)
	}
}

// TestCookieImportViaPastedString pins the 9router import form: a pasted
// "name=value; name=value" header string stores through the string path.
func TestCookieImportViaPastedString(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.callback(42, cbAccountCookiesImport)
	h.message(42, "SID=TEST-SID-VALUE; HSID=TEST-HSID-VALUE; NID=TEST-NID-VALUE")
	last := h.api.lastSent()
	if !strings.Contains(last.text, "Google cookies imported") {
		t.Fatalf("expected import success, got: %s", last.text)
	}
	if strings.Contains(last.text, "TEST-SID-VALUE") {
		t.Fatal("import confirmation leaked a cookie value into the chat")
	}
	h.message(42, "/account")
	last = h.api.lastSent()
	if !strings.Contains(last.text, "stored ✅") || !strings.Contains(last.text, "3 cookies") {
		t.Fatalf("expected stored cookie status with count, got: %s", last.text)
	}
	// The launch must carry the session set only (NID dropped).
	h.bot.setFlow(42, &flow{
		step:  stepNone,
		meet:  "https://meet.google.com/abc-defg-hij",
		media: "https://example.com/audio.mp3",
	})
	h.bot.launch(42, 42)
	if len(h.eng.requests) != 1 {
		t.Fatalf("expected one engine request, got %d", len(h.eng.requests))
	}
	if got := h.eng.requests[0].GoogleCookies; got != "SID=TEST-SID-VALUE; HSID=TEST-HSID-VALUE" {
		t.Fatalf("launch cookies = %q, want the session set only", got)
	}
}

func TestLaunchRefusesUnreadableStoredCookies(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	if _, err := h.bot.gauth.SaveCookies(42, []byte(testCookieExport(t, time.Now().Add(48*time.Hour)))); err != nil {
		t.Fatalf("save cookies: %v", err)
	}
	// Corrupt the stored jar: a stored-but-unreadable jar must refuse the
	// launch, never silently join as a guest.
	cookiePath := filepath.Join(h.cfg.Paths.DataDir, "user-profiles", "42", "google_cookies.json")
	if err := os.WriteFile(cookiePath, []byte("garbage{{{ "), 0o600); err != nil {
		t.Fatalf("corrupt jar: %v", err)
	}
	h.bot.setFlow(42, &flow{
		step:  stepNone,
		meet:  "https://meet.google.com/abc-defg-hij",
		media: "https://example.com/audio.mp3",
	})
	h.bot.launch(42, 42)
	if len(h.eng.requests) != 0 {
		t.Fatal("a launch with an unreadable stored jar must not reach the engine")
	}
	if !strings.Contains(h.api.lastSent().text, "❌") {
		t.Fatalf("expected an honest refusal, got: %s", h.api.lastSent().text)
	}
}

func TestNotifyGoogleConnectedDoesNotPromiseSignedIn(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	h.bot.NotifyGoogleConnected(42, "user@domain.com", "John Doe")
	last := h.api.lastSent()
	if !strings.Contains(last.text, "Google Account Connected") {
		t.Fatalf("expected the connection notice, got: %s", last.text)
	}
	if !strings.Contains(last.text, "does not sign the bot into Meet") {
		t.Fatalf("the notice must not promise a signed-in join, got: %s", last.text)
	}
}

func TestConfirmTextHonestAboutOAuthOnly(t *testing.T) {
	h := newHarnessWithGoogleAuth(t, []int64{42})
	text := confirmText("https://meet.google.com/abc-defg-hij", "https://example.com/a.mp4", "direct", "fa", "browser", "auto", "Test User", true, false)
	if strings.Contains(text, "join with your Google profile") {
		t.Fatalf("OAuth-only must never be presented as a signed-in join: %s", text)
	}
	if !strings.Contains(text, "still joins as a guest") {
		t.Fatalf("expected the guest fallback to be stated, got: %s", text)
	}
	text = confirmText("https://meet.google.com/abc-defg-hij", "https://example.com/a.mp4", "direct", "fa", "browser", "auto", "Test User", false, true)
	if !strings.Contains(text, "Signed-in Google") {
		t.Fatalf("expected signed-in profile line, got: %s", text)
	}
	_ = h
}
