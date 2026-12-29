// Package bot implements the Telegram layer: a live dashboard with inline
// keyboards, a guided new-stream flow, and per-session control cards.
package bot

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"

	"github.com/Opselon/TeleMeetBot/internal/config"
	"github.com/Opselon/TeleMeetBot/internal/engine"
	"github.com/Opselon/TeleMeetBot/internal/googleauth"
	"github.com/Opselon/TeleMeetBot/internal/health"
	"github.com/Opselon/TeleMeetBot/internal/media"
	"github.com/Opselon/TeleMeetBot/internal/netcap"
	"github.com/Opselon/TeleMeetBot/internal/store"
	"github.com/Opselon/TeleMeetBot/internal/userstate"
)

// Logger is the logging surface of the bot layer.
type Logger interface {
	Debugf(format string, args ...interface{})
	Infof(format string, args ...interface{})
	Warnf(format string, args ...interface{})
	Errorf(format string, args ...interface{})
}

type noopLogger struct{}

func (noopLogger) Debugf(string, ...interface{}) {}
func (noopLogger) Infof(string, ...interface{})  {}
func (noopLogger) Warnf(string, ...interface{})  {}
func (noopLogger) Errorf(string, ...interface{}) {}

// cardRef points at a dashboard message that mirrors a session.
type cardRef struct {
	chat int64
	msg  int
	text string
	// state is the session state the card last rendered; a state change
	// bypasses the edit-interval floor so transitions show promptly.
	state    string
	fixedAt  time.Time
	lastEdit time.Time
	errs     int
	view     string
	viewAt   time.Time
}

// Engine is the engine surface the bot needs (Manager implements it; tests fake it).
type Engine interface {
	Start(ctx context.Context, req engine.StartRequest) (*engine.Session, error)
	Stop(id engine.SessionID) error
	Get(id engine.SessionID) *engine.Session
	Active() []*engine.Session
	List() []*engine.Session
	Events() <-chan engine.Event
	// MediaManager returns the Download & Stream manager, or nil when the
	// feature is disabled. The bot uses it to register Telegram-ingested
	// files so they follow the same directory, TTL and cleanup as downloads.
	MediaManager() *media.Manager
}

// Meetings is the saved-meetings surface the bot needs (store.MeetingStore
// implements it; tests fake it). A nil meeting store is valid: the /new flow
// simply omits the saved-links picker.
type Meetings interface {
	Save(ctx context.Context, ownerID int64, name, meetURL string) (store.Meeting, error)
	List(ctx context.Context, ownerID int64) ([]store.Meeting, error)
	Get(ctx context.Context, ownerID, id int64) (store.Meeting, error)
	Rename(ctx context.Context, ownerID, id int64, name string) (store.Meeting, error)
	Delete(ctx context.Context, ownerID, id int64) error
}

// Bot is the Telegram front end.
type Bot struct {
	api API
	// editInterval overrides telegramEditInterval (test seam; zero means
	// the production 15s). See editIntervalOrDefault.
	editInterval time.Duration
	cfg          *config.Config
	eng          Engine
	st           *store.Store
	ms           Meetings
	log          Logger
	cfgPath      string

	browserPath string
	browserErr  string
	started     time.Time

	mu           sync.Mutex
	flows        map[int64]*flow
	cards        map[string]*cardRef
	sessionChats map[string]int64
	// dashboardMsg per chat: reused for menu edits (home/sessions/...).
	menus map[int64]int
	// mgr is a test seam: a real media manager the bot uses instead of the
	// engine's when set. Production leaves it nil so mediaMgr() resolves
	// through the engine, keeping one owner for the manager.
	mgr *media.Manager
	// pending holds staged Telegram files per user (audio/video forwarded
	// before a wizard was open). Staged files are leased so the janitor
	// cannot reclaim them while the user decides what to do with them.
	pending map[int64][]*pendingMedia
	// pl is the persistent playlist library. Nil means the feature is
	// unavailable (an old data directory or a store that failed to open);
	// the dashboard then hides the playlist entry point.
	pl Playlists
	// phaseNotified records, per session, the (phase, reason) tuple already
	// announced as a standalone notice. State events fire on every transition;
	// without dedup a fallback that also flips the card would notify twice.
	// The map is cleared when a session ends (handleEvent EventEnded).
	phaseNotified map[string]string
	// set is the persistent per-user settings store (SQLite). Nil means the
	// preferences stay in the legacy JSON state file: the bot falls back to
	// the old accessor methods so an upgrade never loses the feature.
	set Settings
	// gauth manages per-user Google Account profile cookies.
	gauth *googleauth.Manager
	// track is the per-user state tracker feeding the web dashboard. Nil is
	// valid (tests); every update site is guarded.
	track *userstate.Tracker
	// limiter is the per-user token bucket guarding user-initiated updates.
	limiter *rateLimiter
	// updateQueue feeds the bounded worker pool (nil in tests that call
	// handleUpdate directly).
	updateQueue chan tgbotapi.Update
	// gcLast is the last rate-limiter GC time (unix seconds, atomic).
	gcLast atomic.Int64
	// pendingDeliveries holds final-state messages the flood gate refused;
	// they are delivered once the chat's 429 window expires (see
	// enqueuePendingDelivery). Guarded by mu.
	pendingDeliveries []pendingDelivery
	// pendingRetryArmed is true while a flush timer is scheduled.
	pendingRetryArmed bool
	// floodRetryDelay overrides the pending-delivery retry delay (test
	// seam; zero means derive it from the gate's remaining window).
	floodRetryDelay time.Duration
}

// pendingDelivery is one deferred Telegram message: msg == 0 sends a new
// message, otherwise the message is edited in place.
type pendingDelivery struct {
	chat int64
	msg  int
	text string
	kb   *tgbotapi.InlineKeyboardMarkup
}

// Option customizes a Bot after the required dependencies are wired.
type Option func(*Bot)

// WithPlaylists attaches the persistent playlist library.
func WithPlaylists(pl Playlists) Option {
	return func(b *Bot) { b.pl = pl }
}

// WithSettings attaches the persistent per-user settings store.
func WithSettings(st Settings) Option {
	return func(b *Bot) { b.set = st }
}

// WithGoogleAuth attaches the per-user Google Account profile manager.
func WithGoogleAuth(gauth *googleauth.Manager) Option {
	return func(b *Bot) { b.gauth = gauth }
}

// WithUserTracker attaches the per-user state tracker for the web dashboard.
func WithUserTracker(t *userstate.Tracker) Option {
	return func(b *Bot) { b.track = t }
}

// UserStates snapshots every tracked user for the dashboard.
func (b *Bot) UserStates() []userstate.Info {
	if b.track == nil {
		return nil
	}
	return b.track.List()
}

// New wires a Telegram bot. (api can be a fake in tests.)
func New(api API, cfg *config.Config, eng Engine, st *store.Store, ms Meetings, log Logger, cfgPath, browserPath, browserErr string, opts ...Option) *Bot {
	if log == nil {
		log = noopLogger{}
	}
	b := &Bot{
		// Every outgoing call goes through the flood gate (see
		// floodgate.go): a Telegram 429 blocks that chat's sends/edits
		// until retry_after expires instead of hammering into the limit.
		api:          newFloodGate(api, log, nil),
		cfg:          cfg,
		eng:          eng,
		st:           st,
		ms:           ms,
		log:          log,
		cfgPath:      cfgPath,
		browserPath:  browserPath,
		browserErr:   browserErr,
		started:      time.Now(),
		flows:        map[int64]*flow{},
		cards:        map[string]*cardRef{},
		sessionChats: map[string]int64{},
		menus:        map[int64]int{},
		pending:      map[int64][]*pendingMedia{},
		limiter:      newRateLimiter(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	if cfg != nil {
		health.SetResourceDataDir(cfg.Paths.DataDir)
	}
	// Restore the persisted egress override (Settings -> Egress / Proxy) so a
	// proxy chosen in the bot survives restarts: the FIRST session must
	// already launch through it, before anyone touches the menu again. The
	// real engine implements egressSetter; test fakes skip the restore.
	if b.set != nil && b.eng != nil && cfg != nil {
		if es, ok := b.eng.(egressSetter); ok {
			ctx, cancel := context.WithTimeout(context.Background(), settingsOpTimeout)
			proxy, haveProxy, err := b.set.GetSetting(ctx, settingEgressProxy)
			cancel()
			if err == nil && haveProxy {
				meetVia := cfg.Browser.MeetViaProxy
				ctx2, cancel2 := context.WithTimeout(context.Background(), settingsOpTimeout)
				v, haveToggle, err2 := b.set.GetSetting(ctx2, settingEgressMeetViaProxy)
				cancel2()
				if err2 == nil && haveToggle {
					meetVia = v == "1"
				}
				es.SetEgressOverride(proxy, meetVia)
				b.log.Infof("[PIPELINE:bot] restored egress override: proxy=%q meet_via_proxy=%t", proxy, meetVia)
			}
		}
	}
	return b
}

// Run consumes Telegram updates until the context is cancelled.
// ctx is used to keep handling sane on shutdown: in-flight updates finish.
func (b *Bot) Run(ctx context.Context) error {
	if b.cfg != nil {
		health.StartResourceMonitor(ctx, b.cfg.Paths.DataDir)
	}
	updates := b.api.Updates(b.cfg.Telegram.PollTimeoutSeconds)
	b.log.Infof("telegram bot @%s is polling", b.api.BotUsername())

	// Bounded worker pool: Telegram updates are handled by a fixed set of
	// workers instead of an unbounded goroutine per update. A burst of
	// callbacks (or a malicious flood) can no longer multiply goroutines
	// without limit; the queue absorbs spikes, and overflow drops the
	// oldest update with a warning rather than blocking the poll loop
	// (blocking would stall the whole bot, dropping is the honest cost).
	workers := b.cfg.Telegram.UpdateWorkers
	if workers <= 0 {
		workers = 8
	}
	queueSize := workers * 32
	b.updateQueue = make(chan tgbotapi.Update, queueSize)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case upd, ok := <-b.updateQueue:
					if !ok {
						return
					}
					b.handleUpdate(ctx, &upd)
				}
			}
		}()
	}
	defer wg.Wait()

	for {
		select {
		case <-ctx.Done():
			// Close the queue so workers drain what is already accepted and
			// exit; in-flight updates finish (shutdown stays graceful).
			close(b.updateQueue)
			wg.Wait()
			return nil
		case upd, ok := <-updates:
			if !ok {
				return errors.New("telegram update channel closed")
			}
			select {
			case b.updateQueue <- upd:
			default:
				// Queue full: shed the update, never block polling. The
				// Telegram cursor has already advanced, so this update is
				// genuinely dropped — say so in the log.
				b.log.Warnf("[PIPELINE:bot] update queue full (%d), dropping update", queueSize)
			}
		}
	}
}

// RunEvents turns engine lifecycle events into chat notifications.
func (b *Bot) RunEvents(ctx context.Context) {
	// One panic anywhere on this loop would otherwise kill event delivery
	// forever: the operator sees a frozen dashboard and reads it as an app
	// crash. Recover, log with a stack digest, and keep serving.
	defer func() {
		if r := recover(); r != nil {
			b.log.Errorf("[PIPELINE:bot] panic in RunEvents (recovered, loop continues): %v", r)
			go b.RunEvents(ctx)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-b.eng.Events():
			if !ok {
				return
			}
			b.handleEvent(ev)
		}
	}
}

// refreshLoop keeps session cards up to date.
func (b *Bot) refreshLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			// A panic during one refresh tick (a session snapshot taken
			// mid-teardown, a card rendered from stale state) must not kill
			// the loop — the dashboard would freeze forever and the operator
			// reads that as an app crash. Log and carry on with the next tick.
			func() {
				defer func() {
					if r := recover(); r != nil {
						b.log.Errorf("[PIPELINE:bot] panic in refresh tick (recovered, loop continues): %v", r)
					}
				}()
				b.refreshAll()
			}()
		}
	}
}

// refreshAll re-renders active session cards.
func (b *Bot) refreshAll() {
	for _, s := range b.eng.List() {
		st := s.Snapshot()
		b.mu.Lock()
		ref := b.cards[string(st.ID)]
		if ref != nil && ref.view != "" && ref.view != "card" {
			// Subview active (e.g. speed, quality, captions, tools, queue):
			// pause periodic re-rendering so user interaction is not interrupted.
			// Revert to card view after 2 minutes of idle inactivity.
			if time.Since(ref.viewAt) < 2*time.Minute {
				b.mu.Unlock()
				continue
			}
			b.log.Warnf("[PIPELINE:bot] subview %q timed out after inactivity session=%s, reverting to card", ref.view, st.ID)
			ref.view = "card"
		}
		b.mu.Unlock()
		if ref == nil {
			continue
		}
		if engine.IsTerminalState(st.State) {
			// Final card is already sent by handleEvent; stop touching it.
			continue
		}
		text := sessionCardText(st)
		kb := sessionCardKB(st)
		b.refreshCardState(ref, st.ID, text, kb, st.State)
	}
	// Expire stale flows.
	b.expireFlows()
}

// telegramEditInterval is the floor between two edits of the same Telegram
// message. Telegram flood control (HTTP 429 with retry_after of hours) is
// what froze the cards live: the card text changes on every render (elapsed
// clock, CPU, network rates), so the old 1.2s floor still meant an edit on
// every 3s refresh tick, forever. 15s keeps the card live while staying an
// order of magnitude under Telegram's per-message edit limits — and the
// refresh loop only ever edits when the rendered text actually changed, so
// a quiet session costs no edits at all. A session state change bypasses
// the floor (see refreshCardState) so transitions still show promptly;
// state changes are rare and cannot form an edit storm on their own.
const telegramEditInterval = 15 * time.Second

// editIntervalOrDefault is the card edit floor, with the test seam: tests
// set editInterval to a short value instead of waiting out the production
// 15s. A zero field means the production interval.
func (b *Bot) editIntervalOrDefault() time.Duration {
	if b.editInterval > 0 {
		return b.editInterval
	}
	return telegramEditInterval
}

func (b *Bot) refreshCard(ref *cardRef, id engine.SessionID, text string, kb *tgbotapi.InlineKeyboardMarkup) {
	b.refreshCardState(ref, id, text, kb, "")
}

// refreshCardState renders one card edit under the throttle rules: skipped
// when the text is unchanged, deferred while inside the edit-interval
// floor (unless the session state changed since the last render), and
// dropped silently while the chat is in a Telegram 429 window.
func (b *Bot) refreshCardState(ref *cardRef, id engine.SessionID, text string, kb *tgbotapi.InlineKeyboardMarkup, state string) {
	b.mu.Lock()
	if ref.text == text {
		if state != "" {
			ref.state = state
		}
		b.mu.Unlock()
		return
	}
	stateChanged := state != "" && ref.state != "" && state != ref.state
	if !stateChanged && !ref.lastEdit.IsZero() && time.Since(ref.lastEdit) < b.editIntervalOrDefault() {
		// Leave ref.text stale so the next tick retries instead of dropping
		// the update for good.
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	if err := b.api.Edit(ref.chat, ref.msg, text, kb); err != nil {
		// Flood backoff (see floodgate.go): the gate already logged the
		// block once. Drop the edit silently — no error count, no log
		// line — and keep ref.text stale so the next tick retries after
		// the window expires instead of hammering into the limit.
		if errors.Is(err, errFloodBlocked) {
			return
		}
		b.mu.Lock()
		ref.errs++
		errs := ref.errs
		b.mu.Unlock()
		if errs <= 2 {
			b.log.Warnf("[PIPELINE:bot] edit card %s failed (chat=%d msg=%d): %v", id, ref.chat, ref.msg, err)
		}
		// Do not record the text: a transient Telegram failure must not leave
		// the card permanently stale.
		return
	}
	b.mu.Lock()
	ref.text = text
	if state != "" {
		ref.state = state
	}
	ref.errs = 0
	ref.lastEdit = time.Now()
	b.mu.Unlock()
}

// handleEvent reacts to engine events.
func (b *Bot) handleEvent(ev engine.Event) {
	st := engine.Status{ID: ev.Session, State: string(ev.Kind), Detail: ev.Text}
	if s := b.eng.Get(ev.Session); s != nil {
		st = s.Snapshot()
	}
	switch ev.Kind {
	case engine.EventError:
		text := fmt.Sprintf("🔴 <b>Session %s failed</b>\n\n%s", ev.Session, esc(truncate(ev.Text, 350)))
		b.notifySession(ev.Session, text, true)
	case engine.EventEnded:
		if s := b.eng.Get(ev.Session); s != nil {
			acts := s.Snapshot()
			b.notifySession(ev.Session, sessionCardText(acts), false)
			b.st.Update(string(acts.ID), acts.State, acts.Error)
			b.mu.Lock()
			chat := b.sessionChats[string(acts.ID)]
			delete(b.cards, string(acts.ID))
			delete(b.sessionChats, string(acts.ID))
			delete(b.phaseNotified, string(acts.ID))
			b.mu.Unlock()
			b.trackLive(chat, false, string(acts.ID))
			// The session finished cleanly: its durable queue metadata is no
			// longer needed (the history record keeps the final state), so
			// remove it instead of leaving an "interrupted" ghost.
			b.deletePersistedQueue(chat, string(acts.ID))
		} else {
			b.st.Update(string(ev.Session), "ended", "")
		}
	case engine.EventState:
		// A state event that carries a media-phase transition the user must
		// hear about ("download unavailable, streaming via browser") becomes a
		// standalone notice — exactly once per transition, never on every
		// refresh tick.
		if notice := phaseNoticeText(st); notice != "" {
			if b.shouldNotifyPhase(ev.Session, st) {
				b.notifySession(ev.Session, notice, false)
			}
		}
		// The card refresh loop renders the phase line on its own tick; here
		// we only keep the history record in sync.
		if s := b.eng.Get(ev.Session); s != nil {
			acts := s.Snapshot()
			b.st.Update(string(acts.ID), acts.State, "")
			if strings.Contains(ev.Text, "media switched") {
				// A deferred background switch just landed and moved
				// the queue cursor; persist it now (the tap that armed
				// it persisted the pre-switch cursor).
				b.persistQueue(s)
			}
		}
	default:
		// progress events are rendered by the refresh loop
		_ = st
		if s := b.eng.Get(ev.Session); s != nil {
			acts := s.Snapshot()
			b.st.Update(string(acts.ID), acts.State, "")
		}
	}
}

// shouldNotifyPhase reports whether a phase notice is news for this session:
// true the first time a given (phase, reason) appears, false for every repeat
// of the same tuple. A phase that keeps firing the same transition (a stalled
// recover loop, a download that fails repeatedly) is announced once, then left
// to the card; a genuinely new transition still gets its own message.
func (b *Bot) shouldNotifyPhase(id engine.SessionID, st engine.Status) bool {
	key := st.Phase + "\x00" + st.PhaseUserReason
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.phaseNotified == nil {
		b.phaseNotified = map[string]string{}
	}
	if prev, ok := b.phaseNotified[string(id)]; ok && prev == key {
		return false
	}
	b.phaseNotified[string(id)] = key
	return true
}

// notifySession sends (or edits) a card on the owner chat.
func (b *Bot) notifySession(id engine.SessionID, text string, final bool) {
	b.mu.Lock()
	chat := b.sessionChats[string(id)]
	ref := b.cards[string(id)]
	b.mu.Unlock()
	if final {
		if ref != nil {
			kb := sessionCardKB(engine.Status{ID: id, State: "error"})
			if err := b.api.Edit(ref.chat, ref.msg, text, kb); err != nil {
				if errors.Is(err, errFloodBlocked) {
					// The final state must still render once the 429
					// window expires — queue it instead of dropping it.
					b.enqueuePendingDelivery(pendingDelivery{chat: ref.chat, msg: ref.msg, text: text, kb: kb})
				}
			}
			return
		}
	}
	if chat == 0 {
		return
	}
	_, err := b.api.Send(chat, text, nil)
	if err != nil {
		if errors.Is(err, errFloodBlocked) {
			// Flood backoff: deliver after the window instead of losing
			// the notice (for EventEnded this message IS the final card).
			b.enqueuePendingDelivery(pendingDelivery{chat: chat, text: text})
			return
		}
		b.log.Warnf("notify session %s: %v", id, err)
	}
}

// enqueuePendingDelivery defers a flood-blocked message until the chat's
// 429 window expires. A newer delivery for the same message replaces the
// queued one (only the latest final state matters). Delivery is retried
// by a timer armed for the gate's remaining window; while blocked the
// gate refuses locally, so the retry costs no Telegram traffic.
func (b *Bot) enqueuePendingDelivery(d pendingDelivery) {
	b.mu.Lock()
	replaced := false
	for i := range b.pendingDeliveries {
		if b.pendingDeliveries[i].chat == d.chat && b.pendingDeliveries[i].msg == d.msg && d.msg != 0 {
			b.pendingDeliveries[i] = d
			replaced = true
			break
		}
	}
	if !replaced {
		b.pendingDeliveries = append(b.pendingDeliveries, d)
	}
	armed := b.pendingRetryArmed
	b.pendingRetryArmed = true
	b.mu.Unlock()
	if !armed {
		time.AfterFunc(b.pendingRetryDelay(d.chat), b.flushPendingDeliveries)
	}
}

// pendingRetryDelay is how long to wait before retrying deferred
// deliveries: the gate's remaining 429 window for the chat (plus a small
// margin), capped so a multi-hour window still re-checks periodically.
func (b *Bot) pendingRetryDelay(chat int64) time.Duration {
	if b.floodRetryDelay > 0 {
		return b.floodRetryDelay
	}
	delay := 15 * time.Second
	if gate, ok := b.api.(*floodGate); ok {
		if remaining := gate.remaining(chat); remaining > 0 {
			delay = remaining + time.Second
		}
	}
	if delay > time.Minute {
		delay = time.Minute
	}
	return delay
}

// flushPendingDeliveries attempts every deferred delivery once. Ones the
// gate still refuses are re-queued and the timer re-arms; other failures
// are dropped with one log line (a deleted message must not retry forever).
func (b *Bot) flushPendingDeliveries() {
	b.mu.Lock()
	pending := b.pendingDeliveries
	b.pendingDeliveries = nil
	b.pendingRetryArmed = false
	b.mu.Unlock()
	for _, d := range pending {
		var err error
		if d.msg != 0 {
			err = b.api.Edit(d.chat, d.msg, d.text, d.kb)
		} else {
			_, err = b.api.Send(d.chat, d.text, d.kb)
		}
		if err == nil {
			continue
		}
		if errors.Is(err, errFloodBlocked) {
			b.enqueuePendingDelivery(d)
			continue
		}
		b.log.Warnf("[PIPELINE:bot] deferred delivery to chat %d dropped: %v", d.chat, err)
	}
}

// Snapshot returns a health snapshot for the web endpoint.
func (b *Bot) Snapshot() health.Snapshot {
	active := len(b.eng.Active())
	dataDir := b.cfg.Paths.DataDir
	freeGB, totalGB := health.DiskUsage(dataDir)
	snap := health.Snapshot{
		Version:     config.Version,
		GoVersion:   runtime.Version(),
		Uptime:      time.Since(b.started),
		StartedAt:   b.started,
		ActiveCount: active,
		MaxSessions: b.cfg.Limits.MaxSessions,
		BrowserPath: b.browserPath,
		ConfigPath:  b.cfgPath,
		DataDir:     dataDir,
		DiskFreeGB:  freeGB,
		DiskTotalGB: totalGB,
	}
	// The network capability view is advisory diagnostics: it never gates
	// anything, and an engine that cannot provide it (a test fake) simply
	// reports nothing rather than failing the health surface.
	type networkSummarizer interface{ NetworkSummary() netcap.Summary }
	if ns, ok := b.eng.(networkSummarizer); ok {
		snap.Network = ns.NetworkSummary()
	}
	return snap
}

// queueOwnerChat returns the chat a session belongs to (private chats share
// the user id). It prefers the live binding, then the history record.
func (b *Bot) queueOwnerChat(id engine.SessionID) int64 {
	b.mu.Lock()
	chat := b.sessionChats[string(id)]
	b.mu.Unlock()
	if chat != 0 {
		return chat
	}
	if rec := b.st.GetRecord(string(id)); rec != nil {
		return rec.ChatID
	}
	return 0
}

// deletePersistedQueue removes a finished session's durable queue metadata.
// The owner chat is resolved best-effort so cleanup still works after the
// in-memory binding is gone.
func (b *Bot) deletePersistedQueue(chat int64, sessionID string) {
	if b.set == nil {
		return
	}
	if chat == 0 {
		chat = b.queueOwnerChat(engine.SessionID(sessionID))
	}
	if chat == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), settingsOpTimeout)
	defer cancel()
	if err := b.set.DeleteSessionQueue(ctx, chat, sessionID); err != nil {
		b.log.Warnf("[PIPELINE:queue] delete persisted queue %s: %v", sessionID, err)
	}
}

// BrowserProbe returns the visible browser name for cards (or error text).
func (b *Bot) BrowserProbe() (string, string) { return b.browserPath, b.browserErr }

// RefreshLoop keeps session cards live (wired by main).
func (b *Bot) RefreshLoop(ctx context.Context) { b.refreshLoop(ctx, 3*time.Second) }

// Broadcast sends a message to every admin chat (private chats share the user id).
func (b *Bot) Broadcast(text string) {
	for _, id := range b.cfg.AdminIDs() {
		if _, err := b.api.Send(id, text, nil); err != nil && !errors.Is(err, errFloodBlocked) {
			// Flood backoff: the gate already logged the block once.
			b.log.Warnf("broadcast to %d: %v", id, err)
		}
	}
}

// handleUpdate dispatches a Telegram update.
func (b *Bot) handleUpdate(ctx context.Context, upd *tgbotapi.Update) {
	defer func() {
		if r := recover(); r != nil {
			b.log.Errorf("[PIPELINE:bot] panic handling update (recovered): %v", r)
		}
	}()
	// Per-user rate limit on user-initiated updates. System-originated
	// updates (no From) pass through. Exceeding the bucket drops the update
	// with a throttled warning — never an error to the sender, since the
	// next successful action retries whatever they were doing.
	var userID int64
	switch {
	case upd.Message != nil && upd.Message.From != nil:
		userID = upd.Message.From.ID
	case upd.CallbackQuery != nil && upd.CallbackQuery.From != nil:
		userID = upd.CallbackQuery.From.ID
	}
	now := time.Now()
	if !b.limiter.allow(userID, now) {
		if b.limiter.shouldNotice(userID, now) {
			b.log.Warnf("[PIPELINE:bot] rate limit: user %d is sending too fast, dropping updates", userID)
		}
		return
	}
	// Keep the bucket map bounded (once an hour is plenty).
	lastGC := b.gcLast.Load()
	if now.Unix()-lastGC > 3600 && b.gcLast.CompareAndSwap(lastGC, now.Unix()) {
		b.limiter.gc(now, 2*time.Hour)
	}
	switch {
	case upd.Message != nil && upd.Message.Chat != nil:
		b.handleMessage(upd.Message)
	case upd.CallbackQuery != nil:
		b.handleCallback(ctx, upd.CallbackQuery)
	default:
	}
}

// fromID extracts the acting user id from a message.
func (b *Bot) fromID(m *tgbotapi.Message) int64 {
	if m.From != nil {
		return m.From.ID
	}
	return 0
}
