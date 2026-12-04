package media

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Result is what a successful download gives back to the engine.
type Result struct {
	// URL is the loopback URL the media tab should load.
	URL string
	// Path is the absolute local path of the managed file.
	Path string
	// ContentType sniffed at fetch time.
	ContentType string
	// Bytes on disk.
	Bytes int64
	// ExpiresAt is the absolute deadline after which the file MUST be gone
	// unless an active session still holds a lease on it. The TTL is an
	// orphan-reclamation policy, not a hard cut-off for playback: a session
	// that is still streaming keeps its file alive for as long as it owns it.
	ExpiresAt time.Time
	// ID of the entry (also the file stem).
	ID string
	// FetchedVia names the backend that produced the file ("http" | "yt-dlp"
	// | "yt-dlp+ffmpeg").
	FetchedVia string
	// Transcoded reports whether ffmpeg produced the final file.
	Transcoded bool
	// Selected is what the extractor actually chose (yt-dlp sources).
	// Zero value = not reported: direct HTTP fetches have no format ladder.
	Selected SelectedFormat
	// Subtitle is the fetched caption track, served over loopback. nil when
	// none was requested or the track was unavailable (never fatal).
	Subtitle *Subtitle
}

// ErrDisabled means the feature is off; callers must keep Browser mode.
var ErrDisabled = errors.New("download & stream is disabled")

// ErrUnsupported means the link is not fetchable as media (pages, unknown
// types); callers fall back or fail, never retry forever.
var ErrUnsupported = errors.New("media is not downloadable")

// ErrMissingTool means an optional backend binary is absent. Distinct from a
// generic failure so the UI can tell the operator what to install without
// breaking Browser mode.
type ErrMissingTool struct{ Name, Path, Hint string }

func (e *ErrMissingTool) Error() string {
	return fmt.Sprintf("optional dependency %s is not available (looked for %s): %s", e.Name, e.Path, e.Hint)
}
func (e *ErrMissingTool) Unwrap() error { return ErrUnsupported }

// Logger is the minimal logging surface (mirrors engine.Logger).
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

// Manager owns downloads, their manifest and their expiry. It is safe for
// concurrent use; the engine constructs one per process.
type Manager struct {
	opts Options
	log  Logger

	entries *entryStore

	// gate bounds concurrent downloads (MaxConcurrent).
	gate chan struct{}
	// gateMu protects gate construction for the zero-value case.
	gateMu sync.Mutex

	client *http.Client
	// fileServer serves managed files over loopback HTTP.
	fileServer *fileServer
	// progress fans download progress events to subscribers.
	progress *progressBus
	// lookupFn overrides DNS resolution (tests). nil = net.LookupIP.
	lookupFn func(string) ([]net.IP, error)
	// ytdlpFn/ffmpegFn override the subprocess invocation (tests).
	ytdlpFn  func(ctx context.Context, args []string) ([]byte, []byte, error)
	ffmpegFn func(ctx context.Context, args []string) ([]byte, []byte, error)
	// ytdlpCaps is the installed yt-dlp's reported YouTube client support.
	// nil means "not probed yet"; the argv then carries the documented client
	// ladder unchanged. Filled lazily by fetchYTDLP so a Manager built for a
	// unit test (or one whose yt-dlp is absent) never pays for a probe.
	ytdlpCaps *ytdlpClientCapabilities
	// ytdlpCapsProbe overrides the capability probe (tests).
	ytdlpCapsProbe func(ctx context.Context, bin string) *ytdlpClientCapabilities
	// ytdlpVersionProbe overrides the version probe the capability probe
	// falls back to when yt-dlp no longer supports --list-extractor-args
	// (tests). nil = run `yt-dlp --version` for real.
	ytdlpVersionProbe func(ctx context.Context, bin string) string
	// ytdlpCapsOnce makes the capability probe run exactly once per manager.
	ytdlpCapsOnce sync.Once
	// retryDelay overrides the sleep between yt-dlp attempts (tests).
	retryDelay func(attempt int) time.Duration
	// inspect cache: derived format metadata with explicit expiry. It holds
	// heights/codec names, never signed URLs or media bytes.
	inspectMu    sync.Mutex
	inspectCache map[string]inspectCacheEntry

	// janitorOnce guards janitor startup; stopMu guards the stop channel
	// itself: Start's goroutine reads stopJanitor while Stop closes it, and
	// those two must not race (the -race detector caught them sharing the
	// field without synchronization).
	janitorOnce sync.Once
	stopMu      sync.Mutex
	stopJanitor chan struct{}

	// diskFree returns the bytes free on the download filesystem. Overridable
	// in tests.
	diskFree func(path string) (int64, bool)

	// blockedEgresses records proxies a source refused (see
	// MarkEgressBlocked), mapping proxy -> deadline after which the entry
	// expires. blockedMu guards only this map. The deadline is computed via
	// egressNow (time.Now in production) so tests can advance the clock.
	blockedMu       sync.Mutex
	blockedEgresses map[string]time.Time
	// egressNow overrides the wall clock the blocked-egress registry uses.
	// nil (the zero value) means time.Now. Test seam only.
	egressNow func() time.Time

	mu       sync.Mutex
	inflight map[string]struct{}

	// leases pins downloaded files to the sessions still using them. The
	// TTL stays an orphan-reclamation policy: an entry whose deadline has
	// passed is only deleted when no lease holds it, so a long video (or a
	// paused stream) survives its own one-hour cap while the owning session
	// is alive. Leases are in-memory only, so a restart never inherits a
	// pin and the startup sweep still reclaims stale files.
	leases map[string]map[string]time.Time // entryID -> {ownerID: acquiredAt}
}

// NewManager builds the download manager. The returned manager shares one
// HTTP client whose dialer enforces the SSRF destination gate at connect
// time, so even a DNS rebinding between the pre-flight resolve in
// ValidateResolvedDestination and the actual connect cannot reach a private
// address: the pre-flight validates the host's current records, the dialer
// validates the address it actually dials.
func NewManager(opts Options, log Logger) (*Manager, error) {
	if log == nil {
		log = noopLogger{}
	}
	if !opts.Enabled {
		return &Manager{opts: opts, log: log, entries: newEntryStore(opts.Dir)}, nil
	}
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	m := &Manager{
		opts:     opts,
		log:      log,
		entries:  newEntryStore(opts.Dir),
		inflight: map[string]struct{}{},
		leases:   map[string]map[string]time.Time{},
	}
	// SSRF gate at the dial layer: the same IsBlockedIP verdict the pre-flight
	// resolve applies, enforced again on the address the transport actually
	// connects to. Passing nil here (the historical behaviour) left the
	// download connection itself unguarded, so a host whose DNS crossed into
	// a private range between the resolve and the connect — or a multi-IP
	// host — could reach the loopback/link-local/cloud-metadata ranges.
	m.client = clientWithDialer(opts.HTTPTimeout, m.dialGate)
	if err := m.entries.load(); err != nil {
		log.Warnf("[PIPELINE:download] cannot read manifest: %v", err)
	}
	m.client.CheckRedirect = m.checkRedirect
	m.fileServer = newFileServer()
	m.progress = newProgressBus()
	if m.diskFree == nil {
		m.diskFree = diskFreeBytes
	}
	return m, nil
}

// Opts returns a copy of the options.
func (m *Manager) Opts() Options { return m.opts }

// dialGate is the SSRF verdict for the HTTP client's DialContext: it
// inspects the address the transport is about to connect to and refuses
// every blocked range (loopback, link-local, private, cloud metadata,
// CGNAT, non-routable). It runs on the resolved address at connect time,
// so it closes the gap between the pre-flight DNS check and the actual
// connection — including DNS rebinding and hosts with mixed records.
//
// A hostname that cannot be parsed as an IP is resolved through m.resolver
// (the same overridable lookup the pre-flight uses) and every address it
// yields must be public; an unresolvable or all-private host is refused
// rather than dialed.
func (m *Manager) dialGate(network, addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		return !IsBlockedIP(ip)
	}
	ips, err := m.resolver()(host)
	if err != nil || len(ips) == 0 {
		return false
	}
	for _, ip := range ips {
		if ip == nil || IsBlockedIP(ip) {
			return false
		}
	}
	return true
}

// SetTTL overrides the expiry lifetime. Test seam: production reads the TTL
// from the config (default one hour) and never changes it at runtime.
func (m *Manager) SetTTL(d time.Duration) { m.opts.TTL = d }

// ---- active-media leases ---------------------------------------------------

// Lease pins a downloaded file to one owner (a session id) so the TTL cannot
// delete it while that owner is still streaming it. Leases are advisory pins,
// not hard ownership: Remove(entryID) still deletes immediately, and a lease
// never resurrects a file that was already deleted.
//
// The TTL stays an orphan-cleanup policy: a file whose deadline passed is only
// reclaimed when no lease holds it, so a long video (or a paused stream) stays
// playable for the whole owning session regardless of duration or elapsed
// time. Acquiring a lease on an unknown or already-expired-and-deleted entry
// is a no-op that returns false, so callers never need to special-case a race
// between the janitor and the adoption path.
//
// Leases live in memory only. A process restart drops every pin, which is what
// keeps crash recovery honest: stale leases must not protect orphaned files.
func (m *Manager) Lease(entryID, owner string) bool {
	if m == nil || !m.opts.Enabled {
		return false
	}
	entryID = strings.TrimSpace(entryID)
	owner = strings.TrimSpace(owner)
	if entryID == "" || owner == "" {
		return false
	}
	if _, ok := m.entries.Get(entryID); !ok {
		return false // nothing to pin (already reaped or never tracked)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.leases == nil {
		m.leases = map[string]map[string]time.Time{}
	}
	owners, ok := m.leases[entryID]
	if !ok {
		owners = map[string]time.Time{}
		m.leases[entryID] = owners
	}
	if _, exists := owners[owner]; exists {
		return true // idempotent renewal
	}
	owners[owner] = time.Now()
	m.log.Infof("[PIPELINE:download] %s: leased to %s (TTL-deferred while in use)", entryID, owner)
	return true
}

// Release drops one owner's lease and, when the entry's deadline has already
// passed and no lease holds it, deletes the file at once: a media switch is
// a prompt cleanup, not a deferred one. A file that is still fresh is left to
// the janitor, which reclaims it at the deadline. Returns true when the file
// was actually removed from disk.
func (m *Manager) Release(entryID, owner string) bool {
	if m == nil || !m.opts.Enabled {
		return false
	}
	entryID = strings.TrimSpace(entryID)
	owner = strings.TrimSpace(owner)
	if entryID == "" || owner == "" {
		return false
	}
	m.mu.Lock()
	if owners, ok := m.leases[entryID]; ok {
		delete(owners, owner)
		if len(owners) == 0 {
			delete(m.leases, entryID)
		}
	}
	m.mu.Unlock()
	return m.releaseExpiredUnleased(entryID, "lease released")
}

// ReleaseAndDelete drops one owner's lease and deletes the file immediately
// unless another owner still holds it. This is the session-lifecycle path
// (stop, close, switch media): the file must not survive an explicit teardown,
// but it must not vanish under a second session that shares the entry either.
// Returns true when the file was actually removed from disk.
func (m *Manager) ReleaseAndDelete(entryID, owner string) bool {
	if m == nil || !m.opts.Enabled {
		return false
	}
	entryID = strings.TrimSpace(entryID)
	owner = strings.TrimSpace(owner)
	if entryID == "" || owner == "" {
		return false
	}
	if _, ok := m.entries.Get(entryID); !ok {
		// Nothing tracked: nothing to release, and nothing to delete. Report
		// no-removal so the caller's "freed" log line is honest.
		return false
	}
	m.mu.Lock()
	if owners, ok := m.leases[entryID]; ok {
		delete(owners, owner)
		if len(owners) == 0 {
			delete(m.leases, entryID)
		}
	}
	remaining := 0
	if owners, ok := m.leases[entryID]; ok {
		remaining = len(owners)
	}
	m.mu.Unlock()
	if remaining > 0 {
		m.log.Infof("[PIPELINE:download] %s: retained, %d other lease(s) still active", entryID, remaining)
		return false
	}
	return m.deleteEntryNow(entryID, "session stop or close") == nil
}

// LeaseOwners returns the owners currently holding a lease on entryID. It is
// diagnostics surface for the dashboard and tests; an empty slice means the
// entry is unpinned (or unknown).
func (m *Manager) LeaseOwners(entryID string) []string {
	if m == nil || !m.opts.Enabled {
		return nil
	}
	entryID = strings.TrimSpace(entryID)
	m.mu.Lock()
	defer m.mu.Unlock()
	owners, ok := m.leases[entryID]
	if !ok {
		return nil
	}
	out := make([]string, 0, len(owners))
	for owner := range owners {
		out = append(out, owner)
	}
	sort.Strings(out)
	return out
}

// leased reports whether any session still pins entryID. Caller must be
// prepared for the answer to change immediately after the call: the check is
// only a decision input, never a guarantee about a subsequent operation.
func (m *Manager) leased(entryID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	owners, ok := m.leases[entryID]
	return ok && len(owners) > 0
}

// releaseExpiredUnleased deletes one entry when its deadline has passed and
// no lease holds it. Returns true when a file was removed.
func (m *Manager) releaseExpiredUnleased(entryID, why string) bool {
	if m.leased(entryID) {
		return false
	}
	entry, ok := m.entries.Get(entryID)
	if !ok {
		return false
	}
	if !entry.Expired(time.Now()) {
		return false // fresh: the janitor handles it at the deadline
	}
	if m.deleteEntryNow(entryID, why) == nil {
		return true
	}
	return false
}

// deleteEntryNow removes the manifest entry and its file unconditionally. It
// is the shared "explicit cleanup" path behind Remove, ReleaseAndDelete and
// the janitor.
func (m *Manager) deleteEntryNow(entryID, why string) error {
	if _, ok := m.entries.Get(entryID); !ok {
		// Not tracked: still sweep per-id residue so a crashed adoption cannot
		// leave the file behind with a dangling lease.
		m.sweepIDFiles(entryID)
		m.mu.Lock()
		delete(m.leases, entryID)
		m.mu.Unlock()
		return nil
	}
	removed, err := m.entries.RemoveIf(func(e Entry) bool { return e.ID == entryID })
	if err != nil {
		m.log.Warnf("[PIPELINE:download] release %s: cannot persist manifest: %v", entryID, err)
	}
	for _, e := range removed {
		m.deleteManaged(e.Path, why)
	}
	m.sweepIDFiles(entryID)
	m.mu.Lock()
	delete(m.leases, entryID)
	m.mu.Unlock()
	return nil
}

// Enabled reports whether downloads are on.
func (m *Manager) Enabled() bool { return m.opts.Enabled }

// egressBlockTTL is how long a refused egress stays "blocked". YouTube's
// per-IP bot check is long-lived for a static datacenter route, but a rotating
// egress (Tor, a rotating residential pool) lands on a fresh IP on the next
// run: a single mid-transfer 403 is NOT proof that the whole proxy is dead.
// The TTL is the compromise — long enough that a session avoids a route that
// just lost seconds ago, short enough that a rotating egress is usable again
// on the next session. 10 minutes is roughly the horizon of one session's
// download attempts, which is exactly what the registry exists to protect.
const egressBlockTTL = 10 * time.Minute

// egressClock returns the wall clock the registry runs on: the test seam when
// one is installed, otherwise time.Now.
func (m *Manager) egressClock() time.Time {
	if m.egressNow != nil {
		return m.egressNow()
	}
	return time.Now()
}

// MarkEgressBlocked records that YouTube (or any source) refused an egress:
// every failure classified egress-shaped by proxyBlocked() is reported here so
// the engine can stop launching the media browser through a route the source
// has already rejected. The set is advisory, not a gate: a "blocked" marking
// only steers the browser to a different proxy, it never disables the manager.
// Entries expire after egressBlockTTL, so a rotating egress that lost one
// circuit is usable again later instead of being permanently retired.
func (m *Manager) MarkEgressBlocked(proxy string) {
	if m == nil {
		return
	}
	p := strings.TrimSpace(proxy)
	if p == "" || strings.EqualFold(p, "direct") || strings.EqualFold(p, "direct://") {
		p = "direct"
	}
	now := m.egressClock()
	m.blockedMu.Lock()
	defer m.blockedMu.Unlock()
	if m.blockedEgresses == nil {
		m.blockedEgresses = make(map[string]time.Time, 8)
	}
	if until, ok := m.blockedEgresses[p]; ok && until.After(now) {
		return // already marked and the mark is still live
	}
	m.blockedEgresses[p] = now.Add(egressBlockTTL)
	m.log.Warnf("[PIPELINE:download] egress %s marked blocked by the source for %s; the media browser will avoid it", p, egressBlockTTL)
}

// EgressBlocked reports whether MarkEgressBlocked recorded a refusal for this
// proxy. The empty string (a direct connection) is never reported as blocked:
// there is no alternative to "direct", so the caller must keep the answer
// meaningful rather than failing closed on a nil proxy.
func (m *Manager) EgressBlocked(proxy string) bool {
	if m == nil {
		return false
	}
	p := strings.TrimSpace(proxy)
	if p == "" || strings.EqualFold(p, "direct") || strings.EqualFold(p, "direct://") {
		p = "direct"
	}
	m.blockedMu.Lock()
	defer m.blockedMu.Unlock()
	until, ok := m.blockedEgresses[p]
	if !ok {
		return false
	}
	if !m.egressClock().Before(until) {
		// An expired mark means the route may be usable again (a rotating
		// egress has long since moved to a different IP). Drop it so the
		// snapshot and the lookup agree, and so the map cannot grow forever.
		delete(m.blockedEgresses, p)
		return false
	}
	return true
}

// BlockedEgresses returns a snapshot of the proxies the sources refused. The
// engine uses it to report which routes lost; ordering is not stable. Returns
// nil when nothing was ever marked, so len()==0 is the reliable emptiness test.
func (m *Manager) BlockedEgresses() []string {
	if m == nil {
		return nil
	}
	now := m.egressClock()
	m.blockedMu.Lock()
	defer m.blockedMu.Unlock()
	if len(m.blockedEgresses) == 0 {
		return nil
	}
	out := make([]string, 0, len(m.blockedEgresses))
	for p, until := range m.blockedEgresses {
		if now.Before(until) {
			out = append(out, p)
		}
	}
	return out
}

// gateSlot returns the concurrency semaphore, creating it lazily.
func (m *Manager) gateSlot() chan struct{} {
	m.gateMu.Lock()
	defer m.gateMu.Unlock()
	if m.gate == nil {
		n := m.opts.MaxConcurrent
		if n <= 0 {
			n = 1
		}
		if n > 8 {
			n = 8
		}
		m.gate = make(chan struct{}, n)
	}
	return m.gate
}

// SubscribeProgress registers a listener for download progress events. The
// returned function unsubscribes. Never blocks the download path.
func (m *Manager) SubscribeProgress(fn func(Progress)) func() {
	if m.progress == nil {
		return func() {}
	}
	return m.progress.subscribe(fn)
}

// reportProgress publishes one event. Total is zero when unknown.
func (m *Manager) reportProgress(p Progress) {
	if m.progress == nil {
		return
	}
	m.progress.notify(p)
}

// acquireSlot takes one concurrency slot and returns a releaser. It blocks
// until a slot is free: bounded parallelism, no queue explosion.
func (m *Manager) acquireSlot() func() {
	g := m.gateSlot()
	g <- struct{}{}
	return func() { <-g }
}

// YTDLP returns the effective yt-dlp path. An explicit operator setting wins
// (reported as available even when it does not exist, so the failure names the
// configured path); otherwise the PATH is searched.
func (m *Manager) YTDLP() (string, bool) {
	if p := strings.TrimSpace(m.opts.YTDLPPath); p != "" {
		return p, true
	}
	path, err := exec.LookPath("yt-dlp")
	return path, err == nil
}

// SetYTDLPFnForTest overrides the yt-dlp subprocess for tests outside this
// package (bot-level fixtures). Passing fn == nil restores the real runner.
func (m *Manager) SetYTDLPFnForTest(fn func(ctx context.Context, args []string) ([]byte, []byte, error)) {
	m.ytdlpFn = fn
}

// FFmpeg returns the effective ffmpeg path (explicit config, then PATH).
func (m *Manager) FFmpeg() (string, bool) {
	if p := strings.TrimSpace(m.opts.FFmpegPath); p != "" {
		if path, err := exec.LookPath(p); err == nil {
			return path, true
		}
	}
	path, err := exec.LookPath("ffmpeg")
	return path, err == nil
}

// Start launches the expiry janitor and performs the startup sweep. It is
// idempotent.
func (m *Manager) Start(ctx context.Context) {
	if !m.opts.Enabled {
		return
	}
	// Startup sweep FIRST: expired files must be gone before the first
	// download can land, regardless of what the janitor ticker does next.
	if swept := m.Sweep(context.Background()); swept > 0 {
		m.log.Infof("[PIPELINE:download] startup sweep removed %d expired file(s)", swept)
	}
	m.janitorOnce.Do(func() {
		m.stopJanitor = make(chan struct{})
		go m.janitorLoop(ctx)
	})
}

// Stop ends the janitor. Downloads in flight are cancelled by their own ctx.
func (m *Manager) Stop() {
	m.janitorOnce.Do(func() {}) // never start after a stop
	m.stopMu.Lock()
	defer m.stopMu.Unlock()
	if m.stopJanitor != nil {
		close(m.stopJanitor)
		m.stopJanitor = nil
	}
}

// Close stops the janitor and the loopback file server.
func (m *Manager) Close() {
	m.Stop()
	if m.fileServer != nil {
		m.fileServer.close()
	}
}

// janitorInterval picks the sweep cadence: at least three sweeps per TTL, so
// expiry always lands within the mandate even if one sweep is delayed.
func janitorInterval(ttl time.Duration) time.Duration {
	d := ttl / 3
	if d < 30*time.Second {
		d = 30 * time.Second
	}
	if d > 10*time.Minute {
		d = 10 * time.Minute
	}
	return d
}

// janitorLoop removes expired files on a ticker until Stop or ctx cancel.
func (m *Manager) janitorLoop(ctx context.Context) {
	m.stopMu.Lock()
	stop := m.stopJanitor
	m.stopMu.Unlock()
	if stop == nil { // Stop already ran
		return
	}
	t := time.NewTicker(janitorInterval(m.opts.TTL))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-t.C:
			if n := m.Sweep(ctx); n > 0 {
				m.log.Infof("[PIPELINE:download] janitor removed %d expired file(s)", n)
			}
		}
	}
}

func (m *Manager) markInflight(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inflight[id] = struct{}{}
}

func (m *Manager) clearInflight(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.inflight, id)
}

// Remove deletes a managed download immediately: deletes the file from disk,
// unregisters it from the loopback file server, and drops it from the manifest.
// Also sweeps any residual temporary or transcoded files for that id or matching
// generation prefix (e.g. id-g1, id-x).
//
// A session teardown that must not destroy a file another session still owns
// goes through ReleaseAndDelete instead; Remove is the unconditional admin
// path and always wins over a lease.
func (m *Manager) Remove(id string) error {
	if m == nil || !m.opts.Enabled {
		return nil
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	if err := m.entries.load(); err != nil {
		m.log.Warnf("[PIPELINE:download] remove %s: cannot read manifest: %v", id, err)
	}
	removed, err := m.entries.RemoveIf(func(e Entry) bool {
		return e.ID == id || strings.HasPrefix(e.ID, id+"-") || strings.HasPrefix(e.ID, id+".") || (len(id) > 4 && strings.Contains(e.ID, id))
	})
	if err != nil {
		m.log.Warnf("[PIPELINE:download] remove %s: cannot persist manifest: %v", id, err)
	}
	for _, entry := range removed {
		m.deleteManaged(entry.Path, "session stop or close")
	}
	m.sweepIDFiles(id)
	m.mu.Lock()
	for eid := range m.leases {
		if eid == id || strings.HasPrefix(eid, id+"-") || strings.HasPrefix(eid, id+".") || (len(id) > 4 && strings.Contains(eid, id)) {
			delete(m.leases, eid)
		}
	}
	m.mu.Unlock()
	return nil
}

// RemoveSessionFiles deletes every managed entry (and file) whose id belongs
// to the session id stem prefix, EXCEPT the entry keepID and its sidecars.
// It is the "only the currently-playing media stays on disk" guarantee for a
// video switch: after the new track is adopted, everything the session
// downloaded earlier — superseded generations, their subtitle sidecars, and
// any residue Remove() would have missed — is freed at once, instead of
// waiting for the TTL janitor. The keep entry is never touched, so the file
// currently playing cannot be deleted by its own switch. Returns how many
// managed entries were removed.
func (m *Manager) RemoveSessionFiles(prefix, keepID string) int {
	if m == nil || !m.opts.Enabled {
		return 0
	}
	prefix = strings.TrimSpace(prefix)
	keepID = strings.TrimSpace(keepID)
	if prefix == "" {
		return 0
	}
	if err := m.entries.load(); err != nil {
		m.log.Warnf("[PIPELINE:download] remove session files %s: cannot read manifest: %v", prefix, err)
	}
	keep := func(id string) bool {
		if keepID == "" {
			return false
		}
		return id == keepID || strings.HasPrefix(id, keepID+"-") || strings.HasPrefix(id, keepID+".")
	}
	belongs := func(id string) bool {
		return id == prefix || strings.HasPrefix(id, prefix+"-") || strings.HasPrefix(id, prefix+".")
	}
	// The keep file's on-disk name (for the residue sweep below): the
	// manifest entry's basename when known, else the id-prefix rule.
	keepName := ""
	if keepID != "" {
		if e, ok := m.entries.Get(keepID); ok {
			keepName = filepath.Base(e.Path)
		}
	}
	removed, err := m.entries.RemoveIf(func(e Entry) bool {
		return belongs(e.ID) && !keep(e.ID)
	})
	if err != nil {
		m.log.Warnf("[PIPELINE:download] remove session files %s: cannot persist manifest: %v", prefix, err)
	}
	n := len(removed)
	for _, entry := range removed {
		// Best-effort: the file may already be gone (a sibling entry's
		// residue sweep deletes "<id>-*" names, which covers sidecars).
		m.deleteManaged(entry.Path, "switch media: only current media stays")
		// NOTE: no sweepIDFiles(entry.ID) here — a per-entry sweep
		// matches by NAME prefix, and the session's base id is a prefix
		// of every generation id ("ses-<id>" vs "ses-<id>-g3"), so
		// sweeping the old entry would delete the NEW file the switch
		// just adopted. The directory sweep below covers the same
		// residue with the keep exclusion.
	}
	// Untracked residue for the whole session stem (a crashed or superseded
	// download that never reached the manifest). The sweep is name-based,
	// so the keep file is excluded by exact name and by id prefix — a raw
	// sweepIDFiles(prefix) would delete it, because the keep file's name
	// starts with "<prefix>-".
	if ents, err := os.ReadDir(m.opts.Dir); err == nil {
		for _, ent := range ents {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if name == manifestName || name == manifestName+".tmp" || strings.HasPrefix(name, manifestName+".corrupt") {
				continue
			}
			// Keep exclusion: the current file, its sidecars, and any
			// temp artifact of the current download. The Contains rule
			// applies only to .tmp names (the id is embedded mid-name
			// there); regular files use the prefix rule, so generation
			// "g11" is never mistaken for the keep generation "g1".
			if keepName != "" && name == keepName {
				continue
			}
			if keepID != "" && (strings.HasPrefix(name, keepID+"-") || strings.HasPrefix(name, keepID+".") ||
				(strings.HasPrefix(name, ".tmp-") && strings.Contains(name, keepID))) {
				continue
			}
			// Session residue: a file of this session stem, or a fetch
			// temp file (.tmp-<id>-*) of this session.
			isSessionFile := strings.HasPrefix(name, prefix+"-") || strings.HasPrefix(name, prefix+".")
			isSessionTmp := strings.HasPrefix(name, ".tmp-") && strings.Contains(name, prefix)
			if !isSessionFile && !isSessionTmp {
				continue
			}
			m.deleteManaged(filepath.Join(m.opts.Dir, name), "switch media: session residue")
		}
	}
	return n
}

// RegisterLocal registers an already-downloaded file (one that did not come
// through Download — e.g. a file ingested from Telegram through the Bot API)
// with the manifest and the loopback file server, and returns the loopback
// URL the media tab should load.
//
// The path must already be inside the managed directory: the caller copies
// the file there first, so the janitor's ownership and TTL rules apply
// unchanged. Registering is idempotent for an ID; re-registering the same ID
// replaces the entry (and its token, which expires with the old one).
func (m *Manager) RegisterLocal(id, path, source, contentType string, bytes int64) (string, error) {
	if m == nil || !m.opts.Enabled {
		return "", ErrDisabled
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return "", fmt.Errorf("register local: empty id")
	}
	if strings.TrimSpace(path) == "" {
		return "", fmt.Errorf("register local: empty path")
	}
	// The file must live in the managed directory: the janitor only deletes
	// paths it owns, and a path outside Dir would be served but never swept.
	if !strings.HasPrefix(path, m.opts.Dir) {
		return "", fmt.Errorf("register local: %s is outside the managed directory %s", path, m.opts.Dir)
	}
	if _, err := os.Stat(path); err != nil {
		return "", fmt.Errorf("register local: %w", err)
	}
	now := time.Now()
	entry := Entry{
		ID:          id,
		Path:        path,
		URL:         source,
		Kind:        "direct",
		ContentType: contentType,
		Bytes:       bytes,
		FetchedAt:   now,
		ExpiresAt:   now.Add(m.opts.TTL),
	}
	if err := m.entries.Add(entry); err != nil {
		m.log.Warnf("[PIPELINE:download] %s: cannot persist manifest: %v", id, err)
	}
	m.log.Infof("[PIPELINE:download] %s: registered local file (%s, expires in %s)", id, humanBytes(bytes), m.opts.TTL)
	return m.localURL(entry), nil
}

// FindByURL looks up a managed entry by its loopback URL. The engine uses it
// to recognize a session whose media is already a local file (a
// Telegram-ingested attachment) so it does not "download" its own loopback
// URL. Returns the entry and true when found, Entry{} and false otherwise.
func (m *Manager) FindByURL(url string) (Entry, bool) {
	if m == nil || !m.opts.Enabled {
		return Entry{}, false
	}
	url = strings.TrimSpace(url)
	if url == "" {
		return Entry{}, false
	}
	// The loopback URL carries an unguessable token; only the file server can
	// resolve it back to a path.
	path := m.fileServer.pathOf(url)
	if path == "" {
		return Entry{}, false
	}
	if err := m.entries.load(); err != nil {
		m.log.Warnf("[PIPELINE:download] find by url: cannot read manifest: %v", err)
		return Entry{}, false
	}
	for _, e := range m.entries.All() {
		if e.Path == path {
			return e, true
		}
	}
	return Entry{}, false
}

// Sweep deletes every expired entry and its file. It runs on the janitor
// ticker, on startup and on demand; it is also the crash-recovery path. It
// never deletes a file outside the managed directory and never throws.
//
// An entry whose deadline passed is skipped while at least one lease holds
// it: the TTL is an orphan-cleanup policy, not a hard deadline that destroys
// media an active session is still playing. Leases are in-memory only, so a
// restart never inherits a pin and the startup sweep still reclaims stale
// files.
func (m *Manager) Sweep(ctx context.Context) int {
	if m == nil || !m.opts.Enabled {
		return 0
	}
	if err := m.entries.load(); err != nil {
		m.log.Warnf("[PIPELINE:download] sweep: cannot read manifest: %v", err)
		return 0
	}
	now := time.Now()
	pinned := 0
	removed, err := m.entries.RemoveIf(func(e Entry) bool {
		if !e.Expired(now) {
			return false
		}
		if m.leased(e.ID) {
			pinned++
			return false
		}
		return true
	})
	if err != nil {
		m.log.Warnf("[PIPELINE:download] sweep: cannot persist manifest: %v", err)
	}
	if pinned > 0 {
		m.log.Infof("[PIPELINE:download] janitor retained %d expired file(s) held by an active lease", pinned)
	}
	n := 0
	for _, e := range removed {
		if m.deleteManaged(e.Path, "expired") {
			n++
		}
	}
	// Partial downloads left by a crash or a cancel are nameless tmp files;
	// the manifest never lists them, so reap them separately.
	n += m.sweepTempFiles()
	// Orphaned files that are untracked by the manifest and not in flight.
	n += m.sweepOrphanFiles()
	return n
}

// sweepIDFiles removes any files in m.opts.Dir matching the given id stem
// (e.g. id.*, id-*, or containing id).
func (m *Manager) sweepIDFiles(id string) int {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(m.opts.Dir) == "" {
		return 0
	}
	ents, err := os.ReadDir(m.opts.Dir)
	if err != nil {
		return 0
	}
	// Never delete a file the manifest still tracks. The name rules below
	// are prefix/contains matches, and a session's base id is a prefix of
	// every generation id ("ses-<id>" vs "ses-<id>-g3"): sweeping the old
	// file after a switch used to delete the NEW file the switch had just
	// adopted, because its name contains the old id. A file whose entry
	// is still tracked belongs to a live playback (or another session) and
	// is never residue. The freed entry itself is already removed from
	// the manifest by the caller, so its own file stays untracked and is
	// still swept.
	if err := m.entries.load(); err != nil {
		m.log.Warnf("[PIPELINE:download] sweep id files %s: cannot read manifest: %v", id, err)
	}
	tracked := make(map[string]struct{})
	for _, e := range m.entries.All() {
		tracked[filepath.Clean(e.Path)] = struct{}{}
	}
	n := 0
	for _, ent := range ents {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, id+".") || strings.HasPrefix(name, id+"-") ||
			(strings.HasPrefix(name, ".tmp-") && strings.Contains(name, id)) ||
			(len(id) > 4 && strings.Contains(name, id)) {
			if _, ok := tracked[filepath.Join(m.opts.Dir, name)]; ok {
				continue
			}
			if m.deleteManaged(filepath.Join(m.opts.Dir, name), "sweep id files") {
				n++
			}
		}
	}
	return n
}

// sweepOrphanFiles removes unmanaged files in m.opts.Dir that are neither tracked
// in the manifest nor currently in flight.
func (m *Manager) sweepOrphanFiles() int {
	if strings.TrimSpace(m.opts.Dir) == "" {
		return 0
	}
	ents, err := os.ReadDir(m.opts.Dir)
	if err != nil {
		return 0
	}
	tracked := make(map[string]struct{})
	for _, e := range m.entries.All() {
		tracked[filepath.Clean(e.Path)] = struct{}{}
	}

	m.mu.Lock()
	inflightIDs := make(map[string]struct{}, len(m.inflight))
	for id := range m.inflight {
		inflightIDs[id] = struct{}{}
	}
	m.mu.Unlock()

	n := 0
	cutoff := time.Now().Add(-15 * time.Second)
	for _, ent := range ents {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if name == manifestName || name == manifestName+".tmp" || strings.HasPrefix(name, manifestName+".corrupt") {
			continue
		}
		if strings.HasPrefix(name, ".tmp-") {
			continue // handled by sweepTempFiles
		}
		fullPath := filepath.Clean(filepath.Join(m.opts.Dir, name))
		if _, ok := tracked[fullPath]; ok {
			continue
		}
		inFlight := false
		for id := range inflightIDs {
			if strings.HasPrefix(name, id+".") || strings.HasPrefix(name, id+"-") || (len(id) > 4 && strings.Contains(name, id)) {
				inFlight = true
				break
			}
		}
		if inFlight {
			continue
		}
		info, err := ent.Info()
		if err == nil && info.ModTime().After(cutoff) {
			continue
		}
		if m.deleteManaged(fullPath, "orphaned unmanaged file") {
			n++
		}
	}
	return n
}

// sweepTempFiles removes stale .tmp-* files older than the download timeout.
// They are the residue of a crashed or cancelled fetch; leaving them leaks
// disk without bound.
func (m *Manager) sweepTempFiles() int {
	ents, err := os.ReadDir(m.opts.Dir)
	if err != nil {
		return 0
	}
	n := 0
	cutoff := time.Now().Add(-2 * m.opts.Timeout)
	for _, ent := range ents {
		if ent.IsDir() || !strings.HasPrefix(ent.Name(), ".tmp-") {
			continue
		}
		info, err := ent.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue // still young: maybe an in-flight download
		}
		if m.deleteManaged(filepath.Join(m.opts.Dir, ent.Name()), "stale temp") {
			n++
		}
	}
	return n
}

// deleteManaged removes one path, but only after re-verifying it resolves
// inside the managed directory. Returns true when a file was actually removed.
func (m *Manager) deleteManaged(path, why string) bool {
	target, err := SecureDelete(m.opts.Dir, path)
	if err != nil {
		m.log.Warnf("[PIPELINE:download] refuse to delete %s (%s): %v", path, why, err)
		// A entry whose path is unsafe is dropped from the manifest anyway:
		// never keep a record pointing at a file the bot cannot manage.
		_, _ = m.entries.RemoveIf(func(e Entry) bool { return e.Path == path })
		return false
	}
	if err := os.Remove(target); err != nil {
		if os.IsNotExist(err) {
			m.fileServer.forget(path)
			return false // already gone: the outcome the caller wanted
		}
		m.log.Warnf("[PIPELINE:download] delete %s (%s): %v", target, why, err)
		return false
	}
	m.log.Infof("[PIPELINE:download] removed %s (%s)", target, why)
	m.fileServer.forget(path)
	return true
}

// diskFreeBytes reports free bytes on the filesystem holding path.
func diskFreeBytes(path string) (int64, bool) {
	free, _, ok := diskUsageBytes(path)
	if !ok {
		return 0, false
	}
	return int64(free), true
}

// Status reports the manager state for the health/dashboard surface.
type Status struct {
	Enabled         bool      `json:"enabled"`
	Dir             string    `json:"dir"`
	TTLMinutes      int       `json:"ttl_minutes"`
	MaxBytes        int64     `json:"max_bytes"`
	MaxConcurrent   int       `json:"max_concurrent"`
	ManagedFiles    int       `json:"managed_files"`
	ManagedBytes    int64     `json:"managed_bytes"`
	LeasedFiles     int       `json:"leased_files"`
	YTDLPAvailable  bool      `json:"ytdlp_available"`
	FFmpegAvailable bool      `json:"ffmpeg_available"`
	NextExpiry      time.Time `json:"next_expiry,omitempty"`
}

// Snapshot returns the current manager status.
func (m *Manager) Snapshot() Status {
	st := Status{
		Enabled:       m.opts.Enabled,
		Dir:           m.opts.Dir,
		TTLMinutes:    int(m.opts.TTL / time.Minute),
		MaxBytes:      m.opts.MaxBytes,
		MaxConcurrent: m.opts.MaxConcurrent,
	}
	if !m.opts.Enabled {
		return st
	}
	_, st.YTDLPAvailable = m.YTDLP()
	_, st.FFmpegAvailable = m.FFmpeg()
	// Leased entries are excluded from the expiry-queue bookkeeping: their
	// deadline no longer predicts removal, and reporting them as merely
	// "managed" would hide the fact that a session is keeping them alive.
	m.mu.Lock()
	leased := make(map[string]struct{}, len(m.leases))
	for id, owners := range m.leases {
		if len(owners) > 0 {
			leased[id] = struct{}{}
		}
	}
	m.mu.Unlock()
	st.LeasedFiles = len(leased)
	var next time.Time
	for _, e := range m.entries.All() {
		st.ManagedFiles++
		st.ManagedBytes += e.Bytes
		if _, ok := leased[e.ID]; ok {
			continue // held by an active session; no expiry until released
		}
		if next.IsZero() || e.ExpiresAt.Before(next) {
			next = e.ExpiresAt
		}
	}
	st.NextExpiry = next
	return st
}
