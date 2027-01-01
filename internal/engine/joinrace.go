package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-rod/rod"
)

// Parallel join race.
//
// Google's guest acceptance is per-exit-IP intermittent: live evidence
// (2026-12-29) has the same meeting guest-blocked for 19 re-entry attempts
// through one Psiphon country that had streamed hours earlier, while
// another country — blocked that morning — had walked straight in two days
// before. A single-egress join therefore gambles the whole session on one
// exit IP's current standing with Google.
//
// When meet.join_egresses is configured, the join stage races one Chromium
// per egress instead: own browser, own throwaway profile, own proxy, same
// guest name, muted prejoin. The first candidate to reach stage=meeting
// claims the win atomically; every loser is cancelled and its browser
// closed immediately, so exactly one participant remains. The media tab
// opens only in the winner, after admission (tab capture must live in the
// same browser as the Meet tab, and a media tab in every candidate would
// multiply RAM and duplicate the share); the download leg is unchanged and
// still runs in parallel with the race.
//
// Candidates share ONE join budget: the deadline is at least
// admit_wait_seconds from the race start (so the race never gives up
// while the parallel download leg is still inside its patience — live
// failure s-147e0c79: a 161s download outlived a 2m join budget),
// extended once to admit_wait_seconds past the first host wait any
// candidate observes.
//
// Slot rotation (s-147e0c79): with parallel=2 and four egresses, FR+DE
// held both slots guest-blocked for the whole budget and NL/GB never
// launched. A blocked candidate therefore YIELDS its slot after a few
// re-entry attempts whenever another egress is queued: its browser
// closes, the next egress launches, and the yielded egress rejoins the
// back of the queue for a later round. The race cycles through ALL
// configured egresses, revisiting earlier ones, while budget remains —
// no egress starves unlaunched.
//
// Pool expansion (s-c9eb8959, 2026-12-31): four exits were all
// guest-blocked for rounds before DE finally joined ~5.5m in; Google's
// guest verdict is per exit IP and intermittent, so the pool is now
// ~16 Psiphon country exits. Blocked is an instant per-IP verdict, so
// yield is fast (2 re-entry attempts / 25s blocked): measured candidate
// cycles were ~30-40s at the old 3/45s rule, i.e. 16 exits over 2 slots
// ≈ 4-5m per round; the faster yield brings a full round to ~3m, inside
// the admit patience, with later rounds revisiting earlier exits.
//
// Concurrency is capped by available memory as well as configuration: one
// headful Meet prejoin Chromium measured ~520 MiB PSS on the production
// host (2 CPU / 3.8 GiB), so the default budget is 550 MiB per candidate
// with 400 MiB held in reserve. A host that cannot afford three candidates
// races fewer instead of swapping; it always races at least one.

// JoinCandidateStatus is one race candidate's card/dashboard state.
type JoinCandidateStatus struct {
	// Name is the egress label from config (a country code by convention).
	Name string `json:"name"`
	// State is one of: queued, launching, trying, prejoin, joining,
	// lobby, blocked, botcheck, joined, failed, closed, skipped.
	State string `json:"state"`
	// Detail is the candidate's latest short join detail (no stage tag).
	Detail string `json:"detail,omitempty"`
	// Attempts counts re-entry reloads this candidate has made.
	Attempts int `json:"attempts,omitempty"`
}

// Candidate states rendered on the card.
const (
	joinCandQueued    = "queued"
	joinCandLaunching = "launching"
	joinCandTrying    = "trying"
	joinCandPrejoin   = "prejoin"
	joinCandJoining   = "joining"
	joinCandLobby     = "lobby"
	joinCandBlocked   = "blocked"
	joinCandBotcheck  = "botcheck"
	joinCandJoined    = "joined"
	joinCandFailed    = "failed"
	joinCandClosed    = "closed"
	joinCandSkipped   = "skipped"
	// joinCandRetry is a yielded candidate waiting for its next round.
	joinCandRetry = "blocked (retry later)"
)

// errJoinRaceLost ends a candidate that reached the meeting after another
// candidate already claimed the win. It is never a session error: the
// coordinator closes that browser immediately so the duplicate participant
// exists for the shortest possible moment.
var errJoinRaceLost = errors.New("join race lost to another egress")

// errJoinCandidateYield ends a blocked candidate that is rotating out so
// a queued egress can use its slot. Never a session error.
var errJoinCandidateYield = errors.New("join candidate yielded its slot for rotation")

const (
	defaultJoinParallel          = 3
	defaultJoinStagger           = 3 * time.Second
	defaultJoinCandidateMemoryMB = 550
	defaultJoinMemoryReserveMB   = 400
	// joinRaceFallbackMinBudget is the least remaining join budget worth
	// launching a fallback candidate into: a cold Chromium plus page load
	// plus prejoin cannot prove anything in less.
	joinRaceFallbackMinBudget = 20 * time.Second
	// joinRaceLoserWait bounds how long the coordinator waits for loser
	// browsers to finish closing before proceeding with the winner. The
	// closes run in parallel and each is internally bounded (10s CDP
	// close, then kill), so this is a backstop, not the expected wait.
	joinRaceLoserWait = 20 * time.Second
	// joinRaceYieldAttempts: blocked re-entry reloads after which a
	// candidate yields its slot to a queued egress.
	joinRaceYieldAttempts = 2
	// joinRaceYieldAfter: continuous blocked time after which a
	// candidate yields even with fewer reloads.
	joinRaceYieldAfter = 25 * time.Second
	// joinRaceRetryCooldown paces relaunch of a candidate that failed
	// non-terminally (launch error, botcheck) so rotation cannot hot-loop.
	joinRaceRetryCooldown = 20 * time.Second
)

// joinBudget is the shared join deadline every candidate races against.
type joinBudget struct {
	mu              sync.Mutex
	started         time.Time
	deadline        time.Time
	hostWaitStarted time.Time
	timeout         time.Duration
	admitWait       time.Duration
}

func newJoinBudget(meet MeetOptions, started time.Time) *joinBudget {
	timeout := time.Duration(meet.JoinTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	admitWait := time.Duration(meet.AdmitWaitSeconds) * time.Second
	if admitWait <= 0 {
		admitWait = 5 * time.Minute
	}
	return &joinBudget{
		started:   started,
		deadline:  started.Add(timeout),
		timeout:   timeout,
		admitWait: admitWait,
	}
}

// extendWaitForHost records the first host wait (any candidate) and extends
// the shared deadline to admitWait past it, exactly as the single-browser
// loop extended its own deadline. Later host waits never extend it again:
// the race's total patience is the single join's, not per-candidate.
// newJoinRaceBudget floors the race deadline at admitWait from start:
// the download leg runs in parallel and may legitimately take minutes;
// the race must not surrender before that patience expires.
func newJoinRaceBudget(meet MeetOptions, started time.Time) *joinBudget {
	b := newJoinBudget(meet, started)
	if d := started.Add(b.admitWait); d.After(b.deadline) {
		b.deadline = d
	}
	return b
}

func (b *joinBudget) extendWaitForHost() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.hostWaitStarted.IsZero() {
		b.hostWaitStarted = time.Now()
	}
	if d := b.hostWaitStarted.Add(b.admitWait); d.After(b.deadline) {
		b.deadline = d
	}
}

func (b *joinBudget) deadlineTime() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.deadline
}

func (b *joinBudget) hostWait() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hostWaitStarted
}

func (b *joinBudget) remaining() time.Duration {
	return time.Until(b.deadlineTime())
}

// meetJoiner is one join attempt against one explicit Meet page: the legacy
// single-browser join (page = s.meetPage, report = s.setState) and each race
// candidate (own page, own context, candidate status reporting, atomic win
// claim) run the identical loop in joinMeetingOn.
type meetJoiner struct {
	s      *Session
	page   *rod.Page
	ctx    context.Context
	label  string // egress label for logs; "" on the legacy path
	log    Logger
	budget *joinBudget
	// lastLoad is when this candidate's Meet page was last (re)loaded; it
	// paces re-entry exactly as s.lastMeetLoad did for the single tab.
	lastLoad time.Time
	// report records a join state/detail: s.setState on the legacy path,
	// the candidate status (plus aggregated card detail) in the race.
	report func(state, detail string)
	// claimWin is called the first time the page reaches stage=meeting.
	// It must return true for exactly one candidate. Nil (legacy) always
	// wins.
	claimWin func() bool
	// onReenter counts re-entry reloads for the candidate status.
	onReenter func()
	// shouldYield reports whether a queued egress is waiting for this
	// candidate's slot (rotation). Nil on the legacy path: never yields.
	shouldYield func() bool
	// yieldAttempts/yieldAfter bound blocked time before rotation.
	yieldAttempts int
	yieldAfter    time.Duration
	claimed       bool
}

func (j *meetJoiner) logger() Logger {
	if j.log != nil {
		return j.log
	}
	return j.s.logger()
}

// sleep waits d, aborting early when this candidate (or the session) is
// cancelled.
func (j *meetJoiner) sleep(d time.Duration) error {
	if j.ctx == nil {
		time.Sleep(d)
		return nil
	}
	select {
	case <-j.ctx.Done():
		return j.ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// reopen reloads the meeting link on this candidate's existing tab.
func (j *meetJoiner) reopen() error {
	if j.page == nil {
		return errors.New("meet page is not available")
	}
	if err := j.page.Timeout(60 * time.Second).Navigate(j.s.MeetURL); err != nil {
		return err
	}
	_ = j.page.WaitLoad()
	j.report(StateJoining, "re-requesting entry to the meeting")
	j.lastLoad = time.Now()
	if j.onReenter != nil {
		j.onReenter()
	}
	// Meet is a SPA: give it a beat to start rendering the prejoin or gate
	// screen; the join loop's observer picks the rest up as it appears.
	return j.sleep(400 * time.Millisecond)
}

// prefixLogger tags every line with the candidate's egress label so the
// interleaved race log stays readable.
type prefixLogger struct {
	inner  Logger
	prefix string
}

func (l prefixLogger) Debugf(f string, a ...interface{}) { l.inner.Debugf(l.prefix+f, a...) }
func (l prefixLogger) Infof(f string, a ...interface{})  { l.inner.Infof(l.prefix+f, a...) }
func (l prefixLogger) Warnf(f string, a ...interface{})  { l.inner.Warnf(l.prefix+f, a...) }
func (l prefixLogger) Errorf(f string, a ...interface{}) { l.inner.Errorf(l.prefix+f, a...) }

// joinRacePlan resolves whether this session races, and on which egresses.
// A nil plan means the historical single-browser join; the reason is logged
// by the caller when egresses were configured but the race was declined, so
// an operator never wonders why the race did not happen.
func (s *Session) joinRacePlan() ([]JoinEgress, string) {
	if s.mgr == nil {
		return nil, ""
	}
	var egresses []JoinEgress
	seen := map[string]bool{}
	for _, e := range s.mgr.meetCfg.JoinEgresses {
		e.Name = strings.TrimSpace(e.Name)
		e.Proxy = strings.TrimSpace(e.Proxy)
		if e.Name == "" || e.Proxy == "" || seen[strings.ToLower(e.Proxy)] {
			continue
		}
		seen[strings.ToLower(e.Proxy)] = true
		egresses = append(egresses, e)
	}
	if len(egresses) == 0 {
		return nil, ""
	}
	if !s.mgr.browserCfg.PerSession {
		// A shared browser cannot give each candidate its own egress or
		// profile, and closing a loser would close everyone's browser.
		return nil, "browser.per_session is false"
	}
	s.mgr.mu.RLock()
	override, overrideSet, overrideMeetVia := s.mgr.egressOverride, s.mgr.egressOverrideSet, s.mgr.egressOverrideMeetVia
	s.mgr.mu.RUnlock()
	if overrideSet {
		// An explicit runtime egress choice (Settings -> Egress) wins
		// over the configured race unless it IS the race's first egress
		// with Meet riding the proxy — silently replacing an operator's
		// pick with three other countries would be a betrayal of the
		// setting. Clearing the override re-enables the race.
		if !overrideMeetVia || !strings.EqualFold(strings.TrimSpace(override), egresses[0].Proxy) {
			return nil, fmt.Sprintf("runtime egress override %q is set in Settings", override)
		}
	}
	return egresses, ""
}

// joinRaceConcurrency caps concurrent candidates by configuration AND by
// available memory. availMB <= 0 means "unknown" (non-Linux, unreadable
// /proc): the configured cap then stands alone. At least one candidate
// always runs — a race of one is still a join.
func joinRaceConcurrency(configuredParallel, egressCount, availMB, reserveMB, perCandidateMB int) int {
	parallel := configuredParallel
	if parallel <= 0 {
		parallel = defaultJoinParallel
	}
	if parallel > egressCount {
		parallel = egressCount
	}
	if perCandidateMB <= 0 {
		perCandidateMB = defaultJoinCandidateMemoryMB
	}
	if reserveMB <= 0 {
		reserveMB = defaultJoinMemoryReserveMB
	}
	if availMB > 0 {
		memCap := (availMB - reserveMB) / perCandidateMB
		if memCap < 1 {
			memCap = 1
		}
		if parallel > memCap {
			parallel = memCap
		}
	}
	if parallel < 1 {
		parallel = 1
	}
	return parallel
}

// joinRaceAvailMB reads host available memory for the concurrency cap. It is
// a var so tests can pin the reading.
var joinRaceAvailMB = readMemAvailableMB

// readMemAvailableMB returns MemAvailable from /proc/meminfo in MiB, or 0
// when it cannot be read (the cap then falls back to configuration only).
func readMemAvailableMB() int {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "MemAvailable:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0
		}
		return int(kb / 1024)
	}
	return 0
}

// joinCandidate is one racing browser.
type joinCandidate struct {
	idx    int
	egress JoinEgress
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	browser  *rod.Browser
	page     *rod.Page
	release  func()
	closed   bool
	lastLoad time.Time
	err      error
	joined   bool
}

// setBrowser registers the launched browser so the coordinator can close it
// the moment another candidate wins — including while this candidate is
// still inside its join loop.
func (c *joinCandidate) setBrowser(b *rod.Browser, release func()) {
	c.mu.Lock()
	c.browser = b
	c.release = release
	closed := c.closed
	c.mu.Unlock()
	if closed && release != nil {
		release()
	}
}

func (c *joinCandidate) setPage(p *rod.Page) {
	c.mu.Lock()
	c.page = p
	c.mu.Unlock()
}

// closeBrowser closes the candidate's Chromium and removes its profile,
// exactly once, however many paths ask (win claim, coordinator teardown,
// candidate exit). The winner's browser is never closed through here.
func (c *joinCandidate) closeBrowser() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	release := c.release
	c.mu.Unlock()
	if release != nil {
		release()
	}
}

// joinRace coordinates the candidates of one session.
type joinRace struct {
	s           *Session
	egresses    []JoinEgress
	budget      *joinBudget
	concurrency int
	stagger     time.Duration

	winner     atomic.Int32
	mu         sync.Mutex
	cands      []*joinCandidate
	queue      []int // egress indices waiting for a slot, FIFO
	active     int
	changed    chan struct{}
	winnerCand *joinCandidate
	lastErr    map[int]error
	terminal   map[int]bool
	launched   map[int]int
	notBefore  map[int]time.Time
	// yieldAttempts/yieldAfter are fields so tests can shrink them.
	yieldAttempts int
	yieldAfter    time.Duration
}

// claim atomically records the winner. The first caller wins; every other
// candidate is cancelled and its browser closed immediately, in parallel,
// so a loser that was admitted a moment later is removed at once.
func (r *joinRace) claim(idx int) bool {
	r.mu.Lock()
	var cand *joinCandidate
	for i := len(r.cands) - 1; i >= 0; i-- {
		if r.cands[i].idx == idx {
			cand = r.cands[i]
			break
		}
	}
	r.mu.Unlock()
	return r.claimCandidate(idx, cand)
}

func (r *joinRace) claimCandidate(idx int, cand *joinCandidate) bool {
	if !r.winner.CompareAndSwap(-1, int32(idx)) {
		return false
	}
	r.mu.Lock()
	r.winnerCand = cand
	r.mu.Unlock()
	r.s.log.Infof("[PIPELINE:meet] session %s: join race won by %s; closing the other candidate(s) immediately", r.s.ID, r.egresses[idx].Name)
	r.s.setJoinCandidate(idx, joinCandJoined, "joined the meeting")
	r.mu.Lock()
	cands := append([]*joinCandidate(nil), r.cands...)
	r.mu.Unlock()
	for _, c := range cands {
		if c.idx == idx {
			continue
		}
		c.cancel()
		go c.closeBrowser()
	}
	r.notify()
	return true
}

func (r *joinRace) notify() {
	select {
	case r.changed <- struct{}{}:
	default:
	}
}

// shouldYieldFor reports whether egress idx should rotate out: another
// egress is queued and enough budget remains to launch it.
func (r *joinRace) shouldYieldFor(idx int) bool {
	if r.winner.Load() >= 0 || r.s.ctx.Err() != nil {
		return false
	}
	r.mu.Lock()
	queued := len(r.queue)
	r.mu.Unlock()
	return queued > 0 && r.budget.remaining() > joinRaceFallbackMinBudget
}

// joinErrTerminal classifies errors no other egress or later round can
// fix (the meeting itself refuses guests / demands sign-in). Everything
// else (launch failure, botcheck, blocked yield) rotates — including
// "cookies were rejected": Google may refuse the shared session from
// one exit IP and accept it from another, so that candidate rotates
// and the guest fallback on other egresses still gets its chance.
func joinErrTerminal(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, frag := range []string{
		"refuses guest entry", "cannot join this meeting",
		"only allows signed-in",
		"sign-in dialog would not dismiss",
		"never offered a clickable Join", "ignored every Join click",
	} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}

// startCandidate launches one candidate goroutine after delay (stagger).
func (r *joinRace) startCandidate(idx int, delay time.Duration) {
	ctx, cancel := context.WithCancel(r.s.ctx)
	c := &joinCandidate{
		idx:    idx,
		egress: r.egresses[idx],
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	r.mu.Lock()
	r.cands = append(r.cands, c)
	r.active++
	if r.launched == nil {
		r.launched = map[int]int{}
	}
	r.launched[idx]++
	r.mu.Unlock()

	go func() {
		defer close(c.done)
		defer func() {
			if rec := recover(); rec != nil {
				c.mu.Lock()
				c.err = fmt.Errorf("join candidate %s crashed: %v", c.egress.Name, rec)
				c.mu.Unlock()
				r.s.log.Errorf("[PIPELINE:meet] session %s: join candidate %s crashed: %v", r.s.ID, c.egress.Name, rec)
			}
			r.mu.Lock()
			r.active--
			r.mu.Unlock()
			r.notify()
		}()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-c.ctx.Done():
				r.s.setJoinCandidate(idx, joinCandSkipped, "not needed")
				return
			}
		}
		// A winner (or a session stop) during the stagger means this
		// browser never launches at all: no RAM spent, nothing to close.
		if r.winner.Load() >= 0 || r.s.ctx.Err() != nil {
			r.s.setJoinCandidate(idx, joinCandSkipped, "not needed")
			return
		}
		err := r.runCandidate(c)
		c.mu.Lock()
		c.err = err
		c.joined = err == nil && r.winner.Load() == int32(idx)
		c.mu.Unlock()
		if !c.joined {
			// Loser/failed/yielded candidate: its browser and profile
			// die here at the latest (the win claim usually closed it).
			c.closeBrowser()
			switch {
			case errors.Is(err, errJoinCandidateYield):
				// Rotation: back of the queue for a later round.
				r.mu.Lock()
				r.queue = append(r.queue, idx)
				r.mu.Unlock()
				r.s.setJoinCandidate(idx, joinCandRetry, "blocked — yielded slot, will retry in a later round")
				r.s.log.Infof("[PIPELINE:meet] session %s: join race %s yielded its slot (blocked); queued for a later round", r.s.ID, c.egress.Name)
			case err != nil && r.winner.Load() < 0 && r.s.ctx.Err() == nil && !joinErrTerminal(err) && !strings.Contains(err.Error(), "timed out"):
				// Retryable failure (launch, botcheck): record, cool
				// down, requeue behind the egresses not yet tried.
				r.mu.Lock()
				r.lastErr[idx] = err
				r.notBefore[idx] = time.Now().Add(joinRaceRetryCooldown)
				r.queue = append(r.queue, idx)
				r.mu.Unlock()
				r.s.setJoinCandidate(idx, joinCandRetry, candidateErrSummary(err)+" — will retry in a later round")
			case err != nil && r.winner.Load() < 0 && r.s.ctx.Err() == nil:
				r.mu.Lock()
				r.lastErr[idx] = err
				r.terminal[idx] = true
				r.mu.Unlock()
				r.s.setJoinCandidate(idx, joinCandFailed, candidateErrSummary(err))
			}
			if errors.Is(err, errJoinRaceLost) {
				r.s.setJoinCandidate(idx, joinCandClosed, "another egress joined first")
			} else if err != nil && r.winner.Load() >= 0 {
				r.s.setJoinCandidate(idx, joinCandClosed, "closed after "+r.egresses[r.winner.Load()].Name+" joined")
			} else if err != nil && r.s.ctx.Err() != nil {
				r.s.setJoinCandidate(idx, joinCandClosed, "session stopped")
			}
		}
	}()
}

// runCandidate is the real candidate: launch, open Meet, join. A test seam
// on the session can replace it wholesale.
func (r *joinRace) runCandidate(c *joinCandidate) error {
	if r.s.joinRaceCandidateRun != nil {
		return r.s.joinRaceCandidateRun(r, c)
	}
	s := r.s
	s.setJoinCandidate(c.idx, joinCandLaunching, "launching Chromium via "+c.egress.Name)
	cfg := s.mgr.browserCfg
	cfg.Proxy = c.egress.Proxy
	// The egress list exists to route MEET through each candidate's exit
	// IP; a candidate that bypassed its proxy for meet.google.com would
	// race the host IP against itself.
	cfg.MeetViaProxy = true
	opts := launchOptions{browser: cfg, meet: s.mgr.meetCfg, forMeet: true}
	// Persistent profile per owner+egress (see applyPersistentProfile):
	// parallel candidates cannot share one user-data-dir, but each
	// egress keeps its own signed-in profile across sessions/rounds.
	// The historical code forced a throwaway temp profile here, so the
	// shared cookie session had nowhere to persist.
	if !s.mgr.applyPersistentProfile(&opts, s.owner, c.egress.Name) {
		dir, err := tempProfileDir()
		if err != nil {
			return fmt.Errorf("candidate %s profile: %w", c.egress.Name, err)
		}
		opts.userData = dir
	}
	var cacheDir string
	if s.mgr.cachePool != nil {
		if d, cerr := s.mgr.cachePool.acquire(); cerr == nil {
			cacheDir = d
			opts.cacheDir = d
		}
	}
	b, closeFn, err := s.mgr.launch(opts)
	if err != nil {
		if cacheDir != "" && s.mgr.cachePool != nil {
			s.mgr.cachePool.release(cacheDir)
		}
		s.mgr.releaseProfileLease(opts)
		if !opts.keepProfile && opts.userData != "" {
			_ = os.RemoveAll(opts.userData)
		}
		return fmt.Errorf("candidate %s launch chromium: %w", c.egress.Name, err)
	}
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			closeFn() // closes Chromium; removes temp profile, keeps persistent
			if cacheDir != "" && s.mgr.cachePool != nil {
				s.mgr.cachePool.release(cacheDir)
			}
			s.mgr.releaseProfileLease(opts)
		})
	}
	c.setBrowser(b, release)
	if c.ctx.Err() != nil {
		c.closeBrowser()
		return c.ctx.Err()
	}
	// Shared cookie session: inject BEFORE the Meet tab exists, so the
	// first Meet navigation already carries the signed-in account on
	// this egress instead of the guest host gate.
	s.injectSharedCookies(b, "candidate "+c.egress.Name)
	report := func(state, detail string) {
		s.reportJoinCandidate(c.idx, state, detail)
	}
	page, lastLoad, err := s.openMeetOn(b, c.ctx, report)
	if err != nil {
		return err
	}
	c.setPage(page)
	c.mu.Lock()
	c.lastLoad = lastLoad
	c.mu.Unlock()
	joiner := &meetJoiner{
		s:        s,
		page:     page,
		ctx:      c.ctx,
		label:    c.egress.Name,
		log:      prefixLogger{inner: s.logger(), prefix: "[join:" + c.egress.Name + "] "},
		budget:   r.budget,
		lastLoad: lastLoad,
		report:   report,
		claimWin: func() bool { return r.claimCandidate(c.idx, c) },
		onReenter: func() {
			s.incJoinCandidateAttempts(c.idx)
		},
		shouldYield:   func() bool { return r.shouldYieldFor(c.idx) },
		yieldAttempts: r.yieldAttempts,
		yieldAfter:    r.yieldAfter,
	}
	err = s.joinMeetingOn(joiner)
	c.mu.Lock()
	c.lastLoad = joiner.lastLoad
	c.mu.Unlock()
	return err
}

// run drives the race to a verdict: winner installed on the session, or an
// aggregate per-egress error. Losers are closed and awaited (bounded)
// before it returns either way, so no orphan Chromium or profile survives
// the join stage and the winner's RAM headroom is real before the media
// tab opens.
func (r *joinRace) run() error {
	s := r.s
	r.winner.Store(-1)
	s.initJoinRaceStatus(r.egresses)
	names := make([]string, len(r.egresses))
	for i, e := range r.egresses {
		names[i] = e.Name
	}
	avail := joinRaceAvailMB()
	s.log.Infof("[PIPELINE:meet] session %s: join race starting: egresses=%s parallel=%d stagger=%s mem_available=%dMiB budget=%s (+%s host patience)",
		s.ID, strings.Join(names, "/"), r.concurrency, r.stagger, avail, r.budget.timeout, r.budget.admitWait)
	initialNames := make([]string, r.concurrency)
	for i := range initialNames {
		initialNames[i] = names[i] + " trying"
	}
	s.setState(StateJoining, "[4/6] Join race: "+strings.Join(initialNames, " · "))

	initial := r.concurrency
	if initial > len(r.egresses) {
		initial = len(r.egresses)
	}
	r.mu.Lock()
	for i := initial; i < len(r.egresses); i++ {
		r.queue = append(r.queue, i)
	}
	r.mu.Unlock()
	for i := 0; i < initial; i++ {
		r.startCandidate(i, time.Duration(i)*r.stagger)
	}

	for {
		if w := r.winner.Load(); w >= 0 {
			return r.finishWin(int(w))
		}
		if s.ctx.Err() != nil {
			r.teardownAll()
			return s.ctx.Err()
		}
		// Rotation: fill every free slot from the queue (never-tried
		// egresses first by FIFO order, yielded ones behind them) while
		// budget worth launching into remains.
		launched := false
		for {
			r.mu.Lock()
			active := r.active
			next := -1
			if active < r.concurrency && r.budget.remaining() > joinRaceFallbackMinBudget {
				for qi, idx := range r.queue {
					if r.terminal[idx] {
						continue
					}
					if nb, ok := r.notBefore[idx]; ok && time.Now().Before(nb) && r.launched[idx] > 0 {
						continue
					}
					next = idx
					r.queue = append(r.queue[:qi], r.queue[qi+1:]...)
					break
				}
			}
			r.mu.Unlock()
			if next < 0 {
				break
			}
			s.log.Infof("[PIPELINE:meet] session %s: join race %s launching into a free slot (round %d, budget left %s)",
				s.ID, r.egresses[next].Name, r.launchedCount(next)+1, r.budget.remaining().Round(time.Second))
			r.startCandidate(next, 0)
			launched = true
		}
		if launched {
			continue
		}
		r.mu.Lock()
		active, queued := r.active, len(r.queue)
		r.mu.Unlock()
		if active == 0 {
			// Nobody running: either every egress is terminal, the
			// budget no longer fits a launch, or all queued egresses
			// are cooling down — the last case waits for the cooldown
			// only while budget remains.
			if queued == 0 || r.budget.remaining() <= joinRaceFallbackMinBudget {
				return r.aggregateError()
			}
			if !r.anyLaunchableSoon() {
				return r.aggregateError()
			}
		}
		// Wake on candidate changes, session cancel, or a short tick.
		// The tick is load-bearing: the shared deadline EXTENDS when a
		// candidate first waits for the host, so a timer computed once
		// from the initial budget killed s-147e0c79's race at
		// budget+grace despite the host patience. Only past the
		// CURRENT deadline + grace are candidates stuck.
		if r.budget.remaining() < -30*time.Second {
			s.log.Warnf("[PIPELINE:meet] session %s: join race past budget+grace; closing stuck candidate(s)", s.ID)
			r.teardownAll()
			if w := r.winner.Load(); w >= 0 {
				return r.finishWin(int(w))
			}
			if s.ctx.Err() != nil {
				return s.ctx.Err()
			}
			return r.aggregateError()
		}
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-r.changed:
			timer.Stop()
		case <-s.ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (r *joinRace) launchedCount(idx int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.launched[idx]
}

// anyLaunchableSoon reports whether a queued egress becomes launchable
// (cooldown expiry) before the budget stops fitting a launch.
func (r *joinRace) anyLaunchableSoon() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, idx := range r.queue {
		if r.terminal[idx] {
			continue
		}
		nb := r.notBefore[idx]
		if nb.IsZero() || time.Until(nb) < r.budget.remaining()-joinRaceFallbackMinBudget {
			return true
		}
	}
	return false
}

// finishWin installs the winner as the session browser and waits (bounded)
// for every loser to finish closing.
func (r *joinRace) finishWin(w int) error {
	s := r.s
	r.mu.Lock()
	cands := append([]*joinCandidate(nil), r.cands...)
	r.mu.Unlock()
	r.mu.Lock()
	winner := r.winnerCand
	r.mu.Unlock()
	for _, c := range cands {
		if c == winner {
			continue
		}
		if winner == nil && c.idx == w {
			winner = c
			continue
		}
		c.cancel()
		go c.closeBrowser()
	}
	// Queued fallbacks that never launched are simply not needed.
	for i := range r.egresses {
		if st := s.joinCandidateState(i); st == joinCandQueued {
			s.setJoinCandidate(i, joinCandSkipped, "not needed")
		}
	}
	if winner != nil {
		// Wait for the winner's own join loop to return (it claimed at
		// stage=meeting, then verifies entry and unmutes the camera)
		// and for losers to die, in parallel, bounded.
		r.waitCandidates(cands, joinRaceLoserWait)
		winner.mu.Lock()
		werr := winner.err
		browser, page, release, lastLoad := winner.browser, winner.page, winner.release, winner.lastLoad
		winner.mu.Unlock()
		if werr != nil && !errors.Is(werr, errJoinRaceLost) {
			// The winner claimed the meeting and then its loop failed
			// (browser died during verification, session cancelled).
			// Losers are already closed; there is no second participant
			// to fall back to, so report the winner's failure honestly.
			if s.ctx.Err() != nil {
				winner.closeBrowser()
				return s.ctx.Err()
			}
			winner.closeBrowser()
			s.setJoinCandidate(w, joinCandFailed, candidateErrSummary(werr))
			return fmt.Errorf("join race winner %s reached the meeting but then failed: %w", r.egresses[w].Name, werr)
		}
		s.mu.Lock()
		s.browser = browser
		s.raceRelease = release
		s.joinWinner = r.egresses[w].Name
		s.lastMeetLoad = lastLoad
		s.mu.Unlock()
		if page != nil {
			// Rebind to the session lifespan: the candidate context is
			// done its job and must not govern the live meeting tab.
			// Bind BEFORE taking s.mu: bindPageCtx read-locks it.
			bound := s.bindPageCtx(page)
			s.mu.Lock()
			s.meetPage = bound
			s.mu.Unlock()
		}
	}
	s.setJoinCandidate(w, joinCandJoined, "joined the meeting")
	s.log.Infof("[PIPELINE:meet] session %s: join race complete: %s is the participant, all other candidates closed", s.ID, r.egresses[w].Name)
	return nil
}

// teardownAll cancels and closes every candidate and waits (bounded) for
// their goroutines.
func (r *joinRace) teardownAll() {
	r.mu.Lock()
	cands := append([]*joinCandidate(nil), r.cands...)
	r.mu.Unlock()
	for _, c := range cands {
		c.cancel()
		go c.closeBrowser()
	}
	r.waitCandidates(cands, joinRaceLoserWait)
}

func (r *joinRace) waitCandidates(cands []*joinCandidate, bound time.Duration) {
	deadline := time.Now().Add(bound)
	for _, c := range cands {
		remain := time.Until(deadline)
		if remain <= 0 {
			r.s.log.Warnf("[PIPELINE:meet] session %s: join candidate %s did not finish closing within %s", r.s.ID, c.egress.Name, bound)
			continue
		}
		select {
		case <-c.done:
		case <-time.After(remain):
			r.s.log.Warnf("[PIPELINE:meet] session %s: join candidate %s did not finish closing within %s", r.s.ID, c.egress.Name, bound)
		}
	}
}

// aggregateError builds the all-candidates-exhausted verdict with a
// per-egress summary. It keeps the word "timed out" when the budget is what
// ended the race, so the terminal state classifies as timed_out exactly as
// the single-browser join did.
func (r *joinRace) aggregateError() error {
	r.mu.Lock()
	cands := append([]*joinCandidate(nil), r.cands...)
	r.mu.Unlock()
	byIdx := map[int]*joinCandidate{}
	for _, c := range cands {
		byIdx[c.idx] = c // latest instance per egress
	}
	r.mu.Lock()
	lastErr := make(map[int]error, len(r.lastErr))
	for k, v := range r.lastErr {
		lastErr[k] = v
	}
	launched := make(map[int]int, len(r.launched))
	for k, v := range r.launched {
		launched[k] = v
	}
	r.mu.Unlock()
	parts := make([]string, 0, len(r.egresses))
	anyTimeout := false
	for i, e := range r.egresses {
		st := r.s.joinCandidateStatus(i)
		c := byIdx[i]
		switch {
		case c == nil:
			parts = append(parts, fmt.Sprintf("%s: not launched (join budget exhausted)", e.Name))
		default:
			c.mu.Lock()
			err := c.err
			c.mu.Unlock()
			if err == nil || errors.Is(err, errJoinCandidateYield) {
				err = lastErr[i]
			}
			if err != nil && strings.Contains(err.Error(), "timed out") {
				anyTimeout = true
			}
			summary := st.State
			if err != nil {
				summary = candidateErrSummary(err)
			} else if st.Detail != "" {
				summary = st.State + " (" + st.Detail + ")"
			}
			if st.Attempts > 0 {
				summary += fmt.Sprintf(", %d re-entry attempts", st.Attempts)
			}
			if launched[i] > 1 {
				summary += fmt.Sprintf(", %d rounds", launched[i])
			}
			parts = append(parts, fmt.Sprintf("%s: %s", e.Name, summary))
		}
	}
	summary := strings.Join(parts, "; ")
	if anyTimeout || r.budget.remaining() <= 0 {
		return fmt.Errorf("timed out waiting for the meeting to accept guests via any join egress (join timeout %s + host-gate patience %s): %s. Google kept refusing guest entry on every egress — the host may not have started the meeting yet, or guests may need an invitation or admission; if the room is already open, connect a Google account via /account: Meet sometimes refuses guests that are not signed in",
			r.budget.timeout, r.budget.admitWait, summary)
	}
	return fmt.Errorf("could not join the meeting via any join egress: %s", summary)
}

// candidateErrSummary condenses a candidate error for the card/aggregate:
// the first sentence, bounded.
func candidateErrSummary(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(err.Error())
	if i := strings.Index(msg, ". "); i > 0 && i < 160 {
		msg = msg[:i]
	}
	return truncateStr(msg, 160)
}

// runJoinRace is the meet leg's race entry point.
func (s *Session) runJoinRace(egresses []JoinEgress) error {
	stagger := s.mgr.meetCfg.JoinStagger
	if stagger < 0 {
		stagger = defaultJoinStagger
	}
	concurrency := joinRaceConcurrency(
		s.mgr.meetCfg.JoinParallel, len(egresses), joinRaceAvailMB(),
		s.mgr.meetCfg.JoinMemoryReserveMB, s.mgr.meetCfg.JoinCandidateMemoryMB)
	r := &joinRace{
		s:             s,
		egresses:      egresses,
		budget:        newJoinRaceBudget(s.mgr.meetCfg, time.Now()),
		concurrency:   concurrency,
		stagger:       stagger,
		changed:       make(chan struct{}, 1),
		lastErr:       map[int]error{},
		terminal:      map[int]bool{},
		launched:      map[int]int{},
		notBefore:     map[int]time.Time{},
		yieldAttempts: joinRaceYieldAttempts,
		yieldAfter:    joinRaceYieldAfter,
	}
	r.winner.Store(-1)
	return r.run()
}

// ---- candidate status bookkeeping on the session ---------------------------

func (s *Session) initJoinRaceStatus(egresses []JoinEgress) {
	s.mu.Lock()
	s.joinRace = make([]JoinCandidateStatus, len(egresses))
	for i, e := range egresses {
		s.joinRace[i] = JoinCandidateStatus{Name: e.Name, State: joinCandQueued}
	}
	s.joinWinner = ""
	s.mu.Unlock()
}

func (s *Session) joinCandidateStatus(idx int) JoinCandidateStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if idx < 0 || idx >= len(s.joinRace) {
		return JoinCandidateStatus{}
	}
	return s.joinRace[idx]
}

func (s *Session) joinCandidateState(idx int) string {
	return s.joinCandidateStatus(idx).State
}

func (s *Session) setJoinCandidate(idx int, state, detail string) {
	s.mu.Lock()
	if idx < 0 || idx >= len(s.joinRace) {
		s.mu.Unlock()
		return
	}
	if s.joinRace[idx].State == state && s.joinRace[idx].Detail == detail {
		s.mu.Unlock()
		return
	}
	s.joinRace[idx].State = state
	if detail != "" {
		s.joinRace[idx].Detail = detail
	}
	s.mu.Unlock()
	s.refreshJoinRaceDetail()
}

func (s *Session) incJoinCandidateAttempts(idx int) {
	s.mu.Lock()
	if idx >= 0 && idx < len(s.joinRace) {
		s.joinRace[idx].Attempts++
	}
	s.mu.Unlock()
}

// reportJoinCandidate maps one candidate's join-loop report onto its card
// status, then refreshes the aggregated session detail.
func (s *Session) reportJoinCandidate(idx int, state, detail string) {
	candState := candidateStateOf(state, detail)
	s.setJoinCandidate(idx, candState, stripStageTag(detail))
}

// candidateStateOf classifies a join-loop detail line into a card word.
func candidateStateOf(state, detail string) string {
	d := strings.ToLower(detail)
	switch {
	case strings.Contains(d, "admitted"):
		return joinCandJoined
	case strings.Contains(d, "knocked"):
		return joinCandLobby
	case strings.Contains(d, "checking the browser"), strings.Contains(d, "browser verification"):
		return joinCandBotcheck
	case strings.Contains(d, "won't let guests"), strings.Contains(d, "hasn't started"),
		strings.Contains(d, "re-entering as a guest"), strings.Contains(d, "re-requesting entry"):
		return joinCandBlocked
	case strings.Contains(d, "prejoin"):
		return joinCandPrejoin
	case strings.Contains(d, "joining the meeting"), strings.Contains(d, "confirming meeting entry"),
		strings.Contains(d, "continuing as a guest"):
		return joinCandJoining
	default:
		return joinCandTrying
	}
}

// stripStageTag removes a leading "[N/6] " from a detail line.
func stripStageTag(detail string) string {
	if stageStepOf(detail) != 0 && len(detail) > 6 {
		return strings.TrimSpace(detail[6:])
	}
	return detail
}

// joinRaceSummary renders the race compactly for large pools: active and
// decisive candidates by name, the rest as counts — "tried 9/16 ·
// CH trying · NL trying · 7 blocked · 7 queued". Small pools (<=6) keep
// the per-country list. Words change only on state changes, so the 15s
// card throttle is never fighting this line.
func joinRaceSummary(cands []JoinCandidateStatus) string {
	if len(cands) <= 6 {
		parts := make([]string, len(cands))
		for i, c := range cands {
			parts[i] = c.Name + " " + c.State
		}
		return strings.Join(parts, " · ")
	}
	tried, blocked, queued, failed := 0, 0, 0, 0
	var active []string
	for _, c := range cands {
		switch c.State {
		case joinCandQueued:
			queued++
		case joinCandBlocked, joinCandRetry, joinCandBotcheck:
			blocked++
			tried++
		case joinCandFailed, joinCandClosed, joinCandSkipped:
			failed++
			tried++
		default: // launching/trying/prejoin/joining/lobby/joined
			active = append(active, c.Name+" "+c.State)
			tried++
		}
	}
	parts := []string{fmt.Sprintf("tried %d/%d", tried, len(cands))}
	parts = append(parts, active...)
	if blocked > 0 {
		parts = append(parts, fmt.Sprintf("%d blocked", blocked))
	}
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", failed))
	}
	if queued > 0 {
		parts = append(parts, fmt.Sprintf("%d queued", queued))
	}
	return strings.Join(parts, " · ")
}

// refreshJoinRaceDetail renders the aggregated race line as the session
// detail: "[4/6] Join race: FR blocked · DE trying · NL queued" (compact
// summary for large pools, see joinRaceSummary).
func (s *Session) refreshJoinRaceDetail() {
	s.joinRaceDetailMu.Lock()
	defer s.joinRaceDetailMu.Unlock()
	s.mu.RLock()
	if len(s.joinRace) == 0 {
		s.mu.RUnlock()
		return
	}
	summary := joinRaceSummary(s.joinRace)
	waiting := false
	for _, c := range s.joinRace {
		switch c.State {
		case joinCandBlocked, joinCandRetry, joinCandLobby, joinCandBotcheck:
			waiting = true
		}
	}
	s.mu.RUnlock()
	state := StateJoining
	if waiting {
		state = StateWaitingForAdmission
	}
	// Never overwrite a terminal/admitted state with a late candidate
	// report (a loser unwinding after the win, a straggler after cancel).
	if cur := s.snapshotState(); IsTerminalState(cur) || cur == StateAdmitted || cur == StateSharing || cur == StateStreaming {
		return
	}
	s.setState(state, "[4/6] Join race: "+summary)
}

// openDeferredMedia opens the media tab in the join-race winner after
// admission. One fresh-tab retry covers a navigate/prepare failure on the
// first tab; the download already ran in parallel with the race, so in
// Download/Auto mode this tab normally loads the local file over loopback.
func (s *Session) openDeferredMedia() error {
	s.mediaStageTagOff = true
	defer func() { s.mediaStageTagOff = false }()
	s.setState(StateAdmitted, "Admitted — loading media in the winning browser")
	err := s.openMedia()
	if err == nil {
		return nil
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		return err
	}
	s.log.Warnf("[PIPELINE:session] session %s: deferred media open failed (%v); retrying once with a fresh tab", s.ID, err)
	if p := s.mediaTab(); p != nil {
		func() {
			defer func() { _ = recover() }()
			_ = p.Close()
		}()
		s.mu.Lock()
		s.mediaPage = nil
		s.mu.Unlock()
	}
	return s.openMedia()
}
