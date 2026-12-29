package bot

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/Opselon/TeleMeetBot/internal/engine"
)

// Flood-gate tests.
//
// Live regression: Telegram answered with HTTP 429 "Too Many Requests:
// retry after ~18400s" (2026-12-04) and "retry after 3648" (prod Geneva,
// 2026-12-29, session s-3c0e5e3d) — the bot went mute for hours while the
// session itself stayed healthy. The gate must stop all outgoing traffic to
// the blocked chat until retry_after expires, and never retry into the limit.

// scriptedAPI is a minimal API fake whose Send/Edit return a scripted error
// (nil = success) and record every call that reaches it.
type scriptedAPI struct {
	mu       sync.Mutex
	sends    []int64
	edits    []int64
	sendErr  error
	editErr  error
	failOnce map[string]int // "send"/"edit" -> remaining failures
}

func (s *scriptedAPI) Send(chatID int64, text string, kb *tgbotapi.InlineKeyboardMarkup) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sends = append(s.sends, chatID)
	if s.failOnce != nil {
		// One-shot failure: the scripted error fires N times, then Send
		// succeeds (models a 429 that clears once its window expires).
		if s.failOnce["send"] > 0 {
			s.failOnce["send"]--
			return 0, s.sendErr
		}
		return 1, nil
	}
	// Persistent error (used by the card-layer test, where every edit is refused).
	return 1, s.sendErr
}

func (s *scriptedAPI) Edit(chatID int64, messageID int, text string, kb *tgbotapi.InlineKeyboardMarkup) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.edits = append(s.edits, chatID)
	if s.failOnce != nil {
		if s.failOnce["edit"] > 0 {
			s.failOnce["edit"]--
			return s.editErr
		}
		return nil
	}
	return s.editErr
}

func (s *scriptedAPI) AnswerCallback(id, text string) error { return nil }
func (s *scriptedAPI) BotUsername() string                  { return "testbot" }
func (s *scriptedAPI) Updates(timeoutSeconds int) tgbotapi.UpdatesChannel {
	return nil
}
func (s *scriptedAPI) File(fileID string) (*tgbotapi.File, error) { return nil, nil }
func (s *scriptedAPI) FileDirectURL(filePath string) string       { return "" }

func (s *scriptedAPI) counts() (sends, edits int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sends), len(s.edits)
}

// captureLogger records Warnf/Errorf lines for assertions.
type captureLogger struct {
	mu    sync.Mutex
	warns []string
	errs  []string
}

func (l *captureLogger) Debugf(format string, args ...interface{}) {}
func (l *captureLogger) Infof(format string, args ...interface{})  {}
func (l *captureLogger) Warnf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, fmt.Sprintf(format, args...))
}
func (l *captureLogger) Errorf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, fmt.Sprintf(format, args...))
}

func (l *captureLogger) warnCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.warns)
}

func typed429(retryAfter int) error {
	return &tgbotapi.Error{
		Code:    429,
		Message: fmt.Sprintf("Too Many Requests: retry after %d", retryAfter),
		ResponseParameters: tgbotapi.ResponseParameters{
			RetryAfter: retryAfter,
		},
	}
}

func TestFloodGateBlocksChatAfter429(t *testing.T) {
	inner := &scriptedAPI{failOnce: map[string]int{"edit": 1}, editErr: typed429(120)}
	log := &captureLogger{}
	now := time.Now()
	gate := newFloodGate(inner, log, func() time.Time { return now })

	// First Edit hits Telegram and comes back 429.
	if err := gate.Edit(7, 100, "v1", nil); err == nil {
		t.Fatal("first edit: err = nil, want the 429")
	} else {
		var tgErr *tgbotapi.Error
		if !errors.As(err, &tgErr) || tgErr.Code != 429 {
			t.Fatalf("first edit: err = %v, want a typed 429", err)
		}
	}
	if _, edits := inner.counts(); edits != 1 {
		t.Fatalf("inner edits = %d, want 1", edits)
	}
	if got := log.warnCount(); got != 1 {
		t.Fatalf("block logged %d times, want exactly 1", got)
	}

	// While blocked, Sends and Edits to the same chat are refused locally:
	// no HTTP, no extra log lines.
	for i := 0; i < 3; i++ {
		if _, err := gate.Send(7, "hi", nil); !errors.Is(err, errFloodBlocked) {
			t.Fatalf("blocked send %d: err = %v, want errFloodBlocked", i, err)
		}
		if err := gate.Edit(7, 100, "v2", nil); !errors.Is(err, errFloodBlocked) {
			t.Fatalf("blocked edit %d: err = %v, want errFloodBlocked", i, err)
		}
	}
	if sends, edits := inner.counts(); sends != 0 || edits != 1 {
		t.Fatalf("inner calls while blocked: sends=%d edits=%d, want 0/1", sends, edits)
	}
	if got := log.warnCount(); got != 1 {
		t.Fatalf("block logged %d times after blocked calls, want still 1", got)
	}

	// Another chat is unaffected.
	if _, err := gate.Send(8, "hi", nil); err != nil {
		t.Fatalf("other chat send: err = %v, want nil", err)
	}

	// 119s in, still blocked; 121s in, the window has expired.
	now = now.Add(119 * time.Second)
	if _, err := gate.Send(7, "hi", nil); !errors.Is(err, errFloodBlocked) {
		t.Fatalf("at 119s: err = %v, want errFloodBlocked", err)
	}
	now = now.Add(2 * time.Second)
	if _, err := gate.Send(7, "hi", nil); err != nil {
		t.Fatalf("at 121s: err = %v, want nil (window expired)", err)
	}
}

func TestFloodGateParsesRetryAfterFromMessage(t *testing.T) {
	// The live 429 arrived as a plain message, not a typed error: the gate
	// must parse "retry after N" from the text.
	inner := &scriptedAPI{failOnce: map[string]int{"send": 1}, sendErr: errors.New("Too Many Requests: retry after 18483")}
	log := &captureLogger{}
	now := time.Now()
	gate := newFloodGate(inner, log, func() time.Time { return now })

	if _, err := gate.Send(7, "hi", nil); err == nil {
		t.Fatal("first send: want the 429 error")
	}
	now = now.Add(18482 * time.Second)
	if _, err := gate.Send(7, "hi", nil); !errors.Is(err, errFloodBlocked) {
		t.Fatalf("at 18482s: err = %v, want errFloodBlocked", err)
	}
	now = now.Add(2 * time.Second)
	if _, err := gate.Send(7, "hi", nil); err != nil {
		t.Fatalf("at 18484s: err = %v, want nil (window expired)", err)
	}
}

func TestFloodGateIgnoresNon429(t *testing.T) {
	inner := &scriptedAPI{failOnce: map[string]int{"send": 1}, sendErr: errors.New("Bad Request: message text is empty")}
	log := &captureLogger{}
	gate := newFloodGate(inner, log, nil)

	if _, err := gate.Send(7, "hi", nil); err == nil {
		t.Fatal("first send: want the 400 error")
	}
	// No block: the next call reaches Telegram again.
	if _, err := gate.Send(7, "hi", nil); err != nil {
		t.Fatalf("second send: err = %v, want nil (no block on non-429)", err)
	}
	if got := log.warnCount(); got != 0 {
		t.Fatalf("non-429 logged %d block notices, want 0", got)
	}
}

func TestFloodGateTyped429WithoutWaitBacksOffAMinute(t *testing.T) {
	inner := &scriptedAPI{failOnce: map[string]int{"send": 1}, sendErr: &tgbotapi.Error{Code: 429, Message: "Too Many Requests"}}
	now := time.Now()
	gate := newFloodGate(inner, nil, func() time.Time { return now })

	if _, err := gate.Send(7, "hi", nil); err == nil {
		t.Fatal("first send: want the 429 error")
	}
	now = now.Add(59 * time.Second)
	if _, err := gate.Send(7, "hi", nil); !errors.Is(err, errFloodBlocked) {
		t.Fatalf("at 59s: err = %v, want errFloodBlocked", err)
	}
	now = now.Add(2 * time.Second)
	if _, err := gate.Send(7, "hi", nil); err != nil {
		t.Fatalf("at 61s: err = %v, want nil (minute backoff expired)", err)
	}
}

// TestRefreshCardDropsFloodBlockedSilently pins the card layer's half of the
// backoff: a flood refusal is not an error — no error count, no log line —
// and the text stays unrecorded so the next tick retries after the window.
func TestRefreshCardDropsFloodBlockedSilently(t *testing.T) {
	inner := &scriptedAPI{editErr: errFloodBlocked}
	log := &captureLogger{}
	b := &Bot{
		api:          inner,
		log:          log,
		cards:        map[string]*cardRef{},
		flows:        map[int64]*flow{},
		menus:        map[int64]int{},
		editInterval: time.Millisecond,
	}
	ref := &cardRef{chat: 7, msg: 100, text: "initial"}
	b.cards["s-1"] = ref

	b.refreshCard(ref, engine.SessionID("s-1"), "new text", nil)
	b.refreshCard(ref, engine.SessionID("s-1"), "new text", nil)

	if ref.text != "initial" {
		t.Fatalf("card text recorded despite flood refusal: %q", ref.text)
	}
	if ref.errs != 0 {
		t.Fatalf("errs = %d, want 0 (a flood refusal is not an error)", ref.errs)
	}
	if got := log.warnCount(); got != 0 {
		t.Fatalf("flood refusal logged %d warnings, want 0", got)
	}
	if _, edits := inner.counts(); edits != 2 {
		t.Fatalf("edits attempted = %d, want 2 (the card keeps retrying, cheaply, after the window)", edits)
	}
}

// TestCardEditIntervalIs15Seconds pins the production throttle number: at
// most one edit per 15s per message. The live freeze came from a 3s edit
// cadence sustained for hours.
func TestCardEditIntervalIs15Seconds(t *testing.T) {
	if telegramEditInterval != 15*time.Second {
		t.Fatalf("telegramEditInterval = %v, want 15s", telegramEditInterval)
	}
	b := &Bot{}
	if got := b.editIntervalOrDefault(); got != 15*time.Second {
		t.Fatalf("default edit interval = %v, want 15s", got)
	}
	b.editInterval = 500 * time.Millisecond
	if got := b.editIntervalOrDefault(); got != 500*time.Millisecond {
		t.Fatalf("override edit interval = %v, want 500ms", got)
	}
}

// TestSessionCardElapsedIsCoarse pins that the ticking clock alone cannot
// change the rendered card: elapsed is quantized to the edit interval, so a
// session at 37s and a session at 44s render the same "30s" line.
func TestSessionCardElapsedIsCoarse(t *testing.T) {
	elapsedLine := func(card string) string {
		for _, line := range strings.Split(card, "\n") {
			if strings.HasPrefix(line, "⏳ Elapsed:") {
				return line
			}
		}
		t.Fatal("card has no Elapsed line")
		return ""
	}

	st37 := engine.Status{ID: "s-1", State: "starting", Created: time.Now().Add(-37 * time.Second)}
	st44 := engine.Status{ID: "s-1", State: "starting", Created: time.Now().Add(-44 * time.Second)}
	if got := elapsedLine(sessionCardText(st37)); got != "⏳ Elapsed: 30s" {
		t.Fatalf("37s elapsed renders %q, want \"⏳ Elapsed: 30s\"", got)
	}
	if a, b := elapsedLine(sessionCardText(st37)), elapsedLine(sessionCardText(st44)); a != b {
		t.Fatalf("elapsed lines differ across 7s: %q vs %q (clock tick must not change the card)", a, b)
	}

	st7 := engine.Status{ID: "s-1", State: "starting", Created: time.Now().Add(-7 * time.Second)}
	if got := elapsedLine(sessionCardText(st7)); got != "⏳ Elapsed: 0s" {
		t.Fatalf("7s elapsed renders %q, want \"⏳ Elapsed: 0s\"", got)
	}
}

// TestRefreshCardStateChangeBypassesEditFloor pins the promptness half of
// the throttle: routine re-renders wait out the 15s floor, but a session
// state transition renders immediately (state changes are rare and cannot
// form an edit storm on their own).
func TestRefreshCardStateChangeBypassesEditFloor(t *testing.T) {
	api := &fakeAPI{}
	b := &Bot{
		api:   api,
		log:   noopLogger{},
		cards: map[string]*cardRef{},
		flows: map[int64]*flow{},
		menus: map[int64]int{},
		// editInterval zero = production 15s floor.
	}
	ref := &cardRef{chat: 7, msg: 100, text: "starting card", state: "starting", lastEdit: time.Now()}
	b.cards["s-1"] = ref

	// Same state inside the floor: deferred.
	b.refreshCardState(ref, engine.SessionID("s-1"), "starting card v2", nil, "starting")
	if got := len(api.edits); got != 0 {
		t.Fatalf("same-state edit inside floor: %d edits, want 0", got)
	}

	// State transition inside the floor: rendered now.
	b.refreshCardState(ref, engine.SessionID("s-1"), "joining card", nil, "joining")
	if got := len(api.edits); got != 1 {
		t.Fatalf("state-change edit: %d edits, want 1 (prompt transition)", got)
	}
	if ref.state != "joining" || ref.text != "joining card" {
		t.Fatalf("card after transition: state=%q text=%q", ref.state, ref.text)
	}
}

// TestNotifySessionFinalDeliveredAfterFloodWindow pins that the final
// state is not lost to a 429: a flood-refused final edit is queued and
// delivered once the window expires, instead of the card freezing at its
// last live state forever (the 2026-12-29 s-3c0e5e3d freeze).
func TestNotifySessionFinalDeliveredAfterFloodWindow(t *testing.T) {
	inner := &scriptedAPI{editErr: errFloodBlocked}
	b := &Bot{
		api:             inner,
		log:             noopLogger{},
		cards:           map[string]*cardRef{},
		sessionChats:    map[string]int64{"s-9": 7},
		flows:           map[int64]*flow{},
		menus:           map[int64]int{},
		floodRetryDelay: 10 * time.Millisecond,
	}
	b.cards["s-9"] = &cardRef{chat: 7, msg: 100, text: "live card"}

	b.notifySession(engine.SessionID("s-9"), "final card", true)

	b.mu.Lock()
	queued := len(b.pendingDeliveries)
	b.mu.Unlock()
	if queued != 1 {
		t.Fatalf("pending deliveries = %d, want 1 (final state queued, not dropped)", queued)
	}

	// The 429 window expires: Telegram accepts edits again.
	inner.mu.Lock()
	inner.editErr = nil
	inner.mu.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for {
		_, edits := inner.counts()
		b.mu.Lock()
		remaining := len(b.pendingDeliveries)
		b.mu.Unlock()
		if edits >= 2 && remaining == 0 {
			break // first refused attempt + delivered retry, queue drained
		}
		if time.Now().After(deadline) {
			t.Fatalf("final state never delivered: edits=%d pending=%d", edits, remaining)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestNotifySessionFinalQueuedOnFirst429 is the Codex P2 regression: when
// the terminal card edit itself is the call that first receives Telegram's
// 429, the gate must surface it as flood-blocked so notifySession queues
// the final state instead of dropping it and leaving the card stale.
func TestNotifySessionFinalQueuedOnFirst429(t *testing.T) {
	inner := &scriptedAPI{failOnce: map[string]int{"edit": 1}, editErr: typed429(1)}
	b := &Bot{
		api:             newFloodGate(inner, noopLogger{}, time.Now),
		log:             noopLogger{},
		cards:           map[string]*cardRef{},
		sessionChats:    map[string]int64{"s-10": 7},
		flows:           map[int64]*flow{},
		menus:           map[int64]int{},
		floodRetryDelay: 1100 * time.Millisecond,
	}
	b.cards["s-10"] = &cardRef{chat: 7, msg: 100, text: "live card"}

	b.notifySession(engine.SessionID("s-10"), "final card", true)

	b.mu.Lock()
	queued := len(b.pendingDeliveries)
	b.mu.Unlock()
	if queued != 1 {
		t.Fatalf("pending deliveries = %d, want 1 (first-429 final state queued, not dropped)", queued)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		_, edits := inner.counts()
		b.mu.Lock()
		remaining := len(b.pendingDeliveries)
		b.mu.Unlock()
		if edits >= 2 && remaining == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("final state never delivered after first 429: edits=%d pending=%d", edits, remaining)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
