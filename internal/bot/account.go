package bot

import (
	"context"
	"fmt"

	"github.com/go-rod/rod/lib/proto"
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

// googleCookiesFor loads the stored jar for a launch as CDP params. It
// returns (nil, false, nil) when nothing is stored — the launch proceeds
// as a guest — and (nil, true, err) when a jar IS stored but cannot be
// used (expired, incomplete, unreadable): the launch must then fail
// honestly instead of silently joining as a guest. The stored check goes
// through LoadCookies (not the redacted summary) so a corrupt jar file
// reads as "stored but broken", never as "nothing stored".
func (b *Bot) googleCookiesFor(userID int64) ([]*proto.NetworkCookieParam, bool, error) {
	if b.gauth == nil {
		return nil, false, nil
	}
	stored, err := b.gauth.LoadCookies(userID)
	if err != nil {
		return nil, true, err
	}
	if len(stored) == 0 {
		return nil, false, nil
	}
	params, err := b.gauth.LoadCookieParams(userID)
	if err != nil {
		return nil, true, err
	}
	return params, true, nil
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

// NotifyGoogleConnected notifies a user in Telegram when their Google OAuth flow succeeds.
func (b *Bot) NotifyGoogleConnected(userID int64, email, name string) {
	displayName := name
	if displayName == "" {
		displayName = email
	}
	text := fmt.Sprintf("🎉 <b>Google Account Connected!</b>\n\n"+
		"Signed in as: <b>%s</b> (<code>%s</code>)\n\n"+
		"Your verified Google identity is now securely linked to your Telegram account. The bot will join meetings with this display name.\n\n"+
		"⚠️ OAuth alone does not sign the bot into Meet — it still joins as a guest. To join signed in, import your Google cookies in /account (🍪 Import Google cookies).",
		esc(displayName), esc(email))

	// Send to user's chat ID (for private bots, chatID == userID)
	b.sendText(userID, text, mainMenuKB())
}
