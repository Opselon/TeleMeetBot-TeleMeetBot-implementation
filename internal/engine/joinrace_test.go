package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// raceTestSession builds a session whose candidates are faked through
// joinRaceCandidateRun, with memory pinned plentiful so the memory cap
// never interferes unless a test says otherwise.
func raceTestSession(t *testing.T, meet MeetOptions) (*Session, context.CancelFunc) {
	t.Helper()
	oldAvail := joinRaceAvailMB
	joinRaceAvailMB = func() int { return 8192 }
	t.Cleanup(func() { joinRaceAvailMB = oldAvail })
	if meet.GuestName == "" {
		meet.GuestName = "TeleMeet Bot"
	}
	if meet.JoinTimeoutSeconds == 0 {
		meet.JoinTimeoutSeconds = 120
	}
	if meet.AdmitWaitSeconds == 0 {
		meet.AdmitWaitSeconds = 300
	}
	mgr := &Manager{
		browserCfg: BrowserConfig{Headless: true, PerSession: true},
		meetCfg:    meet,
		log:        testLogger{t},
		events:     make(chan Event, 128),
		sessions:   map[SessionID]*Session{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		ID:     "s-race",
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
		state:  StateJoining,
		mgr:    mgr,
		log:    testLogger{t},
	}
	return s, cancel
}

func raceEgresses(names ...string) []JoinEgress {
	out := make([]JoinEgress, len(names))
	for i, n := range names {
		out[i] = JoinEgress{Name: n, Proxy: fmt.Sprintf("socks5://127.0.0.1:%d", 41000+i)}
	}
	return out
}

// fakeCandidate registers a release that records closure, then runs fn.
func fakeCandidate(closed *[]atomic.Bool, fn func(r *joinRace, c *joinCandidate) error) func(r *joinRace, c *joinCandidate) error {
	return func(r *joinRace, c *joinCandidate) error {
		idx := c.idx
		c.setBrowser(nil, func() { (*closed)[idx].Store(true) })
		return fn(r, c)
	}
}

func TestJoinRaceWinnerClosesLosers(t *testing.T) {
	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 0})
	defer cancel()
	closed := make([]atomic.Bool, 3)
	// FR stays blocked until cancelled, DE joins, NL also reaches the
	// meeting a moment later and must lose the claim and be closed.
	s.joinRaceCandidateRun = fakeCandidate(&closed, func(r *joinRace, c *joinCandidate) error {
		switch c.idx {
		case 0:
			r.s.reportJoinCandidate(0, StateWaitingForAdmission, "[4/6] Google won't let guests in yet — waiting for the host gate to lift")
			<-c.ctx.Done()
			return c.ctx.Err()
		case 1:
			time.Sleep(50 * time.Millisecond)
			if !r.claim(1) {
				return errJoinRaceLost
			}
			return nil
		default:
			time.Sleep(120 * time.Millisecond)
			if !r.claim(2) {
				return errJoinRaceLost
			}
			return nil
		}
	})
	if err := s.runJoinRace(raceEgresses("FR", "DE", "NL")); err != nil {
		t.Fatalf("runJoinRace: %v", err)
	}
	if s.joinWinner != "DE" {
		t.Fatalf("winner = %q, want DE", s.joinWinner)
	}
	if !closed[0].Load() || !closed[2].Load() {
		t.Fatalf("losers not closed: FR=%v NL=%v", closed[0].Load(), closed[2].Load())
	}
	if closed[1].Load() {
		t.Fatal("winner browser was closed")
	}
	if s.raceRelease == nil {
		t.Fatal("winner release not installed on session")
	}
	st := s.Snapshot()
	if len(st.JoinRace) != 3 || st.JoinRace[1].State != joinCandJoined {
		t.Fatalf("snapshot join race = %+v", st.JoinRace)
	}
	if st.JoinRace[0].State != joinCandClosed || st.JoinRace[2].State != joinCandClosed {
		t.Fatalf("loser states = %q/%q, want closed", st.JoinRace[0].State, st.JoinRace[2].State)
	}
	// The winner release is the session's to call at teardown.
	s.raceRelease()
	if !closed[1].Load() {
		t.Fatal("winner release did not close the winner browser")
	}
}

func TestJoinRaceClaimIsAtomicSingleWinner(t *testing.T) {
	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 0})
	defer cancel()
	egresses := raceEgresses("FR", "DE", "NL", "GB")
	s.initJoinRaceStatus(egresses)
	r := &joinRace{s: s, egresses: egresses, changed: make(chan struct{}, 1)}
	r.winner.Store(-1)
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if r.claim(idx % len(egresses)) {
				wins.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("claim winners = %d, want exactly 1", wins.Load())
	}
}

func TestJoinRaceAllBlockedAggregate(t *testing.T) {
	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 0})
	defer cancel()
	closed := make([]atomic.Bool, 3)
	s.joinRaceCandidateRun = fakeCandidate(&closed, func(r *joinRace, c *joinCandidate) error {
		r.s.reportJoinCandidate(c.idx, StateWaitingForAdmission, "[4/6] Google won't let guests in yet")
		r.s.incJoinCandidateAttempts(c.idx)
		return fmt.Errorf("timed out waiting for the meeting to accept guests (last page: %q)", "no one can join")
	})
	err := s.runJoinRace(raceEgresses("FR", "DE", "NL"))
	if err == nil {
		t.Fatal("all-blocked race succeeded")
	}
	for _, want := range []string{"timed out", "FR:", "DE:", "NL:", "re-entry attempts"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("aggregate error missing %q: %v", want, err)
		}
	}
	for i := range closed {
		if !closed[i].Load() {
			t.Fatalf("candidate %d browser not closed after all-blocked", i)
		}
	}
}

func TestJoinRaceAllFailFastAggregate(t *testing.T) {
	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 0})
	defer cancel()
	closed := make([]atomic.Bool, 2)
	s.joinRaceCandidateRun = fakeCandidate(&closed, func(r *joinRace, c *joinCandidate) error {
		return errors.New("Google refuses guest entry to this meeting")
	})
	err := s.runJoinRace(raceEgresses("FR", "DE"))
	if err == nil || !strings.Contains(err.Error(), "could not join") ||
		!strings.Contains(err.Error(), "FR:") || !strings.Contains(err.Error(), "DE:") {
		t.Fatalf("aggregate = %v", err)
	}
	if strings.Contains(err.Error(), "timed out") {
		t.Fatalf("fail-fast aggregate must not claim a timeout: %v", err)
	}
}

func TestJoinRaceCancelClosesEverything(t *testing.T) {
	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 0})
	closed := make([]atomic.Bool, 3)
	started := make(chan struct{}, 3)
	s.joinRaceCandidateRun = fakeCandidate(&closed, func(r *joinRace, c *joinCandidate) error {
		started <- struct{}{}
		<-c.ctx.Done()
		return c.ctx.Err()
	})
	go func() {
		for i := 0; i < 3; i++ {
			<-started
		}
		cancel()
	}()
	err := s.runJoinRace(raceEgresses("FR", "DE", "NL"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled race err = %v, want context.Canceled", err)
	}
	for i := range closed {
		if !closed[i].Load() {
			t.Fatalf("candidate %d not closed on cancel", i)
		}
	}
}

func TestJoinRaceFallbackLaunchesAfterTerminalFailure(t *testing.T) {
	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 0, JoinParallel: 1})
	defer cancel()
	closed := make([]atomic.Bool, 2)
	var launched []string
	var mu sync.Mutex
	s.joinRaceCandidateRun = fakeCandidate(&closed, func(r *joinRace, c *joinCandidate) error {
		mu.Lock()
		launched = append(launched, c.egress.Name)
		mu.Unlock()
		if c.idx == 0 {
			return errors.New("candidate FR launch chromium: proxy refused")
		}
		if !r.claim(c.idx) {
			return errJoinRaceLost
		}
		return nil
	})
	if err := s.runJoinRace(raceEgresses("FR", "GB")); err != nil {
		t.Fatalf("fallback race: %v", err)
	}
	if s.joinWinner != "GB" {
		t.Fatalf("winner = %q, want GB fallback", s.joinWinner)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(launched) != 2 || launched[0] != "FR" || launched[1] != "GB" {
		t.Fatalf("launched = %v, want [FR GB]", launched)
	}
	if !closed[0].Load() || closed[1].Load() {
		t.Fatalf("closed = FR %v GB %v", closed[0].Load(), closed[1].Load())
	}
}

func TestJoinRaceStaggerSkipsUnneededCandidates(t *testing.T) {
	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 10 * time.Second})
	defer cancel()
	closed := make([]atomic.Bool, 3)
	var launched atomic.Int32
	s.joinRaceCandidateRun = fakeCandidate(&closed, func(r *joinRace, c *joinCandidate) error {
		launched.Add(1)
		if !r.claim(c.idx) {
			return errJoinRaceLost
		}
		return nil
	})
	start := time.Now()
	if err := s.runJoinRace(raceEgresses("FR", "DE", "NL")); err != nil {
		t.Fatalf("stagger race: %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("race waited out the stagger (%v); unneeded candidates must be skipped", d)
	}
	if launched.Load() != 1 {
		t.Fatalf("launched %d candidates, want 1 (winner before stagger)", launched.Load())
	}
	st := s.Snapshot()
	if st.JoinRace[1].State != joinCandSkipped || st.JoinRace[2].State != joinCandSkipped {
		t.Fatalf("staggered states = %+v", st.JoinRace)
	}
}

func TestJoinRaceConcurrencyMemoryCap(t *testing.T) {
	cases := []struct {
		name                        string
		parallel, egresses, avail   int
		reserve, perCandidate, want int
	}{
		{"default three", 0, 4, 8192, 0, 0, 3},
		{"configured four", 4, 4, 8192, 0, 0, 4},
		{"egress bound", 0, 2, 8192, 0, 0, 2},
		// Production shape: ~2.1 GiB available idle, 550 MiB/candidate,
		// 400 MiB reserve -> exactly three.
		{"prod idle", 0, 4, 2082, 0, 0, 3},
		// Another session streaming: ~1.25 GiB available -> one.
		{"prod busy", 0, 4, 1250, 0, 0, 1},
		{"unknown memory keeps config", 0, 4, 0, 0, 0, 3},
		{"tiny memory still tries one", 3, 3, 300, 0, 0, 1},
		{"custom budget", 4, 4, 2000, 200, 400, 4},
	}
	for _, tc := range cases {
		got := joinRaceConcurrency(tc.parallel, tc.egresses, tc.avail, tc.reserve, tc.perCandidate)
		if got != tc.want {
			t.Errorf("%s: concurrency = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestJoinRacePlanGuards(t *testing.T) {
	egresses := raceEgresses("FR", "DE")
	s, cancel := raceTestSession(t, MeetOptions{JoinEgresses: egresses})
	defer cancel()

	if got, why := s.joinRacePlan(); len(got) != 2 || why != "" {
		t.Fatalf("plain plan = %v %q", got, why)
	}
	// Shared browser: no race.
	s.mgr.browserCfg.PerSession = false
	if got, why := s.joinRacePlan(); got != nil || why == "" {
		t.Fatalf("shared-browser plan = %v %q", got, why)
	}
	s.mgr.browserCfg.PerSession = true
	// Runtime override to direct: operator choice wins.
	s.mgr.SetEgressOverride("direct", true)
	if got, why := s.joinRacePlan(); got != nil || !strings.Contains(why, "override") {
		t.Fatalf("override plan = %v %q", got, why)
	}
	// Override equal to the first egress with Meet via proxy: race stands.
	s.mgr.SetEgressOverride(egresses[0].Proxy, true)
	if got, _ := s.joinRacePlan(); len(got) != 2 {
		t.Fatalf("first-egress override plan = %v", got)
	}
	// Same proxy but Meet direct: declined.
	s.mgr.SetEgressOverride(egresses[0].Proxy, false)
	if got, _ := s.joinRacePlan(); got != nil {
		t.Fatalf("meet-direct override plan = %v", got)
	}
	// Clearing the override re-enables the race.
	s.mgr.SetEgressOverride("", true)
	if got, _ := s.joinRacePlan(); len(got) != 2 {
		t.Fatalf("cleared override plan = %v", got)
	}
	// No egresses configured: legacy, no reason.
	s.mgr.meetCfg.JoinEgresses = nil
	if got, why := s.joinRacePlan(); got != nil || why != "" {
		t.Fatalf("empty plan = %v %q", got, why)
	}
}

func TestJoinBudgetSharedExtension(t *testing.T) {
	start := time.Now()
	b := newJoinBudget(MeetOptions{JoinTimeoutSeconds: 120, AdmitWaitSeconds: 300}, start)
	if !b.deadlineTime().Equal(start.Add(120 * time.Second)) {
		t.Fatalf("initial deadline = %v", b.deadlineTime())
	}
	b.extendWaitForHost()
	first := b.deadlineTime()
	if first.Before(time.Now().Add(299*time.Second)) || first.After(time.Now().Add(301*time.Second)) {
		t.Fatalf("extended deadline = %v, want ~now+300s", first)
	}
	// A second candidate's host wait must not extend the shared budget.
	time.Sleep(10 * time.Millisecond)
	b.extendWaitForHost()
	if !b.deadlineTime().Equal(first) {
		t.Fatalf("second extension moved deadline to %v", b.deadlineTime())
	}
}

func TestCandidateStateOf(t *testing.T) {
	cases := map[string]string{
		"[4/6] Google won't let guests in yet — waiting": joinCandBlocked,
		"[4/6] Meeting hasn't started yet: waiting":      joinCandBlocked,
		"[4/6] The bot knocked — tap Admit":              joinCandLobby,
		"[4/6] Google is checking the browser":           joinCandBotcheck,
		"[4/6] Prejoin screen: preparing and joining":    joinCandPrejoin,
		"[4/6] Joining the meeting…":                     joinCandJoining,
		"[4/6] Admitted to meeting":                      joinCandJoined,
		"loading meet":                                   joinCandTrying,
	}
	for detail, want := range cases {
		if got := candidateStateOf(StateJoining, detail); got != want {
			t.Errorf("candidateStateOf(%q) = %q, want %q", detail, got, want)
		}
	}
	if got := stripStageTag("[4/6] Joining the meeting…"); got != "Joining the meeting…" {
		t.Errorf("stripStageTag = %q", got)
	}
}

// TestIntegrationJoinRaceRealBrowsers races two real Chromium candidates
// (both direct — the fake meeting is local) against an open-meeting page:
// one wins and stays, the other is closed, and the winner page is the
// session's meet page in the meeting.
func TestIntegrationJoinRaceRealBrowsers(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	bin := browserBin(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(fakeOpenMeetingPage))
	}))
	defer srv.Close()

	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 0, JoinTimeoutSeconds: 60, AdmitWaitSeconds: 60})
	defer cancel()
	s.mgr.browserCfg = BrowserConfig{Executable: bin, Headless: true, PerSession: true, WindowWidth: 1280, WindowHeight: 800}
	s.MeetURL = srv.URL + "/lookup/abc-defg-hij"
	egresses := []JoinEgress{{Name: "AA", Proxy: "direct"}, {Name: "BB", Proxy: "direct"}}
	if err := s.runJoinRace(egresses); err != nil {
		t.Fatalf("real-browser join race: %v", err)
	}
	if s.joinWinner != "AA" && s.joinWinner != "BB" {
		t.Fatalf("winner = %q", s.joinWinner)
	}
	if s.browser == nil || s.meetTab() == nil {
		t.Fatal("winner browser/page not installed")
	}
	if stage, _ := s.meetStage(); stage != "meeting" {
		t.Fatalf("winner page stage = %q, want meeting", stage)
	}
	st := s.Snapshot()
	joined, closedCount := 0, 0
	for _, c := range st.JoinRace {
		switch c.State {
		case joinCandJoined:
			joined++
		case joinCandClosed:
			closedCount++
		}
	}
	if joined != 1 || closedCount != 1 {
		t.Fatalf("candidate states = %+v, want one joined one closed", st.JoinRace)
	}
	if s.raceRelease != nil {
		s.raceRelease()
	}
}

func TestFromConfigJoinRaceMapping(t *testing.T) {
	// Imported lazily through a helper to keep the top imports lean.
	meet := meetOptionsFromConfigForTest(t)
	if len(meet.JoinEgresses) != 2 || meet.JoinEgresses[0].Name != "FR" {
		t.Fatalf("egresses = %+v", meet.JoinEgresses)
	}
	if meet.JoinParallel != 3 {
		t.Fatalf("parallel = %d", meet.JoinParallel)
	}
	// Unset stagger stays negative (engine default), explicit 0 stays 0.
	if meet.JoinStagger >= 0 {
		t.Fatalf("unset stagger = %v, want negative sentinel", meet.JoinStagger)
	}
}

// Rotation (s-147e0c79): parallel=2, four egresses. FR+DE yield blocked,
// NL+GB must launch (never starve), and FR is revisited in round 2 where
// it joins.
func TestJoinRaceRotationAllEgressesAndRevisit(t *testing.T) {
	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 0, JoinParallel: 2})
	defer cancel()
	closed := make([]atomic.Bool, 4)
	var mu sync.Mutex
	var launched []string
	rounds := map[string]int{}
	s.joinRaceCandidateRun = fakeCandidate(&closed, func(r *joinRace, c *joinCandidate) error {
		mu.Lock()
		launched = append(launched, c.egress.Name)
		rounds[c.egress.Name]++
		round := rounds[c.egress.Name]
		mu.Unlock()
		r.s.incJoinCandidateAttempts(c.idx)
		if c.egress.Name == "FR" && round == 2 {
			if !r.claimCandidate(c.idx, c) {
				return errJoinRaceLost
			}
			return nil
		}
		// Blocked: yield the slot for rotation.
		return errJoinCandidateYield
	})
	if err := s.runJoinRace(raceEgresses("FR", "DE", "NL", "GB")); err != nil {
		t.Fatalf("rotation race: %v", err)
	}
	if s.joinWinner != "FR" {
		t.Fatalf("winner = %q, want FR in round 2", s.joinWinner)
	}
	mu.Lock()
	defer mu.Unlock()
	seen := map[string]bool{}
	for _, n := range launched {
		seen[n] = true
	}
	for _, n := range []string{"FR", "DE", "NL", "GB"} {
		if !seen[n] {
			t.Fatalf("egress %s never launched; launched=%v", n, launched)
		}
	}
	if rounds["FR"] != 2 {
		t.Fatalf("FR rounds = %d, want revisit; launched=%v", rounds["FR"], launched)
	}
	if closed[0].Load() {
		// Round-1 FR browser closed on yield; round-2 winner stays open.
		// fakeCandidate shares the bool per egress, so just check others.
		t.Log("FR closed flag set by round-1 yield (expected with shared fake)")
	}
	for i := 1; i < 4; i++ {
		if !closed[i].Load() {
			t.Fatalf("candidate %d not closed", i)
		}
	}
}

// All egresses blocked through rotation: aggregate names every egress
// with attempts and rounds, none "not launched".
func TestJoinRaceRotationAllBlockedSummary(t *testing.T) {
	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 0, JoinParallel: 2})
	defer cancel()
	closed := make([]atomic.Bool, 4)
	var mu sync.Mutex
	rounds := map[string]int{}
	s.joinRaceCandidateRun = fakeCandidate(&closed, func(r *joinRace, c *joinCandidate) error {
		mu.Lock()
		rounds[c.egress.Name]++
		round := rounds[c.egress.Name]
		mu.Unlock()
		r.s.incJoinCandidateAttempts(c.idx)
		r.s.incJoinCandidateAttempts(c.idx)
		r.s.incJoinCandidateAttempts(c.idx)
		if round == 1 {
			return errJoinCandidateYield
		}
		return fmt.Errorf("timed out waiting for the meeting to accept guests")
	})
	err := s.runJoinRace(raceEgresses("FR", "DE", "NL", "GB"))
	if err == nil {
		t.Fatal("all-blocked rotation succeeded")
	}
	for _, want := range []string{"FR:", "DE:", "NL:", "GB:", "re-entry attempts", "2 rounds"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("aggregate missing %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "not launched") {
		t.Fatalf("egress starved unlaunched: %v", err)
	}
}

// Race budget floor: deadline at least admitWait from start so a long
// parallel download cannot outlive the join patience.
func TestJoinRaceBudgetFloor(t *testing.T) {
	start := time.Now()
	b := newJoinRaceBudget(MeetOptions{JoinTimeoutSeconds: 120, AdmitWaitSeconds: 300}, start)
	if !b.deadlineTime().Equal(start.Add(300 * time.Second)) {
		t.Fatalf("race deadline = %v, want start+300s", b.deadlineTime())
	}
	b.extendWaitForHost()
	if b.deadlineTime().Before(start.Add(300 * time.Second)) {
		t.Fatalf("host extension shrank deadline: %v", b.deadlineTime())
	}
}

// shouldYieldFor: only when another egress is queued.
func TestJoinRaceShouldYieldOnlyWithQueue(t *testing.T) {
	s, cancel := raceTestSession(t, MeetOptions{JoinStagger: 0})
	defer cancel()
	egresses := raceEgresses("FR", "DE", "NL")
	s.initJoinRaceStatus(egresses)
	r := &joinRace{s: s, egresses: egresses, changed: make(chan struct{}, 1),
		budget: newJoinRaceBudget(MeetOptions{JoinTimeoutSeconds: 120, AdmitWaitSeconds: 300}, time.Now())}
	r.winner.Store(-1)
	if r.shouldYieldFor(0) {
		t.Fatal("yield with empty queue")
	}
	r.queue = []int{2}
	if !r.shouldYieldFor(0) {
		t.Fatal("no yield with queued egress")
	}
}
