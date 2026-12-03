package bot

import (
	"fmt"
	"strings"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/Opselon/TeleMeetBot/internal/googleauth"
)

// accountText formats the Google Account status card.
//
// The card is honest about the two separate things it reports, because
// conflating them was the old bug: OAuth (the "Connected" line) only proves
// a Google identity and sets the Meet display name — it does NOT sign the
// bot into Meet. Only the imported cookie jar (the "Google cookies" line)
// does that. A user with OAuth connected and no cookies still joins as a
// guest, and the card must say so.
func accountText(sum googleauth.AccountSummary) string {
	var sb strings.Builder
	sb.WriteString("🔐 <b>Google Account Profile</b>\n\n")
	if sum.Connected {
		sb.WriteString("Status: <b>Connected</b> ✅\n")
		if sum.Name != "" {
			sb.WriteString(fmt.Sprintf("• <b>Name:</b> %s\n", esc(sum.Name)))
		}
		sb.WriteString(fmt.Sprintf("• <b>Email:</b> <code>%s</code>\n", esc(sum.Email)))
		sb.WriteString("• <b>Protocol:</b> OAuth 2.0 / OpenID Connect (PKCE S256)\n")
		sb.WriteString("• <b>Security:</b> AES-256-GCM encrypted tokens at rest\n")
		if !sum.ConnectedAt.IsZero() {
			sb.WriteString(fmt.Sprintf("• <b>Connected:</b> <code>%s</code>\n", sum.ConnectedAt.Format("2006-01-02 15:04:05 UTC")))
		}
		sb.WriteString("\n<i>OAuth only sets the display name the bot joins with. It does not sign the bot into Meet — for a signed-in join, add your Google profile with the live link below.</i>")
	} else {
		sb.WriteString("Status: <b>Guest Mode (Not connected)</b> 🚪\n\n")
		sb.WriteString("Connect your Google Account securely using official Google Sign-In (OAuth 2.0 + OpenID Connect).\n\n")
		sb.WriteString("• <b>Zero passwords or manual cookies:</b> Official Google consent screen\n")
		sb.WriteString("• <b>PKCE & State Validation:</b> Protected against CSRF and code injection\n")
		sb.WriteString("• <b>AES-256-GCM:</b> Tokens encrypted at rest with multi-tenant isolation\n\n")
		sb.WriteString("<i>Connecting only sets the display name the bot joins with. It does not sign the bot into Meet — for a signed-in join, add your Google profile with the live link below.</i>\n")
	}
	sb.WriteString("\n🍪 <b>Google cookies:</b> ")
	if sum.CookiesStored {
		if sum.CookieEarliestExpiry.IsZero() {
			sb.WriteString(fmt.Sprintf("stored ✅ (%d cookies, session-only — no expiry recorded)", sum.CookieCount))
		} else {
			sb.WriteString(fmt.Sprintf("stored ✅ (%d cookies, earliest expiry <code>%s</code>)", sum.CookieCount, sum.CookieEarliestExpiry.Format("2006-01-02 15:04 UTC")))
		}
		sb.WriteString("\n<i>The bot joins Meet signed in with these cookies. If Google rejects them, the session fails honestly and asks you to add the profile again — it never silently falls back to guest.</i>")
	} else {
		sb.WriteString("not stored — the bot joins as a guest 🚪\n")
		sb.WriteString("<i>Easiest way: tap 🔗 Add Google profile (live link) below and sign in to Google inside the server's browser. Manual cookie export (🍪 Import Google cookies) still works as a fallback.</i>")
	}
	return sb.String()
}

// accountKB builds the keyboard for the Google Account card.
func accountKB(sum googleauth.AccountSummary, authURL string) *tgbotapi.InlineKeyboardMarkup {
	var kbRows [][]tgbotapi.InlineKeyboardButton
	// The live link is the primary path to a signed-in Meet join: the
	// user signs in inside the server's own browser and the server
	// builds the profile/cookies itself. It goes FIRST, ahead of the
	// OAuth row (OAuth only sets the display name). Manual cookie
	// import stays below as the fallback.
	kbRows = append(kbRows, []tgbotapi.InlineKeyboardButton{
		tgbotapi.NewInlineKeyboardButtonData("🔗 Add Google profile (live link)", cbAccountAddProfile),
	})
	if sum.Connected {
		var actionRow []tgbotapi.InlineKeyboardButton
		if authURL != "" {
			actionRow = append(actionRow, tgbotapi.NewInlineKeyboardButtonURL("🔄 Reconnect Google", authURL))
		}
		actionRow = append(actionRow, tgbotapi.NewInlineKeyboardButtonData("🗑 Disconnect Account", cbAccountRemove))
		kbRows = append(kbRows, actionRow)
	} else {
		if authURL != "" {
			kbRows = append(kbRows, []tgbotapi.InlineKeyboardButton{
				tgbotapi.NewInlineKeyboardButtonURL("🌐 Continue with Google", authURL),
			})
		} else {
			kbRows = append(kbRows, []tgbotapi.InlineKeyboardButton{
				tgbotapi.NewInlineKeyboardButtonData("🌐 Sign In with Google", cbAccountConnect),
			})
		}
	}
	// Cookie import is independent of OAuth: it is the only path to a
	// signed-in Meet join, and it works with no OAuth profile at all.
	cookieRow := []tgbotapi.InlineKeyboardButton{
		tgbotapi.NewInlineKeyboardButtonData("🍪 Import Google cookies", cbAccountCookiesImport),
	}
	if sum.CookiesStored {
		cookieRow = append(cookieRow, tgbotapi.NewInlineKeyboardButtonData("🗑 Delete cookies", cbAccountCookiesDelete))
	}
	kbRows = append(kbRows, cookieRow)
	kbRows = append(kbRows, []tgbotapi.InlineKeyboardButton{
		tgbotapi.NewInlineKeyboardButtonData("ℹ️ Meet & OAuth Info", cbAccountHelp),
		tgbotapi.NewInlineKeyboardButtonData("⬅️ Back to Menu", cbHome),
	})
	return &tgbotapi.InlineKeyboardMarkup{InlineKeyboard: kbRows}
}

// accountHelpText explains the OAuth 2.0 architecture and Google Meet integration policies.
func accountHelpText() string {
	return strings.TrimSpace(`
ℹ️ <b>Google OAuth 2.0 & Google Meet Integration</b>

<b>Security Architecture:</b>
• <b>OAuth 2.0 + OpenID Connect:</b> Official Google Sign-In using Authorization Code flow with PKCE (Proof Key for Code Exchange, S256).
• <b>Strict State & Nonce:</b> Cryptographically signed state and random nonces prevent CSRF and replay attacks.
• <b>Token Protection:</b> All OAuth tokens are encrypted at rest using AES-256-GCM. Tokens are never exposed in logs or messages.
• <b>Multi-Tenant Isolation:</b> Token keys and storage are strictly isolated per Telegram user.

<b>Google Meet & Browser Authentication Boundary:</b>
• Google's security policy strictly isolates browser session cookies (meet.google.com) from OAuth 2.0 API tokens to protect against session hijacking.
• Third-party OAuth tokens cannot generate first-party Google Account browser cookies.
• Connecting your Google account only sets the display name the bot joins with (e.g. "Name (email)"). The bot still joins as a guest.
• You can revoke access or disconnect your account at any time with <b>Disconnect Account</b>.

<b>Joining Signed In — Live Add-Profile Link (recommended):</b>
• Tap <b>🔗 Add Google profile (live link)</b> in /account: the bot sends you a one-time link (valid 15 minutes).
• Open it: you see the server's browser live and sign in to Google yourself, inside that browser — your password/2FA is typed by you there and is never stored or logged.
• When Google accepts the sign-in, the server saves the session cookies (encrypted cookie jar), closes the browser, and the link dies. The bot confirms in Telegram who you signed in as.

<b>Joining Signed In — Google Cookie Import (fallback):</b>
• The only other way the bot joins Meet signed in is with your real browser session cookies, exported by you from your own logged-in browser.
• In your browser: sign in to Google, export the cookies for google.com (e.g. with a "Get cookies.txt" / "Export Cookies" extension), then send the cookies.txt file here via <b>🍪 Import Google cookies</b> in /account (or paste its contents).
• The bot keeps only .google.com / .meet.google.com cookies, checks that the session cookies (SID + HSID/SSID) are present and unexpired, and stores them encrypted (AES-256-GCM, 0600). Cookie values are never shown or logged.
• The imported cookies are injected fresh into each session's own browser, so the next session joins signed in as you — the encrypted jar is re-rendered at every launch and stays the source of truth. Nothing about the sign-in is kept in any on-disk browser profile.
• If Google rejects the stored cookies, or they expire, the session fails with an honest error asking you to re-export — it never silently joins as a guest. Disconnecting your account also deletes the stored cookies.
`)
}

// cookieImportText is the prompt shown when the cookie import flow starts.
// It is the exact export + import procedure the user follows.
func cookieImportText() string {
	return strings.TrimSpace(`
🍪 <b>Import Google cookies — join Meet signed in</b>

<b>1. In your own browser</b> (Chrome / Firefox, on your computer or phone):
• Sign in to your Google account at google.com — and stay on google.com for the export.
• Install / open a cookies export extension (e.g. "Get cookies.txt LOCALLY" for Chrome, "Export Cookies" for Firefox).
• Export the cookies for <b>google.com</b> — the file is called <b>cookies.txt</b> (Netscape format). The session cookies live on .google.com and are sent to every Google service, including Meet — that one export is enough. (Exporting from accounts.google.com works too: it exports the same .google.com cookies.) You do NOT need youtube.com cookies.

<b>2. Send it here:</b>
• Attach the <b>cookies.txt</b> file to your next message in this chat, <i>or</i> paste its full contents as text.
• The bot accepts Netscape cookies.txt, JSON cookie exports, and a pasted "name=value; name=value" cookie string.

<b>What happens next:</b>
• Only .google.com / .meet.google.com cookies are kept; everything else is dropped.
• The bot checks the session cookies (SID + HSID/SSID) are present and not expired, then stores them encrypted (AES-256-GCM). Values are never shown or logged.
• The cookies are injected fresh into each session's own browser: every session joins as you, re-rendered from the encrypted jar. You only re-export when they expire or Google rejects them.
• Next session joins Meet signed in. If the cookies expire or Google rejects them, the session fails honestly and asks you to re-export — never a silent guest join.
• Send /cancel to stop without importing anything.
`)
}
