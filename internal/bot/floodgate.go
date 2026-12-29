package bot

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// Telegram flood backoff.
//
// Live evidence: Telegram answered the bot with HTTP 429 "Too Many
// Requests: retry after ~18400s" (~5 hours, 2026-12-04) and again
// "retry after 3648" (prod Geneva, 2026-12-29, session s-3c0e5e3d — the
// card froze at "Launching Chromium" while the session ran and timed out
// unseen). The session itself was healthy — only the outgoing Telegram
// path was dead. The cause was edit volume: the session card was edited
// on every 3s refresh tick, forever, because its text (elapsed clock, CPU,
// network rates) changes on every render. Over hours of sessions that
// trips Telegram's flood control, and the penalty tier is hours long.
//
// This wrapper sits between the bot and the Telegram API and enforces the
// backoff Telegram demands: when any call to a chat answers 429 with a
// retry_after, every further Send/Edit to that chat is refused locally (no
// HTTP request is made) until the window expires. Retrying into the limit
// only extends the penalty, so the gate never retries. One log line marks
// the block; while blocked the gate stays quiet.
//
// The gate is installed in New(), so every outgoing path (card refresh,
// phase notices, broadcasts, menus, session-control replies — all of them
// go through the single API interface) goes through it. The
// per-chat granularity matters: a flood block on one chat must not silence
// another chat.

// errFloodBlocked is returned by the flood gate when a chat is inside a
// Telegram 429 retry_after window. It is a local refusal, not a Telegram
// error: callers must drop the message quietly (no log line, no retry)
// instead of treating it as a failed Telegram call.
var errFloodBlocked = errors.New("telegram flood backoff active for this chat")

// retryAfterPattern extracts the wait from a 429 message
// ("Too Many Requests: retry after 18690"). The typed error's
// ResponseParameters.RetryAfter is preferred; this is the fallback for
// errors that arrive untyped (wrapped, or via the local Bot API server).
var retryAfterPattern = regexp.MustCompile(`(?i)retry after (\d+)`)

// floodGate wraps an API and enforces per-chat 429 backoff.
type floodGate struct {
	inner API
	log   Logger
	now   func() time.Time

	mu           sync.Mutex
	blockedUntil map[int64]time.Time
}

// newFloodGate wraps inner with 429 backoff. A nil log silences the gate's
// one block notice; a nil clock uses time.Now (tests pass a fake clock).
func newFloodGate(inner API, log Logger, now func() time.Time) *floodGate {
	if log == nil {
		log = noopLogger{}
	}
	if now == nil {
		now = time.Now
	}
	return &floodGate{
		inner:        inner,
		log:          log,
		now:          now,
		blockedUntil: map[int64]time.Time{},
	}
}

// blocked reports whether chatID is inside a 429 window. An expired window
// is forgotten on sight.
func (g *floodGate) blocked(chatID int64) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	until, ok := g.blockedUntil[chatID]
	if !ok {
		return false
	}
	if !g.now().Before(until) {
		delete(g.blockedUntil, chatID)
		return false
	}
	return true
}

// remaining reports how long chatID stays blocked (0 when not blocked).
// The bot uses it to schedule the deferred final-state delivery for when
// the window expires instead of polling into the limit.
func (g *floodGate) remaining(chatID int64) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	until, ok := g.blockedUntil[chatID]
	if !ok {
		return 0
	}
	if d := until.Sub(g.now()); d > 0 {
		return d
	}
	delete(g.blockedUntil, chatID)
	return 0
}

// Send posts a message unless the chat is blocked.
func (g *floodGate) Send(chatID int64, text string, kb *tgbotapi.InlineKeyboardMarkup) (int, error) {
	if g.blocked(chatID) {
		return 0, errFloodBlocked
	}
	id, err := g.inner.Send(chatID, text, kb)
	if err != nil && g.note429(chatID, err) {
		// The call that first receives Telegram's 429 is queueable too:
		// callers key deferred delivery off errFloodBlocked, so wrap the
		// original error instead of returning it bare (a terminal card
		// edit that itself trips the limit must still be queued).
		return id, fmt.Errorf("%w: %w", errFloodBlocked, err)
	}
	return id, err
}

// Edit replaces a message unless the chat is blocked.
func (g *floodGate) Edit(chatID int64, messageID int, text string, kb *tgbotapi.InlineKeyboardMarkup) error {
	if g.blocked(chatID) {
		return errFloodBlocked
	}
	err := g.inner.Edit(chatID, messageID, text, kb)
	if err != nil && g.note429(chatID, err) {
		return fmt.Errorf("%w: %w", errFloodBlocked, err)
	}
	return err
}

// AnswerCallback acknowledges a button press. It carries no chat id, so it
// cannot be gated per chat; button presses are already user-rate-limited
// and are not the flood source.
func (g *floodGate) AnswerCallback(id, text string) error {
	return g.inner.AnswerCallback(id, text)
}

// BotUsername passes through.
func (g *floodGate) BotUsername() string { return g.inner.BotUsername() }

// Updates passes through (long polling is inbound, not an outgoing send).
func (g *floodGate) Updates(timeoutSeconds int) tgbotapi.UpdatesChannel {
	return g.inner.Updates(timeoutSeconds)
}

// File passes through.
func (g *floodGate) File(fileID string) (*tgbotapi.File, error) {
	return g.inner.File(fileID)
}

// FileDirectURL passes through.
func (g *floodGate) FileDirectURL(filePath string) string {
	return g.inner.FileDirectURL(filePath)
}

// note429 records a 429 for a chat: every further send/edit to that chat is
// refused locally until retry_after expires. Logged once per block — the
// gate stays quiet while blocked, so a blocked chat cannot turn the gate
// into a log flood. An already-blocked chat only ever extends its window,
// never shortens it.
func (g *floodGate) note429(chatID int64, err error) bool {
	secs, ok := retryAfterSeconds(err)
	if !ok {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	until := g.now().Add(time.Duration(secs) * time.Second)
	if prev, blocked := g.blockedUntil[chatID]; blocked && g.now().Before(prev) {
		if until.After(prev) {
			g.blockedUntil[chatID] = until
		}
		return true
	}
	g.blockedUntil[chatID] = until
	g.log.Warnf("[PIPELINE:bot] telegram flood control: chat %d blocked for %ds (429 retry_after); outgoing messages paused until the window expires", chatID, secs)
	return true
}

// retryAfterSeconds extracts the wait from a Telegram 429 error. The typed
// error (go-telegram-bot-api returns *Error) carries ResponseParameters.
// RetryAfter; the message fallback covers untyped/wrapped errors. A typed
// 429 with no parseable wait still backs off a minute rather than hammering.
func retryAfterSeconds(err error) (int, bool) {
	var tgErr tgbotapi.Error
	if errors.As(err, &tgErr) && tgErr.Code == 429 {
		if tgErr.RetryAfter > 0 {
			return tgErr.RetryAfter, true
		}
		if secs, ok := parseRetryAfter(tgErr.Message); ok {
			return secs, true
		}
		return 60, true
	}
	var tgErrPtr *tgbotapi.Error
	if errors.As(err, &tgErrPtr) && tgErrPtr != nil && tgErrPtr.Code == 429 {
		if tgErrPtr.RetryAfter > 0 {
			return tgErrPtr.RetryAfter, true
		}
		if secs, ok := parseRetryAfter(tgErrPtr.Message); ok {
			return secs, true
		}
		return 60, true
	}
	// Untyped error: only treat it as a flood when the message says so.
	msg := err.Error()
	if secs, ok := parseRetryAfter(msg); ok && isTooManyRequests(msg) {
		return secs, true
	}
	return 0, false
}

// isTooManyRequests reports whether a message is a Telegram flood error.
func isTooManyRequests(msg string) bool {
	return strings.Contains(strings.ToLower(msg), "too many requests")
}

// parseRetryAfter extracts the seconds from "retry after N".
func parseRetryAfter(msg string) (int, bool) {
	m := retryAfterPattern.FindStringSubmatch(msg)
	if m == nil {
		return 0, false
	}
	secs, err := strconv.Atoi(m[1])
	if err != nil || secs <= 0 {
		return 0, false
	}
	return secs, true
}
