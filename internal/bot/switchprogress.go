package bot

// Switch progress UI.
//
// When the user sends a new link mid-session and taps switch, the bot used
// to send one static "Switching to …" message and then stay silent until
// the switch finished — the user waited blindly, sometimes for the whole
// download. This file renders a live progress message for the switch and
// updates it by EDITING the same message, so the chat never gets spammed:
//
//   - a block-character progress bar + % while downloading
//   - downloaded MB / total MB, download speed (MB/s) and ETA
//   - the current phase: downloading → preparing → switching → now playing
//   - a clear final state: "switched — now playing X" (or the failure text)
//
// The numbers come from the engine snapshot's DownloadProgress, which the
// switch download leg feeds from the media manager's real yt-dlp / fetch
// progress (see engine.subscribeDownloadProgress). When the total size is
// unknown, the bar and % are dropped and the message shows downloaded MB,
// speed and elapsed time instead.
//
// Edits are throttled: at most one edit every telegramEditInterval (15s),
// and only when the rendered text actually changed. The 1.5s interval the
// progress loop used to have is still an edit storm when a switch runs long
// (a 10-minute download would be 400 edits); 15s stays live while keeping
// the chat far under Telegram's flood control, and the 429 backoff in
// floodgate.go pauses the loop entirely while a block is active.
// The progress UI is additive: it only observes the switch (via the
// snapshot) and never touches the switch itself.

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Opselon/TeleMeetBot/internal/engine"
	"github.com/Opselon/TeleMeetBot/internal/media"
)

// switchProgressBarWidth is the number of blocks in the progress bar.
const switchProgressBarWidth = 10

// renderSwitchProgress renders one frame of the live switch message from a
// session snapshot. It is a pure function so the renderer (bar, numbers,
// phases, unknown-total fallback) is pinned by unit tests without a bot.
func renderSwitchProgress(st engine.Status, targetURL string, started time.Time) string {
	var sb strings.Builder
	sb.WriteString("🔀 <b>در حال تعویض ویدیو</b>\n")
	sb.WriteString("<code>" + esc(truncate(targetURL, 90)) + "</code>\n\n")

	prog := st.DownloadProgress
	phase := switchPhaseLabel(st, targetURL)
	elapsed := formatSwitchDuration(time.Since(started))

	if prog.Active {
		if prog.Total > 0 && prog.Percent >= 0 {
			sb.WriteString(renderSwitchBar(prog.Percent) + fmt.Sprintf(" %d%%\n", prog.Percent))
			sb.WriteString(fmt.Sprintf("%s / %s", humanBytesLocal(prog.Bytes), humanBytesLocal(prog.Total)))
		} else {
			// Total unknown: no % and no bar — downloaded MB, speed and
			// elapsed instead of a guess.
			sb.WriteString(fmt.Sprintf("⬇ %s", humanBytesLocal(prog.Bytes)))
		}
		if prog.Speed > 0 {
			sb.WriteString(fmt.Sprintf(" · %s/s", humanBytesLocal(prog.Speed)))
		}
		if prog.ETASeconds > 0 {
			sb.WriteString(fmt.Sprintf(" · باقیمانده: %s", formatSwitchDuration(time.Duration(prog.ETASeconds)*time.Second)))
		}
		sb.WriteString(fmt.Sprintf(" · %s", elapsed))
		sb.WriteString("\n")
	}
	sb.WriteString("مرحله: " + phase + "\n")
	return sb.String()
}

// switchPhaseLabel derives the user-facing phase from the snapshot's live
// signals: an active download is "downloading"; a finished download with
// the session still joining is "preparing" (the tab is being navigated and
// the player prepared); joining with no download in flight is "switching";
// a session whose media URL is already the target is "now playing".
func switchPhaseLabel(st engine.Status, targetURL string) string {
	if st.DownloadProgress.Active {
		return "در حال دانلود"
	}
	if st.MediaURL == targetURL && (st.State == engine.StateStreaming || st.State == engine.StatePaused) {
		return "در حال پخش"
	}
	if st.State == engine.StateJoining {
		if st.Phase == string(engine.PhaseDownloading) {
			return "در حال آماده‌سازی"
		}
		return "در حال تعویض"
	}
	return "در حال تعویض"
}

// renderSwitchBar renders a 10-block bar for a 0–100 percent value.
func renderSwitchBar(pct int) string {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	filled := (pct * switchProgressBarWidth) / 100
	return strings.Repeat("█", filled) + strings.Repeat("░", switchProgressBarWidth-filled)
}

// formatSwitchDuration renders a duration as m:ss (or "0:05" for sub-minute).
func formatSwitchDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int(d.Round(time.Second).Seconds())
	return fmt.Sprintf("%d:%02d", total/60, total%60)
}

// runSwitchWithProgress runs a user-initiated media switch with a live
// progress message: it sends the progress message, runs SwitchMedia, and
// edits the same message as the switch advances, finishing with the final
// state. It blocks exactly as long as the switch takes — the same as the
// old synchronous switch call — and never changes the switch itself.
//
// Final states (all edits of the same message, never a new message):
//   - success: "switched — now playing X" with the session card keyboard.
//   - failure: the failure text (same wording as the old switch-failed
//     message); the session kept streaming the previous track.
//   - superseded: a newer switch replaced this one — say so, do not claim
//     "now playing" for a URL the session is no longer switching to.
//   - session ended mid-switch: a neutral "session ended" line.
func (b *Bot) runSwitchWithProgress(chatID int64, s *engine.Session, target engine.MediaTarget) {
	started := time.Now()
	first := renderSwitchProgress(s.Snapshot(), target.URL, started)
	msgID, err := b.api.Send(chatID, first, nil)
	if err != nil {
		if errors.Is(err, errFloodBlocked) {
			// Telegram flood backoff (see floodgate.go): the gate already
			// logged the block once. The switch itself still runs — the
			// user asked for it — just without any Telegram message; the
			// session card refreshes once the window expires.
			_ = s.SwitchMedia(target.URL)
			return
		}
		// Telegram would not take the progress message: fall back to the
		// old behaviour (synchronous switch, outcome in a fresh message)
		// instead of leaving the user with nothing at all.
		b.log.Warnf("switch progress send: %v", err)
		b.runSwitchPlain(chatID, s, target)
		return
	}

	done := make(chan error, 1)
	go func() { done <- s.SwitchMedia(target.URL) }()

	ticker := time.NewTicker(b.editIntervalOrDefault())
	defer ticker.Stop()
	lastText := first
	for {
		select {
		case switchErr := <-done:
			b.finishSwitchProgress(chatID, msgID, s, target, switchErr)
			return
		case <-ticker.C:
			st := s.Snapshot()
			if engine.IsTerminalState(st.State) {
				// The session ended while the switch was in flight (the
				// user stopped it): stop editing and say so. The switch
				// goroutine finishes on its own into the buffered channel.
				_ = b.api.Edit(chatID, msgID, "⏹️ جلسه به پایان رسید.", nil)
				return
			}
			text := renderSwitchProgress(st, target.URL, started)
			if text == lastText {
				continue
			}
			if err := b.api.Edit(chatID, msgID, text, nil); err != nil {
				// A failed edit (rate limit, deleted message) must never
				// break the switch: log it and keep polling — the final
				// edit still lands. A flood-block refusal is silent: the
				// gate already logged the block once.
				if errors.Is(err, errFloodBlocked) {
					continue
				}
				b.log.Warnf("switch progress edit: %v", err)
				continue
			}
			lastText = text
		}
	}
}

// runSwitchPlain is the pre-progress-UI switch path, kept as the fallback
// when the progress message itself cannot be sent.
func (b *Bot) runSwitchPlain(chatID int64, s *engine.Session, target engine.MediaTarget) {
	if err := s.SwitchMedia(target.URL); err != nil {
		b.log.Warnf("switch media %s: %v", s.ID, err)
		reason := media.FriendlyUserMessage(err)
		text := "🔴 <b>Switch failed</b>\n\n" + esc(reason) +
			"\n\nThe session kept streaming the previous track; retry with 🔀 Switch media."
		b.sendText(chatID, text, sessionCardKB(s.Snapshot()))
		return
	}
	st := s.Snapshot()
	b.sendText(chatID, sessionCardText(st), sessionCardKB(st))
}

// finishSwitchProgress edits the progress message into its final state
// once SwitchMedia returns.
func (b *Bot) finishSwitchProgress(chatID int64, msgID int, s *engine.Session, target engine.MediaTarget, switchErr error) {
	st := s.Snapshot()
	if engine.IsTerminalState(st.State) {
		_ = b.api.Edit(chatID, msgID, "⏹️ جلسه به پایان رسید.", nil)
		return
	}
	if switchErr != nil {
		b.log.Warnf("switch media %s: %v", s.ID, switchErr)
		reason := media.FriendlyUserMessage(switchErr)
		text := "🔴 <b>تعویض ناموفق بود</b>\n\n" + esc(reason) +
			"\n\nپخش قبلی ادامه دارد؛ با 🔀 Switch media دوباره تلاش کنید."
		_ = b.api.Edit(chatID, msgID, text, sessionCardKB(st))
		return
	}
	if st.MediaURL != target.URL {
		// The switch returned success but the session is already pointing
		// at a different URL: a newer switch superseded this one. Do not
		// claim "now playing" for the old URL.
		_ = b.api.Edit(chatID, msgID, "🔀 این تعویض با لینک جدیدتر جایگزین شد.", nil)
		return
	}
	title := st.Title
	if title == "" {
		title = truncate(target.URL, 90)
	}
	text := "✅ <b>تعویض شد — الان در حال پخش است:</b>\n🎞 " + esc(truncate(title, 80))
	_ = b.api.Edit(chatID, msgID, text, sessionCardKB(st))
}
