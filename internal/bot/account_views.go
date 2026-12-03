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
// bot into Meet. Only the persistent Chromium profile (the "Google
// profile" line, hasProfile) does that: sessions launch on that
// profile, which the user signed into once via the live link. A user
// with OAuth connected and no profile cannot start a session at all —
// there is no guest join any more — and the card must say so.
func accountText(sum googleauth.AccountSummary, hasProfile bool) string {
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
	sb.WriteString("\n👤 <b>Google profile:</b> ")
	if hasProfile {
		sb.WriteString("stored ✅\n")
		sb.WriteString("<i>The bot opens this browser profile for every session and joins Meet signed in as you. If Google rejects it or signs it out, the session fails honestly and asks you to add the profile again — it never silently falls back to guest.</i>")
	} else {
		sb.WriteString("not added — sessions cannot start 🚪\n")
		sb.WriteString("<i>Tap 🔗 Add Google profile (live link) below and sign in to Google inside the server's browser — once. There is no guest join: a session needs the profile.</i>")
	}
	return sb.String()
}

// accountKB builds the keyboard for the Google Account card.
func accountKB(sum googleauth.AccountSummary, authURL string, hasProfile bool) *tgbotapi.InlineKeyboardMarkup {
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
	// Removing the profile is the only destructive profile action:
	// it wipes the persistent Chromium profile (and any legacy cookie
	// jar still on disk). Offered only while a profile exists.
	if hasProfile {
		kbRows = append(kbRows, []tgbotapi.InlineKeyboardButton{
			tgbotapi.NewInlineKeyboardButtonData("🗑 Remove Google profile", cbAccountRemoveProfile),
		})
	}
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
• Connecting your Google account only sets the display name the bot joins with (e.g. "Name (email)"). It does not sign the bot into Meet.
• You can revoke access or disconnect your account at any time with <b>Disconnect Account</b>. Disconnecting OAuth does not remove the browser profile — that has its own button (<b>🗑 Remove Google profile</b>).

<b>Joining Signed In — Live Add-Profile Link:</b>
• Tap <b>🔗 Add Google profile (live link)</b> in /account: the bot sends you a one-time link (valid 15 minutes).
• Open it: you see the server's browser live and sign in to Google yourself, inside that browser — your password/2FA is typed by you there and is never stored or logged.
• When Google accepts the sign-in, the server keeps the browser profile, closes the browser, and the link dies. The bot confirms in Telegram who you signed in as. Every later session opens that same profile — sign in once, and it persists.
• If the profile is already signed in when you open a link, the bot confirms it immediately: the profile already holds your sign-in, so there is nothing to type.
• If Google rejects the profile or signs it out, the session fails with an honest error asking you to add the profile again — it never silently joins as a guest. There is no guest join.
`)
}
