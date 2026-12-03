package bot

import (
	"context"
	"fmt"
	"strings"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// showAccount displays or edits the Google Account profile card for a user.
func (b *Bot) showAccount(chatID, userID int64, msgID int) {
	if b.gauth == nil {
		b.sendText(chatID, "🔴 Google Account profile management is unavailable on this installation.", mainMenuKB())
		return
	}
	sum := b.gauth.Summary(userID)
	authURL, err := b.gauth.AuthURL(userID)
	if err != nil && b.log != nil {
		b.log.Debugf("[PIPELINE:googleauth] generate authURL for user %d: %v", userID, err)
	}

	text := accountText(sum)
	kb := accountKB(sum, authURL)
	if msgID > 0 {
		_ = b.api.Edit(chatID, msgID, text, kb)
	} else {
		b.sendText(chatID, text, kb)
	}
}

// hasGoogleAccount reports whether userID has an active Google authentication profile.
func (b *Bot) hasGoogleAccount(userID int64) bool {
	if b.gauth == nil {
		return false
	}
	return b.gauth.Summary(userID).Connected
}

// hasSignedInCookies reports whether userID has a stored Google cookie jar.
// Only this — never OAuth — signs the Meet tab in.
func (b *Bot) hasSignedInCookies(userID int64) bool {
	if b.gauth == nil {
		return false
	}
	return b.gauth.CookiesSummary(userID).Stored
}

// googleCookiesFor loads the stored jar for a launch as a cookie string
// ("name=value; name=value", the 9router form). It returns ("", false,
// nil) when nothing is stored — the launch proceeds as a guest — and
// ("", true, err) when a jar IS stored but cannot be used (expired,
// incomplete, unreadable): the launch must then fail honestly instead
// of silently joining as a guest. The stored check goes through
// LoadCookies (not the redacted summary) so a corrupt jar file reads
// as "stored but broken", never as "nothing stored".
func (b *Bot) googleCookiesFor(userID int64) (string, bool, error) {
	if b.gauth == nil {
		return "", false, nil
	}
	stored, err := b.gauth.LoadCookies(userID)
	if err != nil {
		return "", true, err
	}
	if len(stored) == 0 {
		return "", false, nil
	}
	s, err := b.gauth.LoadCookieString(userID)
	if err != nil {
		return "", true, err
	}
	return s, true, nil
}

// cookieStringCount counts the "name=value" pairs in a cookie string,
// for log lines only (the string's byte length says nothing about how
// many cookies it holds).
func cookieStringCount(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	return strings.Count(s, ";") + 1
}

// handleAccountDisconnect revokes and deletes the stored Google OAuth profile for userID.
func (b *Bot) handleAccountDisconnect(chatID, userID int64, msgID int) {
	if b.gauth == nil {
		return
	}
	if err := b.gauth.Revoke(context.Background(), userID); err != nil && b.log != nil {
		b.log.Warnf("[PIPELINE:googleauth] user %d: revoke profile error: %v", userID, err)
	}
	b.showAccount(chatID, userID, msgID)
}

// handleAccountAddProfile generates a one-time live add-profile link
// and sends it to the user. CreateLink reuses the still-active link
// when one exists (returning it alongside a non-nil error), so a link
// is only an error when none could be produced at all.
func (b *Bot) handleAccountAddProfile(chatID, userID int64, msgID int) {
	if b.gauth == nil || b.addProfileLink == nil {
		b.sendText(chatID, "🔴 The live add-profile link is unavailable on this installation. Use 🍪 Import Google cookies in /account instead.", mainMenuKB())
		return
	}
	link, expires, err := b.addProfileLink(userID)
	if err != nil && link == "" {
		b.log.Warnf("[PIPELINE:addprofile] user %d: link generation failed: %v", userID, err)
		b.sendText(chatID, "❌ Could not create the link — please try again in a moment.", mainMenuKB())
		return
	}
	reused := ""
	if err != nil {
		reused = "\n\n<i>You already have an active link — this is the same one, still valid.</i>"
	}
	text := fmt.Sprintf("🔗 <b>Add Google profile — live link</b>\n\n"+
		"Open the link below (one-time use, valid until <code>%s</code>):\n%s\n\n"+
		"You will see the server's browser live — sign in with your Google account yourself (password / 2FA typed by you, inside that browser). When Google accepts the sign-in, the browser closes, the link dies, and I will confirm here who you signed in as.\n\n"+
		"Your password is never stored or logged. If the link expires, tap the button again for a fresh one.%s",
		esc(expires.Format("15:04 UTC")), esc(link), reused)
	kb := &tgbotapi.InlineKeyboardMarkup{InlineKeyboard: [][]tgbotapi.InlineKeyboardButton{
		{tgbotapi.NewInlineKeyboardButtonURL("🌐 Open the live sign-in page", link)},
		{tgbotapi.NewInlineKeyboardButtonData("⬅️ Back to Account", cbAccount)},
	}}
	if msgID > 0 {
		_ = b.api.Edit(chatID, msgID, text, kb)
	} else {
		b.sendText(chatID, text, kb)
	}
}

// NotifyAddProfile tells the user his live add-profile sign-in
// succeeded and the profile is stored.
func (b *Bot) NotifyAddProfile(userID int64, name, email string, cookieCount int) {
	displayName := name
	if displayName == "" {
		displayName = email
	}
	text := fmt.Sprintf("✅ <b>Google profile added</b>\n\n"+
		"Signed in as: <b>%s</b> (<code>%s</code>)\n\n"+
		"The bot stored %d Google session cookies (encrypted). The next session joins Meet signed in with this profile. If Google rejects them or they expire, the session will fail honestly and ask you to add the profile again — it never silently falls back to guest.",
		esc(displayName), esc(email), cookieCount)
	b.sendText(userID, text, mainMenuKB())
}

// NotifyAddProfileFailed tells the user his live sign-in worked in
// the browser but the profile could not be stored, so he should retry.
func (b *Bot) NotifyAddProfileFailed(userID int64) {
	b.sendText(userID, "❌ <b>Google profile could not be saved</b>\n\nThe sign-in worked in the server browser, but storing the profile failed. Please tap 🔗 Add Google profile (live link) in /account again for a fresh link.", mainMenuKB())
}

func (b *Bot) NotifyGoogleConnected(userID int64, email, name string) {
	displayName := name
	if displayName == "" {
		displayName = email
	}
	text := fmt.Sprintf("🎉 <b>Google Account Connected!</b>\n\n"+
		"Signed in as: <b>%s</b> (<code>%s</code>)\n\n"+
		"Your verified Google identity is now securely linked to your Telegram account. The bot will join meetings with this display name.\n\n"+
		"⚠️ OAuth alone does not sign the bot into Meet — it still joins as a guest. To join signed in, add your Google profile with the live link in /account (🔗 Add Google profile), or import your Google cookies there (🍪 Import Google cookies).",
		esc(displayName), esc(email))

	// Send to user's chat ID (for private bots, chatID == userID)
	b.sendText(userID, text, mainMenuKB())
}
