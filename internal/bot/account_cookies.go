package bot

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Opselon/TeleMeetBot/internal/googleauth"
	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// Cookie import flow (see internal/googleauth/cookies.go for the storage
// side). The user exports cookies.txt from his own logged-in browser and
// sends it here — as a document attachment (the normal path: exports are
// usually longer than one Telegram text message) or as pasted text. The
// flow never logs or echoes cookie values; errors name only cookie names,
// domains and expiry dates.

// startCookieImport opens the import step and shows the export procedure.
func (b *Bot) startCookieImport(chatID, userID int64, msgID int) {
	if b.gauth == nil {
		b.sendText(chatID, "🔴 Google Account profile management is unavailable on this installation.", mainMenuKB())
		return
	}
	b.setFlow(userID, &flow{step: stepCookieImport})
	text := cookieImportText()
	kb := &tgbotapi.InlineKeyboardMarkup{InlineKeyboard: [][]tgbotapi.InlineKeyboardButton{
		{tgbotapi.NewInlineKeyboardButtonData("⬅️ Back to Account", cbAccount)},
		{tgbotapi.NewInlineKeyboardButtonData("✖️ Cancel", cbCancel)},
	}}
	if msgID > 0 {
		_ = b.api.Edit(chatID, msgID, text, kb)
	} else {
		b.sendText(chatID, text, kb)
	}
}

// tryCookieImportInput consumes the next text message while the cookie
// import step is open, treating it as a pasted cookies export.
func (b *Bot) tryCookieImportInput(chatID, userID int64, f *flow, text string) bool {
	if f.step != stepCookieImport {
		return false
	}
	b.finishCookieImport(chatID, userID, []byte(text))
	return true
}

// handleCookieDocument downloads a cookies.txt attachment sent while the
// import step is open and imports it. It runs BEFORE the media-ingestion
// path in handleMessage: a cookies file is not presentable media and must
// never enter the media library.
func (b *Bot) handleCookieDocument(chatID, userID int64, m *tgbotapi.Message) {
	if m.Document == nil {
		return
	}
	size := int64(m.Document.FileSize)
	if size > 1<<20 {
		b.sendText(chatID, "❌ That file is too large for a cookie export (max 1 MiB). Export only the google.com cookies and send the cookies.txt file again.", nil)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	tmp, err := os.CreateTemp("", "telemeet-cookies-*.txt")
	if err != nil {
		b.sendText(chatID, "❌ Could not receive the file — please try again.", nil)
		return
	}
	dest := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(dest)
	if err := copyTgFile(ctx, b.api, m.Document.FileID, dest, size, 1<<20); err != nil {
		b.log.Warnf("[PIPELINE:googleauth] user %d: cookie file download failed: %v", userID, err)
		b.sendText(chatID, "❌ Could not download that file — please send the cookies.txt file again.", nil)
		return
	}
	raw, err := os.ReadFile(dest)
	if err != nil {
		b.sendText(chatID, "❌ Could not read the file — please try again.", nil)
		return
	}
	b.finishCookieImport(chatID, userID, raw)
}

// finishCookieImport validates + stores one export and reports the honest
// result. The flow is cleared on success; on failure the step stays open
// so the user can send a corrected export without tapping the button again.
// A pasted "name=value; ..." header string takes the string path
// (SaveCookieString); Netscape/JSON exports keep the existing path.
func (b *Bot) finishCookieImport(chatID, userID int64, raw []byte) {
	if b.gauth == nil {
		b.sendText(chatID, "🔴 Google Account profile management is unavailable on this installation.", mainMenuKB())
		return
	}
	// A pasted export can arrive wrapped in accidental whitespace or a
	// code fence; strip a single fence so the parser sees the real file.
	text := strings.TrimSpace(string(raw))
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSuffix(text, "```")
	raw = []byte(strings.TrimSpace(text))
	var sum googleauth.CookieSummary
	var err error
	if _, perr := googleauth.ParseCookieString(raw); perr == nil {
		sum, err = b.gauth.SaveCookieString(userID, string(raw))
	} else {
		sum, err = b.gauth.SaveCookies(userID, raw)
	}
	if err != nil {
		b.log.Warnf("[PIPELINE:googleauth] user %d: cookie import rejected: %v", userID, err)
		b.sendText(chatID, "❌ Cookie import failed: "+esc(err.Error())+"\n\nCheck the export (google.com cookies, signed in, not expired) and send the cookies.txt file — or paste its contents — again. Send /cancel to stop.", nil)
		return
	}
	b.clearFlow(userID)
	expiry := "session-only (no expiry recorded)"
	if sum.HasExpiry {
		expiry = sum.EarliestExpiry.Format("2006-01-02 15:04 UTC")
	}
	b.sendText(chatID, fmt.Sprintf("✅ <b>Google cookies imported</b> (%d cookies, earliest expiry <code>%s</code>).\n\nThey are stored encrypted and injected fresh into each session's own browser, so the next session joins signed in as you. Nothing about the sign-in is kept in any on-disk browser profile — every session re-injects them from the jar. If Google rejects them or they expire, the session will fail honestly and ask you to re-export — never a silent guest join.", sum.Count, esc(expiry)), mainMenuKB())
	b.log.Infof("[PIPELINE:googleauth] user %d: imported %d Google cookies", userID, sum.Count)
}

// handleAccountCookiesDelete removes the stored jar and re-renders /account.
func (b *Bot) handleAccountCookiesDelete(chatID, userID int64, msgID int) {
	if b.gauth == nil {
		return
	}
	if err := b.gauth.DeleteCookies(userID); err != nil {
		b.sendText(chatID, "❌ Could not delete the stored cookies: "+esc(err.Error()), nil)
		return
	}
	b.showAccount(chatID, userID, msgID)
}
