package bot

// Per-user settings: the SQLite-backed preferences screen and its callbacks.
//
// Every setting follows the same loop: load the current value from the
// store, validate the requested change, persist it transactionally, refresh
// the screen with the value that was actually saved, and report failures
// honestly. When the SQLite store is unavailable (b.set == nil) the bot
// falls back to the legacy JSON accessors so the feature never dies just
// because one database could not open.

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/Opselon/TeleMeetBot/internal/engine"
	"github.com/Opselon/TeleMeetBot/internal/store"
)

// Settings is the per-user preferences surface the bot needs
// (*store.UserStore implements it). Methods use bounded contexts internally,
// so implementations must not block indefinitely.
type Settings interface {
	Get(ctx context.Context, userID int64) (store.UserSettings, error)
	GetRaw(ctx context.Context, userID int64) (store.UserSettings, bool, error)
	SetAudioLang(ctx context.Context, userID int64, lang string) (store.UserSettings, error)
	SetMediaMode(ctx context.Context, userID int64, mode string) (store.UserSettings, error)
	SetVolume(ctx context.Context, userID int64, volume int) (store.UserSettings, error)
	SetSpeed(ctx context.Context, userID int64, speed float64) (store.UserSettings, error)
	SetAutoplay(ctx context.Context, userID int64, on bool) (store.UserSettings, error)
	SetRepeatMode(ctx context.Context, userID int64, mode string) (store.UserSettings, error)
	SetQualityPolicy(ctx context.Context, userID int64, policy string) (store.UserSettings, error)
	SetCaptionPolicy(ctx context.Context, userID int64, policy string) (store.UserSettings, error)
	SetCaptionLang(ctx context.Context, userID int64, lang string) (store.UserSettings, error)
	SetGuestName(ctx context.Context, userID int64, name string) (store.UserSettings, error)
	SaveWorkflowDraft(ctx context.Context, snap store.WorkflowDraft) error
	LoadWorkflowDraft(ctx context.Context, userID int64, maxAge time.Duration) (store.WorkflowDraft, bool, error)
	DeleteWorkflowDraft(ctx context.Context, userID int64) error
	ResetUser(ctx context.Context, userID int64) (bool, error)
	ResetAllPreferences(ctx context.Context) (int, error)
	Preferences(ctx context.Context) (map[int64]store.UserSettings, error)
	KnownUserIDs(ctx context.Context, extra ...int64) ([]int64, error)
	GetSetting(ctx context.Context, key string) (string, bool, error)
	SetSetting(ctx context.Context, key, value string) error
	SaveSessionQueue(ctx context.Context, snap store.SessionQueueSnapshot) error
	LoadSessionQueue(ctx context.Context, ownerID int64, sessionID string) (store.SessionQueueSnapshot, bool, error)
	LatestInterruptedQueue(ctx context.Context, ownerID int64) (store.SessionQueueSnapshot, bool, error)
	MarkQueuesInterrupted(ctx context.Context) (int, error)
	DeleteSessionQueue(ctx context.Context, ownerID int64, sessionID string) error
	QueueStats(ctx context.Context) (store.QueueStats, error)
}

// settingsOpTimeout bounds one settings operation. SQLite is local; a wedged
// disk must not hold a Telegram handler open.
const settingsOpTimeout = 5 * time.Second

// userSettings returns the caller's saved preferences, falling back to the
// legacy JSON store when SQLite settings are unavailable.
func (b *Bot) userSettings(userID int64) store.UserSettings {
	if b.set != nil {
		ctx, cancel := context.WithTimeout(context.Background(), settingsOpTimeout)
		defer cancel()
		u, err := b.set.Get(ctx, userID)
		if err != nil {
			b.log.Warnf("[PIPELINE:settings] get %d: %v", userID, err)
			return store.DefaultUserSettings()
		}
		return u
	}
	// Legacy fallback: the two preferences the JSON store knows about.
	return store.UserSettings{
		AudioLang:  b.st.GetUserAudioLang(userID),
		MediaMode:  b.st.GetUserMediaMode(userID),
		Autoplay:   true,
		RepeatMode: store.RepeatOff,
	}
}

// applyUserSetting persists one change and returns the refreshed screen.
// The returned toast is empty on success when the saved value speaks for
// itself, and carries the failure reason otherwise.
func (b *Bot) applyUserSetting(userID int64, apply func(ctx context.Context) (store.UserSettings, error)) (store.UserSettings, string) {
	if b.set == nil {
		return b.userSettings(userID), "settings storage unavailable on this installation"
	}
	ctx, cancel := context.WithTimeout(context.Background(), settingsOpTimeout)
	defer cancel()
	u, err := apply(ctx)
	if err != nil {
		b.log.Warnf("[PIPELINE:settings] update %d: %v", userID, err)
		return b.userSettings(userID), truncate(err.Error(), 120)
	}
	return u, ""
}

// saveMediaMode persists the media mode in the one authoritative store
// (SQLite when available, the legacy JSON store otherwise) and returns the
// value that was actually saved plus a failure toast ("" on success). The
// toast the user sees always names the saved value, never a stale one: the
// old handler wrote only the legacy store while the launch path read SQLite,
// so the toast said "Saved: Download & Stream" while the engine still got
// "browser".
func (b *Bot) saveMediaMode(userID int64, mode string) (string, string) {
	norm := engine.NormalizePlaybackMode(mode)
	if b.set != nil {
		u, toast := b.applyUserSetting(userID, func(ctx context.Context) (store.UserSettings, error) {
			return b.set.SetMediaMode(ctx, userID, norm)
		})
		if toast != "" {
			return u.MediaMode, toast
		}
		// Keep the legacy store in sync so a downgrade does not resurrect a
		// stale mode; the SQLite value is authoritative either way.
		_ = b.st.SetUserMediaMode(userID, u.MediaMode)
		return u.MediaMode, ""
	}
	if err := b.st.SetUserMediaMode(userID, norm); err != nil {
		b.log.Warnf("set media mode %d: %v", userID, err)
		return b.st.GetUserMediaMode(userID), truncate(err.Error(), 120)
	}
	return b.st.GetUserMediaMode(userID), ""
}

// saveAudioLang is saveMediaMode for the audio language: one authoritative
// store, the saved value (not the requested one) back to the caller, and a
// failure toast instead of a false "Saved".
func (b *Bot) saveAudioLang(userID int64, lang string) (string, string) {
	norm := engine.NormalizeAudioLang(lang)
	if b.set != nil {
		u, toast := b.applyUserSetting(userID, func(ctx context.Context) (store.UserSettings, error) {
			return b.set.SetAudioLang(ctx, userID, norm)
		})
		if toast != "" {
			return u.AudioLang, toast
		}
		_ = b.st.SetUserAudioLang(userID, u.AudioLang)
		return u.AudioLang, ""
	}
	b.st.SetUserAudioLang(userID, norm)
	return b.st.GetUserAudioLang(userID), ""
}

// settingsScreenText renders the per-user preferences screen. Every value
// shown is the saved value, so a failed write is visible immediately.
func settingsScreenText(u store.UserSettings) string {
	var sb strings.Builder
	sb.WriteString("⚙️ <b>Your settings</b>\n\n")
	sb.WriteString("These preferences are saved for your account and applied to every stream you launch.\n\n")
	sb.WriteString(fmt.Sprintf("🎵 Audio language: <b>%s</b>\n", esc(engine.AudioLangDisplayName(engine.NormalizeAudioLang(u.AudioLang)))))
	sb.WriteString(fmt.Sprintf("%s Media mode: <b>%s</b>\n", engine.PlaybackModeEmoji(engine.NormalizePlaybackMode(u.MediaMode)), esc(engine.PlaybackModeDisplay(engine.NormalizePlaybackMode(u.MediaMode)))))
	if u.Volume > 0 {
		sb.WriteString(fmt.Sprintf("🔊 Start volume: <b>%d%%</b>\n", u.Volume))
	} else {
		sb.WriteString("🔊 Start volume: <i>server default</i>\n")
	}
	if u.Speed > 0 {
		sb.WriteString(fmt.Sprintf("⚡️ Start speed: <b>%.2gx</b>\n", u.Speed))
	} else {
		sb.WriteString("⚡️ Start speed: <i>server default</i>\n")
	}
	if u.Autoplay {
		sb.WriteString("▶️ Auto-advance: <b>on</b> — the next queue item plays when one ends\n")
	} else {
		sb.WriteString("▶️ Auto-advance: <b>off</b> — playback stops at the end of each item\n")
	}
	sb.WriteString(fmt.Sprintf("🔁 Repeat: <b>%s</b>\n", esc(repeatDisplay(u.RepeatMode))))
	if strings.TrimSpace(u.GuestName) != "" {
		sb.WriteString(fmt.Sprintf("👤 Guest name: <b>%s</b>\n", esc(truncate(u.GuestName, 60))))
	} else {
		sb.WriteString("👤 Guest name: <i>auto</i> (verified Google identity or server default)\n")
	}
	sb.WriteString(fmt.Sprintf("🎞️ Video quality: <b>%s</b>\n", esc(engine.QualityPolicyDisplay(u.QualityPolicy))))
	sb.WriteString(fmt.Sprintf("💬 Captions: <b>%s</b>", esc(engine.CaptionPolicyDisplay(u.CaptionPolicy))))
	if u.CaptionLang != "" {
		sb.WriteString(fmt.Sprintf(" \u00b7 <b>%s</b>", esc(u.CaptionLang)))
	}
	sb.WriteString("\n")
	sb.WriteString("\n<i>Pick a row below to change it. Changes survive bot restarts.</i>")
	return sb.String()
}

func repeatDisplay(mode string) string {
	switch store.NormalizeRepeatMode(mode) {
	case store.RepeatOne:
		return "one item"
	case store.RepeatAll:
		return "whole queue"
	default:
		return "off"
	}
}

// userSettingsKB renders the settings keyboard: one row per editable value
// plus reset and dashboard. The audio-language and media-mode rows deep-link
// into their dedicated pickers.
func userSettingsKB(u store.UserSettings) *tgbotapi.InlineKeyboardMarkup {
	autoplayLabel := "▶️ Auto-advance: on ✅"
	if !u.Autoplay {
		autoplayLabel = "▶️ Auto-advance: off ⬜️"
	}
	guestLabel := "👤 Guest name: auto"
	if strings.TrimSpace(u.GuestName) != "" {
		guestLabel = "👤 Guest name: " + truncate(u.GuestName, 24)
	}
	return &tgbotapi.InlineKeyboardMarkup{InlineKeyboard: [][]tgbotapi.InlineKeyboardButton{
		{
			tgbotapi.NewInlineKeyboardButtonData("🎵 Audio language", cbAudioLang),
			tgbotapi.NewInlineKeyboardButtonData("⬇️ Media mode", cbMediaMode),
		},
		{
			tgbotapi.NewInlineKeyboardButtonData("🔊 Start volume", "set:volume"),
			tgbotapi.NewInlineKeyboardButtonData("⚡️ Start speed", "set:speed"),
		},
		{
			tgbotapi.NewInlineKeyboardButtonData(autoplayLabel, "set:autoplay"),
			tgbotapi.NewInlineKeyboardButtonData("🔁 Repeat: "+repeatDisplay(u.RepeatMode), "set:repeat"),
		},
		{
			tgbotapi.NewInlineKeyboardButtonData("🎞️ Video quality: "+engine.QualityPolicyDisplay(u.QualityPolicy), "set:quality"),
		},
		{
			tgbotapi.NewInlineKeyboardButtonData("💬 Captions: "+engine.CaptionPolicyDisplay(u.CaptionPolicy), "set:captions"),
		},
		{
			tgbotapi.NewInlineKeyboardButtonData(guestLabel, "set:guestname"),
		},
		{
			tgbotapi.NewInlineKeyboardButtonData("🌐 Egress / Proxy", "set:proxy"),
		},
		{
			tgbotapi.NewInlineKeyboardButtonData("♻️ Reset to defaults", "set:reset"),
		},
		{
			tgbotapi.NewInlineKeyboardButtonData("⬅️ Dashboard", cbHome),
		},
	}}
}

// showUserSettings renders (or refreshes) the settings screen from the store.
func (b *Bot) showUserSettings(chatID int64, msgID int, userID int64) {
	u := b.userSettings(userID)
	text := settingsScreenText(u)
	kb := userSettingsKB(u)
	if msgID > 0 {
		_ = b.api.Edit(chatID, msgID, text, kb)
		return
	}
	b.sendText(chatID, text, kb)
}

// handleSettingsCallback routes every "set:" button. Each verb persists the
// change, then re-renders the screen from the saved row. Verb forms:
//
//	set:back              → back to the settings screen
//	set:volume | set:speed → open the numeric pickers
//	set:vol:<n>           → store the start volume
//	set:spd:<x>           → store the start speed
//	set:autoplay          → toggle auto-advance
//	set:repeat            → cycle off → one → all
//	set:reset             → delete the row (defaults apply again)
func (b *Bot) handleSettingsCallback(chatID, userID int64, msgID int, q *tgbotapi.CallbackQuery, data string) {
	parts := strings.SplitN(strings.TrimPrefix(data, "set:"), ":", 3)
	verb := parts[0]
	var toast string
	var u store.UserSettings
	switch verb {
	case "back":
		// "⬅️ Settings" is the back button of the settings pickers. When the
		// user arrived from the PRE-LAUNCH CONFIRM CARD (confirmKB renders
		// set:quality / set:captions), returning to the settings screen
		// stranded them: no button there leads back to the wizard, so the
		// pending draft's review card was lost and had to be rebuilt by
		// hand. When a creation flow is open, go back to where they came
		// from — the wizard screen — and only otherwise to settings.
		if f := b.getFlow(userID); f != nil {
			if _, isCreation := workflowStateOf(f); isCreation {
				_ = b.api.AnswerCallback(q.ID, "")
				_ = b.api.Edit(chatID, msgID, b.workflowScreenText(userID, f), b.workflowScreenKB(userID, f))
				return
			}
		}
		_ = b.api.AnswerCallback(q.ID, "")
		b.showUserSettings(chatID, msgID, userID)
		return
	case "autoplay":
		current := b.userSettings(userID).Autoplay
		u, toast = b.applyUserSetting(userID, func(ctx context.Context) (store.UserSettings, error) {
			return b.set.SetAutoplay(ctx, userID, !current)
		})
		if toast == "" {
			toast = "auto-advance " + boolWord(!current)
		}
	case "repeat":
		current := store.NormalizeRepeatMode(b.userSettings(userID).RepeatMode)
		next := store.RepeatOff
		switch current {
		case store.RepeatOff:
			next = store.RepeatOne
		case store.RepeatOne:
			next = store.RepeatAll
		}
		u, toast = b.applyUserSetting(userID, func(ctx context.Context) (store.UserSettings, error) {
			return b.set.SetRepeatMode(ctx, userID, next)
		})
		if toast == "" {
			toast = "repeat: " + repeatDisplay(next)
		}
	case "quality":
		_ = b.api.AnswerCallback(q.ID, "")
		u := b.userSettings(userID)
		_ = b.api.Edit(chatID, msgID, qualitySettingsText(u), qualitySettingsKB(u))
		return
	case "q":
		if len(parts) < 2 {
			_ = b.api.AnswerCallback(q.ID, "bad policy")
			return
		}
		u, toast = b.applyUserSetting(userID, func(ctx context.Context) (store.UserSettings, error) {
			return b.set.SetQualityPolicy(ctx, userID, parts[1])
		})
		if toast == "" {
			toast = "quality: " + engine.QualityPolicyDisplay(u.QualityPolicy)
		}
		_ = b.api.AnswerCallback(q.ID, toast)
		_ = b.api.Edit(chatID, msgID, qualitySettingsText(u), qualitySettingsKB(u))
		return
	case "captions":
		_ = b.api.AnswerCallback(q.ID, "")
		u := b.userSettings(userID)
		_ = b.api.Edit(chatID, msgID, captionSettingsText(u), captionSettingsKB(u))
		return
	case "cap":
		if len(parts) < 3 {
			_ = b.api.AnswerCallback(q.ID, "bad request")
			return
		}
		var u store.UserSettings
		switch parts[1] {
		case "pol":
			u, toast = b.applyUserSetting(userID, func(ctx context.Context) (store.UserSettings, error) {
				return b.set.SetCaptionPolicy(ctx, userID, parts[2])
			})
			if toast == "" {
				toast = "captions: " + engine.CaptionPolicyDisplay(u.CaptionPolicy)
			}
		case "lang":
			lang := engine.NormalizeCaptionLang(parts[2])
			if lang == "" && parts[2] != "none" {
				_ = b.api.AnswerCallback(q.ID, "bad language tag")
				return
			}
			if parts[2] == "none" {
				lang = ""
			}
			u, toast = b.applyUserSetting(userID, func(ctx context.Context) (store.UserSettings, error) {
				return b.set.SetCaptionLang(ctx, userID, lang)
			})
			if toast == "" {
				if lang == "" {
					toast = "subtitle language cleared"
				} else {
					toast = "subtitle language: " + lang
				}
			}
		default:
			_ = b.api.AnswerCallback(q.ID, "unknown caption setting")
			return
		}
		_ = b.api.AnswerCallback(q.ID, toast)
		_ = b.api.Edit(chatID, msgID, captionSettingsText(u), captionSettingsKB(u))
		return
	case "guestname":
		_ = b.api.AnswerCallback(q.ID, "send the new name")
		b.setFlow(userID, &flow{step: stepGuestName, parent: "settings"})
		var text strings.Builder
		text.WriteString("👤 <b>Guest display name</b>\n\n")
		if current := strings.TrimSpace(b.userSettings(userID).GuestName); current != "" {
			text.WriteString(fmt.Sprintf("Current: <b>%s</b>\n", esc(truncate(current, 60))))
		} else {
			text.WriteString("Current: <i>auto</i> — the bot uses your verified Google identity or the server default.\n")
		}
		text.WriteString("\nSend the name to display in the meeting (max 60 characters), or <code>-</code> to clear it.")
		_ = b.api.Edit(chatID, msgID, text.String(), playlistCancelKB())
	case "proxy":
		b.handleProxySetting(chatID, userID, msgID, q, parts)
		return
	case "volume", "speed":
		// Numeric pickers have their own screens; the row button just opens them.
		_ = b.api.AnswerCallback(q.ID, "")
		if verb == "volume" {
			b.showVolumePicker(chatID, msgID, userID)
		} else {
			b.showSpeedPicker(chatID, msgID, userID)
		}
		return
	case "vol":
		if len(parts) < 2 {
			_ = b.api.AnswerCallback(q.ID, "bad volume")
			return
		}
		v, ok := parseID(parts[1])
		if !ok || v > 100 {
			_ = b.api.AnswerCallback(q.ID, "volume must be 0-100")
			return
		}
		u, toast = b.applyUserSetting(userID, func(ctx context.Context) (store.UserSettings, error) {
			return b.set.SetVolume(ctx, userID, int(v))
		})
		if toast == "" {
			toast = fmt.Sprintf("start volume %d%%", v)
		}
	case "spd":
		if len(parts) < 2 {
			_ = b.api.AnswerCallback(q.ID, "bad speed")
			return
		}
		var speed float64
		if _, err := fmt.Sscanf(parts[1], "%g", &speed); err != nil || speed < 0.25 || speed > 4 {
			_ = b.api.AnswerCallback(q.ID, "speed must be 0.25-4.0")
			return
		}
		u, toast = b.applyUserSetting(userID, func(ctx context.Context) (store.UserSettings, error) {
			return b.set.SetSpeed(ctx, userID, speed)
		})
		if toast == "" {
			toast = fmt.Sprintf("start speed %.2gx", speed)
		}
	case "reset":
		if b.set == nil {
			_ = b.api.AnswerCallback(q.ID, "settings storage unavailable")
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), settingsOpTimeout)
		_, err := b.set.ResetUser(ctx, userID)
		cancel()
		if err != nil {
			b.log.Warnf("[PIPELINE:settings] reset %d: %v", userID, err)
			_ = b.api.AnswerCallback(q.ID, "reset failed: "+truncate(err.Error(), 60))
			return
		}
		// Keep the legacy store in sync so a downgrade does not resurrect
		// the old values.
		_ = b.st.ResetUser(userID)
		u = b.userSettings(userID)
		toast = "settings reset to defaults"
	default:
		_ = b.api.AnswerCallback(q.ID, "unknown setting")
		return
	}
	_ = b.api.AnswerCallback(q.ID, toast)
	_ = b.api.Edit(chatID, msgID, settingsScreenText(u), userSettingsKB(u))
}

func boolWord(b bool) string {
	if b {
		return "on"
	}
	return "off"
}

// trySettingsInput consumes the settings screen's text steps (guest name,
// custom proxy URL).
func (b *Bot) trySettingsInput(chatID, userID int64, f *flow, text string) bool {
	if f.step == stepProxyCustom {
		raw := strings.TrimSpace(text)
		if raw == "-" {
			raw = ""
		}
		st, err := b.applyEgress(raw, nil)
		if err != nil {
			b.sendText(chatID, "❌ "+esc(err.Error())+"\n\nSend another address like <code>socks5://host:port</code>, or <code>-</code> to clear.", playlistCancelKB())
			return true
		}
		b.clearFlow(userID)
		if st.proxy == "" {
			b.sendText(chatID, "✅ Egress override cleared — the server default applies again.", nil)
		} else {
			b.sendText(chatID, "✅ Egress saved: <code>"+esc(st.proxy)+"</code> — new sessions use it.", nil)
		}
		b.showUserSettings(chatID, 0, userID)
		return true
	}
	if f.step != stepGuestName {
		return false
	}
	raw := strings.TrimSpace(text)
	if raw == "-" {
		raw = ""
	}
	sanitized, err := store.SanitizeGuestName(raw)
	if err != nil {
		b.sendText(chatID, "❌ "+esc(err.Error())+"\n\nSend another name, or <code>-</code> to clear it.", playlistCancelKB())
		return true
	}
	if _, applyErr := b.applyUserSetting(userID, func(ctx context.Context) (store.UserSettings, error) {
		return b.set.SetGuestName(ctx, userID, sanitized)
	}); applyErr != "" {
		b.sendText(chatID, "❌ Could not save the guest name: "+esc(applyErr), playlistCancelKB())
		return true
	}
	b.clearFlow(userID)
	if sanitized == "" {
		b.sendText(chatID, "✅ Guest name cleared — the auto identity applies again.", nil)
	} else {
		b.sendText(chatID, "✅ Guest name saved: <b>"+esc(truncate(sanitized, 60))+"</b>", nil)
	}
	b.showUserSettings(chatID, 0, userID)
	return true
}

// captionSettingsText renders the per-user captions picker.
func captionSettingsText(u store.UserSettings) string {
	lang := "no preference"
	if u.CaptionLang != "" {
		lang = u.CaptionLang
	}
	return fmt.Sprintf("💬 <b>Subtitles &amp; captions</b>\n\nPolicy: <b>%s</b>\nLanguage: <b>%s</b>\n\n"+
		"The policy applies to sessions you launch: Auto enables captions in your language when the source offers a track, Preferred requests your saved language explicitly, Original picks the source's own track when identifiable, Off disables captions.\n\n<i>The subtitle language is independent of your audio language. In Download &amp; Stream the track is fetched, converted to WebVTT and attached to the player; on direct YouTube the captions module is used best-effort.</i>",
		esc(engine.CaptionPolicyDisplay(u.CaptionPolicy)), esc(lang))
}

// captionSettingsKB renders the policy + language buttons.
func captionSettingsKB(u store.UserSettings) *tgbotapi.InlineKeyboardMarkup {
	var rows [][]tgbotapi.InlineKeyboardButton
	row := make([]tgbotapi.InlineKeyboardButton, 0, 2)
	for _, p := range captionPolicies {
		label := engine.CaptionPolicyDisplay(p)
		if engine.NormalizeCaptionPolicy(u.CaptionPolicy) == engine.NormalizeCaptionPolicy(p) {
			label = "✅ " + label
		}
		row = append(row, tgbotapi.NewInlineKeyboardButtonData(label, "set:cap:pol:"+p))
		if len(row) == 2 {
			rows = append(rows, row)
			row = make([]tgbotapi.InlineKeyboardButton, 0, 2)
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	lrow := make([]tgbotapi.InlineKeyboardButton, 0, 3)
	for _, lang := range commonCaptionLangs {
		label := lang
		if u.CaptionLang == lang {
			label = "✅ " + label
		}
		lrow = append(lrow, tgbotapi.NewInlineKeyboardButtonData(label, "set:cap:lang:"+lang))
		if len(lrow) == 3 {
			rows = append(rows, lrow)
			lrow = make([]tgbotapi.InlineKeyboardButton, 0, 3)
		}
	}
	if len(lrow) > 0 {
		rows = append(rows, lrow)
	}
	rows = append(rows, []tgbotapi.InlineKeyboardButton{
		tgbotapi.NewInlineKeyboardButtonData("🌐 Clear language", "set:cap:lang:none"),
		tgbotapi.NewInlineKeyboardButtonData("⬅️ Settings", "set:back"),
	})
	return &tgbotapi.InlineKeyboardMarkup{InlineKeyboard: rows}
}

func qualitySettingsText(u store.UserSettings) string {
	return fmt.Sprintf("🎞️ <b>Video quality policy</b>\n\nCurrent: <b>%s</b>\n\n"+
		"The policy steers the Download &amp; Stream extraction ladder (best format at or below the cap) and is recorded as the requested policy for direct playback, where YouTube's own player stays in control of adaptive quality.\n\n<i>New sessions start with this policy; running sessions are not interrupted.</i>",
		esc(engine.QualityPolicyDisplay(u.QualityPolicy)))
}

// qualitySettingsKB renders the policy buttons.
func qualitySettingsKB(u store.UserSettings) *tgbotapi.InlineKeyboardMarkup {
	var rows [][]tgbotapi.InlineKeyboardButton
	row := make([]tgbotapi.InlineKeyboardButton, 0, 2)
	for _, p := range qualityPolicies {
		label := engine.QualityPolicyDisplay(p)
		if engine.NormalizeQualityPolicy(u.QualityPolicy) == engine.NormalizeQualityPolicy(p) {
			label = "✅ " + label
		}
		row = append(row, tgbotapi.NewInlineKeyboardButtonData(label, "set:q:"+p))
		if len(row) == 2 {
			rows = append(rows, row)
			row = make([]tgbotapi.InlineKeyboardButton, 0, 2)
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	rows = append(rows, []tgbotapi.InlineKeyboardButton{
		tgbotapi.NewInlineKeyboardButtonData("⬅️ Settings", "set:back"),
	})
	return &tgbotapi.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// volumeChoices are the start-volume presets. 0 means "server default".
var volumeChoices = []int64{0, 25, 50, 75, 100}

// showVolumePicker renders the start-volume presets.
func (b *Bot) showVolumePicker(chatID int64, msgID int, userID int64) {
	u := b.userSettings(userID)
	var rows [][]tgbotapi.InlineKeyboardButton
	row := make([]tgbotapi.InlineKeyboardButton, 0, 3)
	for _, v := range volumeChoices {
		label := fmt.Sprintf("%d%%", v)
		if v == 0 {
			label = "default"
		}
		if u.Volume == int(v) {
			label = "✅ " + label
		}
		row = append(row, tgbotapi.NewInlineKeyboardButtonData(label, fmt.Sprintf("set:vol:%d", v)))
		if len(row) == 3 {
			rows = append(rows, row)
			row = make([]tgbotapi.InlineKeyboardButton, 0, 3)
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	rows = append(rows, []tgbotapi.InlineKeyboardButton{
		tgbotapi.NewInlineKeyboardButtonData("⬅️ Settings", "set:back"),
	})
	text := "🔊 <b>Start volume</b>\n\nThe volume new sessions start at. <i>default</i> keeps the server's configured volume."
	_ = b.api.Edit(chatID, msgID, text, &tgbotapi.InlineKeyboardMarkup{InlineKeyboard: rows})
}

// speedChoices are the start-speed presets. "default" keeps the server value.
var speedChoices = []string{"default", "0.75", "1", "1.25", "1.5", "2"}

// ---- egress (proxy) settings -------------------------------------------------

// Global app_settings keys for the egress override. The proxy value uses the
// same vocabulary as browser.proxy: a proxy URL, "direct", or "" (no override
// — the configured telemeetbot.yml value applies).
const (
	settingEgressProxy        = "egress.proxy"
	settingEgressMeetViaProxy = "egress.meet_via_proxy"
)

// egressPreset is one one-tap choice in the proxy menu. The bridge presets
// cover the standard deployment shape: the proxy listens on the server's
// loopback and the container reaches it over the Docker bridge gateway (or
// host.docker.internal).
var egressPresets = []egressPreset{
	{label: "🚫 Direct (no proxy)", value: "direct"},
	{label: "🌉 Bridge :3339", value: "socks5://172.17.0.1:3339"},
	{label: "🌐 Docker host :3339", value: "socks5://host.docker.internal:3339"},
}

type egressPreset struct {
	label string
	value string
}

// egressState is the effective egress as shown on the proxy screen.
type egressState struct {
	proxy      string // "", "direct", or a proxy URL
	meetVia    bool
	meetViaSet bool // the stored toggle exists (else the yml default applies)
}

// egressStateOf reads the stored override and resolves the effective values.
func (b *Bot) egressStateOf() egressState {
	st := egressState{}
	if b.set != nil {
		ctx, cancel := context.WithTimeout(context.Background(), settingsOpTimeout)
		defer cancel()
		if v, ok, err := b.set.GetSetting(ctx, settingEgressProxy); err == nil && ok {
			st.proxy = v
		}
		if v, ok, err := b.set.GetSetting(ctx, settingEgressMeetViaProxy); err == nil && ok {
			st.meetVia = v == "1"
			st.meetViaSet = true
		}
	}
	if !st.meetViaSet && b.cfg != nil {
		st.meetVia = b.cfg.Browser.MeetViaProxy
	}
	return st
}

// applyEgress persists and applies one egress override. It returns the
// effective state (what was actually saved) or an error carrying the reason.
func (b *Bot) applyEgress(proxy string, meetVia *bool) (egressState, error) {
	st := b.egressStateOf()
	if proxy != "" && proxy != "direct" {
		if err := validateProxyURL(proxy); err != nil {
			return st, err
		}
	}
	if b.set != nil {
		ctx, cancel := context.WithTimeout(context.Background(), settingsOpTimeout)
		defer cancel()
		if err := b.set.SetSetting(ctx, settingEgressProxy, proxy); err != nil {
			return st, err
		}
		if meetVia != nil {
			v := "0"
			if *meetVia {
				v = "1"
			}
			if err := b.set.SetSetting(ctx, settingEgressMeetViaProxy, v); err != nil {
				return st, err
			}
			st.meetVia = *meetVia
			st.meetViaSet = true
		}
	}
	st.proxy = proxy
	b.applyEgressToEngine(st.proxy, st.meetVia)
	return st, nil
}

// applyEgressToEngine hands the override to the real engine. Test fakes do
// not implement egressSetter and are skipped.
func (b *Bot) applyEgressToEngine(proxy string, meetVia bool) {
	if b.eng == nil {
		return
	}
	if es, ok := b.eng.(egressSetter); ok {
		es.SetEgressOverride(proxy, meetVia)
	}
}

// egressSetter is implemented by *engine.Manager: the runtime egress override.
type egressSetter interface {
	SetEgressOverride(proxy string, meetViaProxy bool)
}

// validateProxyURL accepts the proxy shapes Chromium takes: http(s):// or
// socks5:// with a host and port. Empty (clear) and "direct" are validated by
// the caller before this runs.
func validateProxyURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("not a valid proxy address: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "socks5" && scheme != "http" && scheme != "https" {
		return fmt.Errorf("proxy scheme must be socks5:// or http:// (got %q)", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("proxy needs a host:port, e.g. socks5://172.17.0.1:3339")
	}
	return nil
}

// proxySettingsText renders the egress screen.
func proxySettingsText(st egressState) string {
	var sb strings.Builder
	sb.WriteString("🌐 <b>Egress / Proxy</b>\n\n")
	switch {
	case st.proxy == "":
		sb.WriteString("Current: <i>server default</i> (from <code>telemeetbot.yml</code>)\n")
	case st.proxy == "direct":
		sb.WriteString("Current: <b>direct</b> — no proxy, even if the server configures one\n")
	default:
		sb.WriteString(fmt.Sprintf("Current: <code>%s</code>\n", esc(st.proxy)))
	}
	sb.WriteString(fmt.Sprintf("Meet via proxy: <b>%s</b>%s\n", boolWord(st.meetVia), meetViaSuffix(st)))
	sb.WriteString("\nGoogle serves its host gate to datacenter IPs (Hetzner, 2026-11-10: every entry attempt refused even on open meetings), while residential or WARP egress walks straight in. Route the browser through a cleaner proxy when joins stall on \"waiting for host\".\n\n")
	sb.WriteString("<i>Applies to NEW sessions; running ones keep their browser. The choice survives bot restarts.</i>")
	return sb.String()
}

func meetViaSuffix(st egressState) string {
	if st.meetViaSet {
		return ""
	}
	return " <i>(server default)</i>"
}

// proxySettingsKB renders the preset buttons, the Meet toggle and the custom
// entry.
func proxySettingsKB(st egressState) *tgbotapi.InlineKeyboardMarkup {
	var rows [][]tgbotapi.InlineKeyboardButton
	row := make([]tgbotapi.InlineKeyboardButton, 0, 2)
	for _, p := range egressPresets {
		label := p.label
		if st.proxy == p.value {
			label = "✅ " + label
		}
		row = append(row, tgbotapi.NewInlineKeyboardButtonData(label, "set:proxy:url:"+p.value))
		if len(row) == 2 {
			rows = append(rows, row)
			row = make([]tgbotapi.InlineKeyboardButton, 0, 2)
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	meetLabel := "🚪 Meet via proxy: "
	if st.meetVia {
		meetLabel += "on ✅"
	} else {
		meetLabel += "off ⬜️"
	}
	rows = append(rows,
		[]tgbotapi.InlineKeyboardButton{
			tgbotapi.NewInlineKeyboardButtonData(meetLabel, "set:proxy:meet"),
			tgbotapi.NewInlineKeyboardButtonData("✏️ Custom", "set:proxy:custom"),
		},
		[]tgbotapi.InlineKeyboardButton{
			tgbotapi.NewInlineKeyboardButtonData("⬅️ Settings", "set:back"),
		},
	)
	return &tgbotapi.InlineKeyboardMarkup{InlineKeyboard: rows}
}

// showProxySettings renders the egress screen. Admins only: one server, one
// egress — a non-admin must not reroute everyone's sessions.
func (b *Bot) showProxySettings(chatID int64, msgID int, userID int64) {
	st := b.egressStateOf()
	if msgID > 0 {
		_ = b.api.Edit(chatID, msgID, proxySettingsText(st), proxySettingsKB(st))
		return
	}
	b.sendText(chatID, proxySettingsText(st), proxySettingsKB(st))
}

// handleProxySetting runs the set:proxy:* callbacks.
func (b *Bot) handleProxySetting(chatID, userID int64, msgID int, q *tgbotapi.CallbackQuery, parts []string) {
	if b.cfg == nil || !b.cfg.IsAdmin(userID) {
		_ = b.api.AnswerCallback(q.ID, "admins only")
		return
	}
	if len(parts) < 2 {
		_ = b.api.AnswerCallback(q.ID, "")
		b.showProxySettings(chatID, msgID, userID)
		return
	}
	st := b.egressStateOf()
	var toast string
	switch parts[1] {
	case "url":
		if len(parts) < 3 {
			_ = b.api.AnswerCallback(q.ID, "bad preset")
			return
		}
		var err error
		st, err = b.applyEgress(parts[2], nil)
		if err != nil {
			_ = b.api.AnswerCallback(q.ID, "failed: "+truncate(err.Error(), 60))
			return
		}
		toast = "egress saved"
	case "direct":
		var err error
		st, err = b.applyEgress("direct", nil)
		if err != nil {
			_ = b.api.AnswerCallback(q.ID, "failed: "+truncate(err.Error(), 60))
			return
		}
		toast = "egress: direct"
	case "meet":
		next := !st.meetVia
		var err error
		st, err = b.applyEgress(st.proxy, &next)
		if err != nil {
			_ = b.api.AnswerCallback(q.ID, "failed: "+truncate(err.Error(), 60))
			return
		}
		toast = "meet via proxy " + boolWord(next)
	case "custom":
		_ = b.api.AnswerCallback(q.ID, "send the proxy URL")
		b.setFlow(userID, &flow{step: stepProxyCustom, parent: "settings"})
		var sb strings.Builder
		sb.WriteString("🌐 <b>Custom proxy</b>\n\nSend the proxy address Chromium accepts:\n")
		sb.WriteString("<code>socks5://host:port</code> or <code>http://host:port</code>\n\n")
		sb.WriteString("Send <code>-</code> to clear the override (server default applies again).")
		_ = b.api.Edit(chatID, msgID, sb.String(), playlistCancelKB())
		return
	default:
		_ = b.api.AnswerCallback(q.ID, "unknown proxy setting")
		return
	}
	_ = b.api.AnswerCallback(q.ID, toast)
	_ = b.api.Edit(chatID, msgID, proxySettingsText(st), proxySettingsKB(st))
}

// showSpeedPicker renders the start-speed presets.
func (b *Bot) showSpeedPicker(chatID int64, msgID int, userID int64) {
	u := b.userSettings(userID)
	var rows [][]tgbotapi.InlineKeyboardButton
	row := make([]tgbotapi.InlineKeyboardButton, 0, 3)
	for _, s := range speedChoices {
		label := s + "x"
		if s == "default" {
			label = "default"
		}
		if fmt.Sprintf("%g", u.Speed) == s {
			label = "✅ " + label
		}
		row = append(row, tgbotapi.NewInlineKeyboardButtonData(label, "set:spd:"+s))
		if len(row) == 3 {
			rows = append(rows, row)
			row = make([]tgbotapi.InlineKeyboardButton, 0, 3)
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	rows = append(rows, []tgbotapi.InlineKeyboardButton{
		tgbotapi.NewInlineKeyboardButtonData("⬅️ Settings", "set:back"),
	})
	text := "⚡️ <b>Start speed</b>\n\nThe playback speed new sessions start at. <i>default</i> keeps the server's configured speed."
	_ = b.api.Edit(chatID, msgID, text, &tgbotapi.InlineKeyboardMarkup{InlineKeyboard: rows})
}
