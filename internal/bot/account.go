package bot

import (
	"context"
	"fmt"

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

	text := accountText(sum, b.hasGoogleProfile(userID))
	kb := accountKB(sum, authURL, b.hasGoogleProfile(userID))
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

// hasGoogleProfile reports whether userID has a persistent Chromium
// profile on disk — i.e. he signed in once via the /account live link.
// Only this — never OAuth — signs the Meet tab in: sessions launch on
// that profile, and the engine verifies it against Google before
// joining. A nil engine means "no profile" (the bot cannot launch
// sessions at all in that state).
func (b *Bot) hasGoogleProfile(userID int64) bool {
	if b.eng == nil {
		return false
	}
	return b.eng.HasPersistentProfile(fmt.Sprintf("%d", userID))
}

// handleAccountRemoveProfile wipes the user's persistent Chromium
// profile (the explicit /account "remove profile" action) and, in the
// same action, the legacy encrypted cookie jar if one is still on disk
// from the retired cookie-replay architecture. Nothing else is deleted:
// the OAuth profile stays (Disconnect Account is the separate action
// for it). A running session or a live sign-in browser refuses the
// removal — stop it first.
func (b *Bot) handleAccountRemoveProfile(chatID, userID int64, msgID int) {
	if b.eng == nil {
		b.sendText(chatID, "🔴 Profile removal is unavailable on this installation.", mainMenuKB())
		return
	}
	if err := b.eng.RemovePersistentProfile(fmt.Sprintf("%d", userID)); err != nil {
		b.log.Warnf("[PIPELINE:googleauth] user %d: remove profile failed: %v", userID, err)
		b.sendText(chatID, "❌ "+esc(err.Error()), mainMenuKB())
		return
	}
	if b.gauth != nil {
		if err := b.gauth.DeleteLegacyCookies(userID); err != nil && b.log != nil {
			b.log.Warnf("[PIPELINE:googleauth] user %d: legacy cookie jar cleanup failed: %v", userID, err)
		}
	}
	b.sendText(chatID, "🗑️ <b>Google profile removed.</b>\n\nThe server's browser profile for your Google account is deleted. The next session cannot join signed in until you add the profile again via /account (🔗 Add Google profile, live link).", mainMenuKB())
	b.showAccount(chatID, userID, msgID)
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
	if b.addProfileLink == nil {
		b.sendText(chatID, "🔴 The live add-profile link is unavailable on this installation.", mainMenuKB())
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
// succeeded and the profile is stored. The profile directory on the
// server IS the sign-in now: nothing was exported or stored besides
// it, and the next session launches on it.
func (b *Bot) NotifyAddProfile(userID int64, name, email string) {
	displayName := name
	if displayName == "" {
		displayName = email
	}
	text := fmt.Sprintf("✅ <b>Google profile added</b>\n\n"+
		"Signed in as: <b>%s</b> (<code>%s</code>)\n\n"+
		"The sign-in is kept in your browser profile on the server. The next session opens that profile and joins Meet signed in as you. If Google rejects it or signs it out, the session will fail honestly and ask you to add the profile again — it never silently falls back to guest.",
		esc(displayName), esc(email))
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
		"⚠️ OAuth alone does not sign the bot into Meet — sessions join signed in only from your browser profile. To join signed in, add your Google profile with the live link in /account (🔗 Add Google profile).",
		esc(displayName), esc(email))

	// Send to user's chat ID (for private bots, chatID == userID)
	b.sendText(userID, text, mainMenuKB())
}
