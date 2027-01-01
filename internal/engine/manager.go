// Package engine drives Chromium to join Google Meet and screen-share a media
// link. Everything is raw Go (rod/CDP) — no Selenium, no Python, no external
// automation service.
package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	mathrand "math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"

	mediateam "github.com/Opselon/TeleMeetBot/internal/media"
	"github.com/Opselon/TeleMeetBot/internal/netcap"
)

// BrowserConfig is the browser subset of the app configuration.
type BrowserConfig struct {
	Executable   string
	Headless     bool
	PerSession   bool
	Display      string
	WindowWidth  int
	WindowHeight int
	Lang         string
	ExtraArgs    []string
	UserAgent    string
	Proxy        string
	// MeetViaProxy, when true, stops bypassing the proxy for meet.google.com:
	// the meet tab's egress goes through Proxy too. Google serves its host
	// gate to datacenter IPs (Hetzner, live-probed 2026-11-10 — every entry
	// attempt refused even on open meetings), so an operator with a cleaner
	// egress (WARP/residential) can point the meet tab at it. Default false
	// keeps the historical split: media through the proxy, Meet direct.
	MeetViaProxy bool
	// GPU selects the compositing backend: "off" (software compositing,
	// default in headless — 6x less host CPU than SwiftShader for the same
	// frames), "swiftshader" (ANGLE/SwiftShader software GL) or "auto" (leave
	// the choice to Chromium, for real-GPU hosts).
	GPU string
	// CacheDir enables the persistent HTTP cache under this directory.
	// Empty disables it. Nothing session-specific (cookies, storage,
	// meeting state) is written there — only Chromium's HTTP cache.
	CacheDir string
	// WarmUp pre-launches one idle Chromium at manager start so the first
	// session skips the cold browser start.
	WarmUp bool
	// ProfileDir, when set, makes every session of ONE user reuse the same
	// Chromium user-data-dir under <ProfileDir>/<owner>/ instead of a fresh
	// temp profile. Cookies, storage and the Google sign-in then survive
	// across sessions, so Google's CDN and Meet see a browser with history
	// instead of a brand-new one. Empty keeps the historical per-session
	// throwaway profile. Same trust boundary as user-profiles/<tgid>/: one
	// directory per user, never shared.
	ProfileDir string
}

// MediaOptions is the media-side configuration.
type MediaOptions struct {
	DefaultVolume      int
	DefaultSpeed       float64
	Autoplay           bool
	MuteUntilConnected bool
	SeekStepSeconds    int
	DefaultAudioLang   string
	// SkipYouTubeAds enables the ad-skip monitor (default true when nil): the
	// engine presses YouTube's own "Skip ads" button the moment it becomes
	// available. It never blocks ads and never touches non-YouTube media.
	SkipYouTubeAds *bool

	// Download & Stream knobs. The engine only forwards them to the media
	// manager; enforcement lives in internal/media.
	DownloadEnabled    bool
	DownloadDir        string
	DownloadTTLMinutes int
	DownloadMaxSizeMB  int
	DownloadMinFreeMB  int
	DownloadTimeoutSec int
	DownloadConcurrent int
	DownloadYTDLP      string
	DownloadFFmpeg     string
	DownloadAllowXcode bool
	// DownloadProxy is the egress handed to yt-dlp/HTTP fetches. Empty
	// means direct; FromConfig falls back to browser.proxy so a VPS that
	// already proxies Chromium does not need a second setting.
	DownloadProxy string
	// DownloadFallbacks are the alternate egresses handed to yt-dlp after
	// the primary fails to extract a YouTube URL (YouTube rate-limits one
	// datacenter egress at the API layer: "Unable to download API page: N
	// bytes read (caused by <IncompleteRead>)"). Empty keeps the historical
	// single-proxy behaviour.
	DownloadFallbacks []string
	// MediaEgresses is the ordered list of every egress the media pipeline
	// may use (browser proxy first, then the download fallbacks). The engine
	// consumes it to launch the media browser on a route the source has not
	// already rejected: YouTube's bot check is per-IP and applies to the
	// watch page as much as to the innertube API, so a proxy that lost once
	// must not be given to the media tab again. Empty means the configured
	// browser proxy is the only route (the historical behaviour).
	MediaEgresses []string
	// DownloadCookies is a Netscape cookie jar handed to yt-dlp with
	// --cookies. See media.Options.CookiesFile.
	DownloadCookies string
	// DownloadBaseDir is the anchor for a relative DownloadDir (the config's
	// paths.data_dir). Empty means "resolve against the process CWD".
	DownloadBaseDir string
}

// JoinEgress is one named egress in the parallel join race: Name is the
// card/log label (a country code by convention), Proxy is that candidate
// Chromium's proxy ("direct" races the host's own egress). See
// config.MeetConfig.JoinEgresses and joinrace.go.
type JoinEgress struct {
	Name  string
	Proxy string
}

// MeetOptions is the Google Meet configuration.
type MeetOptions struct {
	GuestName             string
	PresentMode           string // "tab" | "screen"
	CaptureSource         string
	JoinTimeoutSeconds    int
	PresentTimeoutSeconds int
	AdmitWaitSeconds      int
	// JoinEgresses, when non-empty, races the join across one Chromium
	// per egress (first into the meeting wins, losers closed at once).
	// Empty keeps the historical single-browser join.
	JoinEgresses []JoinEgress
	// JoinParallel caps concurrent race candidates; 0 defaults to 3.
	// Available memory may cap it further (see joinrace.go).
	JoinParallel int
	// JoinStagger spaces candidate launches; negative keeps the 3s
	// default, zero launches every candidate immediately.
	JoinStagger time.Duration
	// JoinCandidateMemoryMB / JoinMemoryReserveMB feed the memory cap;
	// zero keeps the measured defaults (550 / 400 MiB).
	JoinCandidateMemoryMB int
	JoinMemoryReserveMB   int
}

// Logger is the minimal logging surface the engine needs.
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

// SessionID identifies a streaming session.
type SessionID string

// State values shown by the dashboard.
const (
	StateQueued              = "queued"
	StateStarting            = "starting"
	StateJoining             = "joining"
	StateWaitingForAdmission = "waiting_for_admission"
	StateAdmitting           = "admitting" // alias for StateWaitingForAdmission
	StateAdmitted            = "admitted"
	StateSharing             = "sharing"
	StateActive              = "active" // alias for StateStreaming
	StateStreaming           = "streaming"
	StatePaused              = "paused"
	StateLeaving             = "leaving"
	StateCompleted           = "completed" // alias for StateEnded
	StateEnded               = "ended"
	StateError               = "error"
	StateFailed              = "failed" // alias for StateError
	StateCancelled           = "cancelled"
	StateTimedOut            = "timed_out"
)

// IsTerminalState returns true if st is a terminal/finished session state.
func IsTerminalState(st string) bool {
	switch st {
	case StateEnded, StateCompleted, StateError, StateFailed, StateCancelled, StateTimedOut:
		return true
	default:
		return false
	}
}

// EventKind classifies lifecycle events pushed to the bot.
type EventKind string

const (
	// EventState carries a progress update (Text = human message).
	EventState EventKind = "state"
	// EventJoined fires once the meeting has admitted the bot.
	EventJoined EventKind = "joined"
	// EventSharing fires once screen sharing has started.
	EventSharing EventKind = "sharing"
	// EventStreaming fires once the media is actually playing to the meeting.
	EventStreaming EventKind = "streaming"
	// EventError fires on terminal failure (Text = reason).
	EventError EventKind = "error"
	// EventEnded fires when the session stopped for any reason.
	EventEnded EventKind = "ended"
	// EventAdSkipped fires when the session pressed YouTube's own skippable-ad
	// button (adskip.go). The ad was dismissed through YouTube's UI, never
	// blocked or hidden.
	EventAdSkipped EventKind = "ad_skipped"
)

// Event is a session lifecycle notification.
type Event struct {
	Session SessionID
	Kind    EventKind
	Text    string
	At      time.Time
}

// StartRequest is what the bot submits for a new streaming session.
type StartRequest struct {
	MeetLink  string
	MediaLink string
	TabTitle  string
	AudioLang string
	// PlayMode selects how the media reaches the share: browser playback,
	// download-first, or auto (browser with a download fallback).
	PlayMode string
	// Queue holds additional media links to populate the playlist in submission order.
	Queue []string
	// GuestName optionally overrides the configured default Meet guest name.
	GuestName string
	// GoogleCookies injects authenticated Google account cookies into the session context.
	GoogleCookies []*proto.NetworkCookieParam
	// Owner tags the user the session belongs to. It is used as the Chromium
	// profile directory name when browser.profile_dir is configured, so one
	// user's cookies, storage and Google sign-in survive across sessions and
	// two users never share a profile. Pass a stable identifier (a Telegram
	// user id is ideal). Sanitised at the boundary; empty keeps the historical
	// throwaway temp profile.
	Owner string
	// Volume overrides the configured default player volume (1-100; 0 = global default).
	Volume int
	// Speed overrides the configured default playback speed (0.25-4; 0 = global default).
	Speed float64
	// RepeatMode sets the end-of-media behaviour ("off"/"one"/"all"; anything
	// else falls back to "off").
	RepeatMode string
	// Shuffle makes auto-advance pick a random upcoming item.
	Shuffle bool
	// AutoPlay makes the queue advance when the current media ends. nil keeps
	// the engine default (auto-advance on).
	AutoPlay *bool
	// Quality is the requested quality policy ("" = auto). It steers the
	// extraction ladder in download mode and is reported as the requested
	// policy everywhere; direct browser playback stays under YouTube's own
	// adaptive control.
	Quality string
	// CaptionPolicy/CaptionLang are the user's subtitle defaults applied at
	// launch ("off"/"" defaults). CaptionLang steers the yt-dlp subtitle
	// fetch in download mode and the captions-module language on YouTube.
	CaptionPolicy string
	CaptionLang   string
}

// Manager owns browsers and sessions.
type Manager struct {
	browserCfg BrowserConfig
	mediaCfg   MediaOptions
	meetCfg    MeetOptions
	log        Logger
	events     chan Event

	// mediaMgr serves Download & Stream. It is nil when the feature is off;
	// sessions then always stream from the remote URL (Browser mode).
	mediaMgr *mediateam.Manager

	maxSessions int

	mu       sync.RWMutex
	sessions map[SessionID]*Session

	sharedMu sync.Mutex
	shared   *sharedBrowser

	// cachePool recycles persistent HTTP cache dirs across per-session
	// launches. Nil when BrowserCacheDir is empty (caching disabled).
	cachePool *browserCachePool

	// profileMu guards profileInUse: persistent profile dirs currently
	// claimed by a live Chromium. Chromium takes an exclusive lock per
	// user-data-dir, so a second concurrent launch on the same dir
	// (same owner, second session / same egress) must fall back to a
	// temp profile instead of fighting over the lock.
	profileMu    sync.Mutex
	profileInUse map[string]bool

	// warmMu guards the warm browser slot.
	warmMu       sync.Mutex
	warm         *warmBrowser
	warmDisabled bool

	// launchFn launches one browser. It is nil in production, where
	// launchBrowser runs the real rod launcher; package tests substitute a
	// fake so the browser lifecycle (the shared-browser refcount, the cache
	// pool handoff, the close semantics) can be exercised without Chromium.
	launchFn func(opts launchOptions) (*rod.Browser, func(), error)

	// netcap is the adaptive network capability layer: it answers "which
	// egress works right now" with short-lived, cached, concurrency-safe
	// probes, so a download can prefer the direct route and fall back to a
	// configured proxy only when a classified failure justifies it. It can
	// never block or fail a session: every question it is asked returns
	// immediately, and an unknown answer always means "no evidence", never
	// "don't try".
	netcap *netcap.Capability

	// egressOverride records the runtime egress override (Settings ->
	// Egress) exactly as SetEgressOverride last received it, guarded by
	// mu. The join race consults it: an operator who explicitly picked
	// an egress in the bot must not have that choice silently replaced
	// by the configured race list (see joinRacePlan).
	egressOverride        string
	egressOverrideSet     bool
	egressOverrideMeetVia bool
}

// warmBrowser holds a pre-launched, idle browser waiting for a session.
type warmBrowser struct {
	browser  *rod.Browser
	cacheDir string
	launchAt time.Time
	close    func()
}

// maxFinishedSessions bounds how many ended sessions stay in the map. They are
// kept so the dashboard/history can still render them, but the map must not
// grow for the lifetime of the process.
const maxFinishedSessions = 10

type sharedBrowser struct {
	browser *rod.Browser
	close   func()
	refs    int
}

// NewManager builds an engine manager. The returned manager does not launch a
// browser until the first session starts.
func NewManager(browser BrowserConfig, media MediaOptions, meet MeetOptions, log Logger) *Manager {
	if log == nil {
		log = noopLogger{}
	}
	mgr := &Manager{
		browserCfg:  browser,
		mediaCfg:    media,
		meetCfg:     meet,
		log:         log,
		events:      make(chan Event, 128),
		sessions:    map[SessionID]*Session{},
		maxSessions: 1,
		netcap:      netcap.New(),
	}
	if dir := strings.TrimSpace(browser.CacheDir); dir != "" {
		mgr.cachePool = newBrowserCachePool(dir)
		// Recover from crashed sessions: cache dirs idle for over an hour
		// belonged to a dead process and are safe to remove.
		SweepStaleCacheDirs(dir, time.Hour)
		log.Infof("[PIPELINE:browser] persistent HTTP cache enabled at %s", dir)
	}
	if err := mgr.initMediaManager(); err != nil {
		log.Warnf("download & stream disabled: %v", err)
	}
	return mgr
}

// initMediaManager builds the Download & Stream manager from the media
// options. A disabled or misconfigured feature degrades to Browser mode: the
// engine still starts, and sessions keep streaming from remote URLs.
func (m *Manager) initMediaManager() error {
	if !m.mediaCfg.DownloadEnabled {
		return nil
	}
	opts := mediateam.DefaultOptions("")
	opts.Dir = strings.TrimSpace(m.mediaCfg.DownloadDir)
	// An operator-facing zero means "keep the default"; the media package
	// only ever sees explicit, sane values.
	if v := m.mediaCfg.DownloadTTLMinutes; v > 0 {
		opts.TTL = time.Duration(v) * time.Minute
	}
	if v := m.mediaCfg.DownloadMaxSizeMB; v > 0 {
		opts.MaxBytes = int64(v) * 1024 * 1024
	}
	if v := m.mediaCfg.DownloadMinFreeMB; v > 0 {
		opts.MinFreeBytes = int64(v) * 1024 * 1024
	}
	if v := m.mediaCfg.DownloadTimeoutSec; v > 0 {
		opts.Timeout = time.Duration(v) * time.Second
	}
	if v := m.mediaCfg.DownloadConcurrent; v > 0 {
		opts.MaxConcurrent = v
	}
	opts.YTDLPPath = m.mediaCfg.DownloadYTDLP
	opts.FFmpegPath = m.mediaCfg.DownloadFFmpeg
	opts.Proxy = strings.TrimSpace(m.mediaCfg.DownloadProxy)
	// DIRECT-BY-DEFAULT: download egress does NOT inherit browser.proxy. A
	// proxy that YouTube throttled (rotating free pools are the textbook
	// case) is what produces "Sign in to confirm you're not a bot" and the
	// TLS EOF resets; forcing every download through it broke zero-config
	// installs whose direct route worked. The ladder (direct → download.proxy
	// → fallback_proxies) still honours every configured route.
	opts.FallbackProxies = append(opts.FallbackProxies[:0], m.mediaCfg.DownloadFallbacks...)
	opts.AllowTranscode = m.mediaCfg.DownloadAllowXcode
	// The authenticated cookie jar (download.cookies_file) applies to every
	// run on the ladder: YouTube's account gate follows the account, so a
	// jar that answers it answers it on every egress.
	opts.CookiesFile = strings.TrimSpace(m.mediaCfg.DownloadCookies)
	// Anchor the download dir on the data dir when the operator left it
	// relative or empty: a managed dir relative to the process CWD is
	// ambiguous for a service that may be started from anywhere.
	if err := opts.ResolveDir(m.mediaCfg.DownloadBaseDir); err != nil {
		return err
	}
	mm, err := mediateam.NewManager(opts, m.log)
	if err != nil {
		return err
	}
	m.mediaMgr = mm
	return nil
}

// SetMediaTTLForTest overrides the expiry lifetime. Test-only seam: the
// production TTL comes from the config and defaults to one hour.
func (m *Manager) SetMediaTTLForTest(d time.Duration) {
	if m.mediaMgr == nil {
		return
	}
	m.mediaMgr.SetTTL(d)
}

// MediaManager returns the Download & Stream manager (nil when disabled).
func (m *Manager) MediaManager() *mediateam.Manager { return m.mediaMgr }

// YouTubeCookies returns the parsed download.cookies_file jar for the
// media tab. The watch page faces the SAME account gate as yt-dlp
// ("Sign in to confirm you're not a bot" presents as LOGIN_REQUIRED in the
// player), so the tab must carry the same authenticated session the
// extractor uses. Returns nil when no jar is configured. A jar that cannot
// be read returns an error — the operator must hear about it rather than
// silently fall back to an unauthenticated tab.
func (m *Manager) YouTubeCookies() ([]*http.Cookie, error) {
	cf := strings.TrimSpace(m.mediaCfg.DownloadCookies)
	if cf == "" {
		return nil, nil
	}
	// Deliberately NOT gated on the download manager: the jar is the
	// shared cookie session for yt-dlp AND Chromium (Meet + media tab),
	// so it must load even when Download & Stream is disabled.
	return mediateam.LoadCookiesFile(cf)
}

// Netcap returns the shared network capability layer. It is never nil for a
// manager built by NewManager. Callers may ask it questions at any time;
// every question returns immediately and never blocks meeting startup.
func (m *Manager) Netcap() *netcap.Capability { return m.netcap }

// netcapProxies returns the configured egress ladder the capability layer
// should probe: the download proxies in operator order. The direct route is
// always probed and always first, independent of this list (the direct leg
// is the zero-config default and needs no configuration to be measured).
func (m *Manager) netcapProxies() []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p = strings.TrimSpace(p); p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	add(m.mediaCfg.DownloadProxy)
	for _, p := range m.mediaCfg.DownloadFallbacks {
		add(p)
	}
	return out
}

// netcapPreferred returns the egress an explicit operator preference would
// pick: the configured download proxy. Empty means "no preference, let the
// capability layer measure and decide".
func (m *Manager) netcapPreferred() string {
	return strings.TrimSpace(m.mediaCfg.DownloadProxy)
}

// ObserveNetwork is the non-blocking entry point a session or background
// sweep calls when a fresh capability reading would be useful. It starts a
// probe when none ran recently and returns immediately — the answer arrives
// asynchronously and is served from the cache. Meeting startup must never
// wait on it.
func (m *Manager) ObserveNetwork(ctx context.Context) {
	if m.netcap == nil {
		return
	}
	m.netcap.EnsureProbed(ctx, netcap.NewProbeConfig(m.netcapPreferred(), m.netcapProxies(), "demand"))
	// WebRTC media transport rides on UDP; a TCP-only view of the network
	// hides the failure class that costs the most meeting time (a silently
	// UDP-filtered host forces every call onto TURN-over-TCP, or kills media
	// when Google's TURN edges are unreachable). The probe is cached and
	// non-blocking; /healthz reports it alongside the route ladder.
	m.netcap.EnsureUDPProbed(ctx)
}

// NetworkSummary is the diagnostic view exposed through /healthz and the
// doctor: the capability ladder, the selected route, and when it was last
// measured. It reports route identifiers and outcomes only — never
// credentials.
func (m *Manager) NetworkSummary() netcap.Summary {
	if m.netcap == nil {
		return netcap.Summary{}
	}
	return m.netcap.Summarize(m.netcapPreferred(), m.netcapProxies())
}

// SetMaxSessions caps concurrent sessions. The engine enforces the limit as a
// hard fence so a session cannot be started past it even if a caller forgets to
// check (the dashboard also checks; this is the backstop). A value <= 0 means
// "no engine-side cap" (the config validator forbids that in practice).
func (m *Manager) SetMaxSessions(n int) {
	m.mu.Lock()
	m.maxSessions = n
	m.mu.Unlock()
}

// MaxSessions reports the configured cap.
func (m *Manager) MaxSessions() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.maxSessions
}

// Events exposes lifecycle events (single consumer: the bot).
func (m *Manager) Events() <-chan Event { return m.events }

func (m *Manager) emit(ev Event) {
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	select {
	case m.events <- ev:
	default:
		// Dashboard backpressure must never block a meeting.
	}
}

// Get returns a session by id.
func (m *Manager) Get(id SessionID) *Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[id]
}

// List returns sessions, newest last.
func (m *Manager) List() []*Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		out = append(out, s)
	}
	return out
}

// Active returns sessions that are still running.
func (m *Manager) Active() []*Session {
	var out []*Session
	for _, s := range m.List() {
		if !IsTerminalState(s.snapshotState()) {
			out = append(out, s)
		}
	}
	return out
}

// Stop cancels a session and waits (bounded) for its cleanup.
func (m *Manager) Stop(id SessionID) error {
	s := m.Get(id)
	if s == nil {
		return fmt.Errorf("session %s not found", id)
	}
	s.Stop()
	select {
	case <-s.done:
	case <-time.After(15 * time.Second):
		return fmt.Errorf("session %s did not stop in time", id)
	}
	return nil
}

// StopAll stops every session (used on SIGTERM).
func (m *Manager) StopAll() {
	for _, s := range m.List() {
		s.Stop()
	}
	for _, s := range m.List() {
		select {
		case <-s.done:
		case <-time.After(5 * time.Second):
		}
	}
}

// Start validates the request and launches a session in the background.
func (m *Manager) Start(ctx context.Context, req StartRequest) (*Session, error) {
	meetURL, err := NormalizeMeetURL(req.MeetLink)
	if err != nil {
		return nil, err
	}
	media, err := ClassifyMedia(req.MediaLink)
	if err != nil {
		return nil, err
	}
	tabTitle := strings.TrimSpace(req.TabTitle)
	if tabTitle == "" {
		tabTitle = m.meetCfg.CaptureSource
	}
	if tabTitle == "" {
		tabTitle = "TeleMeet Media"
	}
	if m.meetCfg.PresentMode == "screen" {
		tabTitle = m.meetCfg.CaptureSource
	}

	playMode := mediateam.NormalizeMode(req.PlayMode)
	if playMode == mediateam.ModeDownload && m.mediaMgr == nil {
		// Download was requested but the feature is unavailable: fail
		// closed with an actionable error rather than silently streaming
		// from the remote URL.
		return nil, fmt.Errorf("%w: install yt-dlp or set download.enabled to use Download & Stream", ErrDownloadUnavailable)
	}

	audioLang := NormalizeAudioLang(req.AudioLang)
	if strings.TrimSpace(req.AudioLang) == "" {
		if m.mediaCfg.DefaultAudioLang != "" {
			audioLang = NormalizeAudioLang(m.mediaCfg.DefaultAudioLang)
		} else {
			audioLang = "fa"
		}
	}

	autoAdvance := true
	if req.AutoPlay != nil {
		autoAdvance = *req.AutoPlay
	}
	volume := m.mediaCfg.DefaultVolume
	if req.Volume > 0 {
		volume = req.Volume
	}
	speed := m.mediaCfg.DefaultSpeed
	if req.Speed > 0 {
		speed = req.Speed
	}

	id := newSessionID()
	s := &Session{
		ID:        id,
		MeetURL:   meetURL,
		MediaURL:  media.URL,
		MediaKind: media.Kind,
		TabTitle:  tabTitle,
		AudioLang: audioLang,
		playMode:  playMode,
		state:     StateStarting,
		detail:    "allocated",
		created:   time.Now(),
		mgr:       m,
		log:       m.log,
		playerOpts: PlayerOptions{
			TabTitle: tabTitle,
			Autoplay: false, // starts after sharing is confirmed
			Mute:     m.mediaCfg.MuteUntilConnected,
			Loop:     len(req.Queue) == 0 && NormalizeRepeatMode(req.RepeatMode) == RepeatOff, // loop only single-item standalone streams, not playlists
			Volume:   volume,
			Speed:    speed,
		},
		repeatMode:        NormalizeRepeatMode(req.RepeatMode),
		qualityPolicy:     NormalizeQualityPolicy(req.Quality),
		defaultQuality:    NormalizeQualityPolicy(req.Quality),
		captionPolicy:     NormalizeCaptionPolicy(req.CaptionPolicy),
		captionLang:       NormalizeCaptionLang(req.CaptionLang),
		shuffle:           req.Shuffle,
		autoAdvance:       autoAdvance,
		rng:               mathrand.New(mathrand.NewSource(time.Now().UnixNano())),
		adSkipEnabled:     m.mediaCfg.SkipYouTubeAds,
		googleCookies:     req.GoogleCookies,
		guestNameOverride: req.GuestName,
	}
	s.owner = m.cleanProfileOwner(req.Owner)
	// Shared cookie session: when the request carries no per-user Google
	// cookies, the operator's jar (download.cookies_file — the same file
	// yt-dlp gets) becomes this session's signed-in identity for Meet and
	// the media tab. Best-effort with guest fallback: a broken jar logs
	// and the historical guest join runs unchanged.
	if len(s.googleCookies) == 0 {
		if params, err := m.loadSharedCookies(); err != nil {
			m.log.Warnf("[PIPELINE:googleauth] session %s: shared cookie jar unusable (%v); joining as guest", id, err)
		} else if len(params) > 0 {
			s.googleCookies = params
			s.sharedCookies = true
			m.log.Infof("[PIPELINE:googleauth] session %s: shared cookie session loaded: %d Google/YouTube cookies (%d account-session) from download.cookies_file", id, len(params), countAuthCookies(params))
		}
	}
	s.InitQueue(media.URL, req.Queue)
	// Apply the request's autoplay override after InitQueue, which seeds the
	// production default.
	if req.AutoPlay != nil {
		s.autoAdvance = *req.AutoPlay
	}

	// Kick off a (non-blocking, cached, cooldown-bounded) measurement of the
	// media egress capability. This never delays the meeting: it only seeds
	// the cache so a later download decision has a fresh reading. It must
	// run BEFORE the session goroutine starts, not inside it, so the probe
	// context is the request's own and is never cancelled by a session
	// teardown.
	m.ObserveNetwork(ctx)

	s.ctx, s.cancel = context.WithCancel(ctx)
	s.done = make(chan struct{})

	m.mu.Lock()
	// Enforce the concurrent-session cap and keep the finished-session map
	// bounded, atomically with the insert: two simultaneous Start calls must
	// not both pass a "check then insert" fence.
	active := 0
	meetCode := Shortcode(meetURL)
	for _, other := range m.sessions {
		if st := other.snapshotState(); !IsTerminalState(st) {
			if (meetCode != "" && Shortcode(other.MeetURL) == meetCode) || other.MeetURL == meetURL {
				m.mu.Unlock()
				return nil, fmt.Errorf("a session (%s) is already running or joining meeting %s", other.ID, meetURL)
			}
			active++
		}
	}
	if m.maxSessions > 0 && active >= m.maxSessions {
		m.mu.Unlock()
		return nil, fmt.Errorf("session limit reached: %d of %d already running (limits.max_sessions)", active, m.maxSessions)
	}
	m.pruneFinishedLocked()
	m.sessions[id] = s
	m.mu.Unlock()

	go s.run()
	return s, nil
}

// pruneFinishedLocked drops the oldest finished sessions once more than
// maxFinishedSessions are retained. Caller holds m.mu.
func (m *Manager) pruneFinishedLocked() {
	if len(m.sessions) <= maxFinishedSessions {
		return
	}
	type finished struct {
		id      SessionID
		created time.Time
	}
	var done []finished
	for id, s := range m.sessions {
		st := s.snapshotState()
		if IsTerminalState(st) {
			done = append(done, finished{id: id, created: s.created})
		}
	}
	if len(done) <= maxFinishedSessions {
		return
	}
	sort.Slice(done, func(i, j int) bool { return done[i].created.Before(done[j].created) })
	for _, f := range done[:len(done)-maxFinishedSessions] {
		delete(m.sessions, f.id)
	}
}

// acquireBrowser returns a browser for a session plus a release function.
// SetEgressOverride swaps the browser egress for FUTURE sessions: proxy is a
// proxy URL, the sentinel "direct" (forces direct egress, defeating the
// ambient probe) or "" (restores the configured browser.proxy), and
// meetViaProxy decides whether the meet tab rides the proxy too (the
// browser.meet_via_proxy runtime toggle). Running sessions keep their already
// launched Chromium — the override lands on the next launch. The bot persists
// the choice in its store and re-applies it here at startup; the engine stays
// storage-free.
func (m *Manager) SetEgressOverride(proxy string, meetViaProxy bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.browserCfg.Proxy = proxy
	m.browserCfg.MeetViaProxy = meetViaProxy
	m.egressOverride = proxy
	m.egressOverrideSet = proxy != ""
	m.egressOverrideMeetVia = meetViaProxy
	if proxy == "" {
		m.log.Infof("[PIPELINE:browser] egress override cleared: the configured browser.proxy applies again (meet_via_proxy=%t)", meetViaProxy)
		return
	}
	if proxy == "direct" {
		m.log.Infof("[PIPELINE:browser] egress override: forced direct egress (meet_via_proxy=%t)", meetViaProxy)
		return
	}
	m.log.Infof("[PIPELINE:browser] egress override: proxy=%s (meet_via_proxy=%t)", proxy, meetViaProxy)
}

func (m *Manager) acquireBrowser() (*rod.Browser, func(), error) {
	return m.acquireBrowserFor("")
}

// acquireBrowserFor launches (or shares) the session browser for owner.
// A persistent profile (browser.profile_dir, defaulted on when the
// shared cookie jar is configured) is per-owner state: it forces a
// dedicated launch even when PerSession is off, it is NOT overwritten
// by a temp dir, and its close must not delete it — the historical code
// did both, so the "persistent" profile never survived one session.
func (m *Manager) acquireBrowserFor(owner string) (*rod.Browser, func(), error) {
	opts := launchOptions{browser: m.browserCfg, meet: m.meetCfg, forMeet: true}
	m.applyMediaEgress(&opts)
	persistent := m.applyPersistentProfile(&opts, owner, "")

	if !m.browserCfg.PerSession && !persistent {
		m.sharedMu.Lock()
		defer m.sharedMu.Unlock()
		if m.shared == nil {
			var cacheDir string
			if m.cachePool != nil {
				if d, err := m.cachePool.acquire(); err == nil {
					cacheDir = d
					opts.cacheDir = d
				}
			}
			b, closeFn, err := m.launch(opts)
			if err != nil {
				if cacheDir != "" && m.cachePool != nil {
					m.cachePool.release(cacheDir)
				}
				return nil, nil, err
			}
			m.shared = &sharedBrowser{
				browser: b,
				close: func() {
					closeFn()
					if cacheDir != "" && m.cachePool != nil {
						m.cachePool.release(cacheDir)
					}
				},
			}
		}
		m.shared.refs++
		var once sync.Once
		return m.shared.browser, func() {
			once.Do(func() {
				m.sharedMu.Lock()
				defer m.sharedMu.Unlock()
				// Decrement the STRUCT field, not a per-acquire copy. The
				// historical code snapshotted refs into a local and decremented
				// the copy, so the first acquirer of a shared browser (whose
				// captured value is 1) closed it while later sessions were
				// still using it, and the struct counter never reached zero at
				// all — every release after that under-counted.
				if m.shared != nil {
					m.shared.refs--
					if m.shared.refs <= 0 {
						m.shared.close()
						m.shared = nil
					}
				}
			})
		}, nil
	}

	if !persistent {
		dir, err := tempProfileDir()
		if err != nil {
			return nil, nil, err
		}
		opts.userData = dir
	}

	// Persistent cache: exclusive dir from the recycle pool (nil pool when
	// caching is disabled). Release returns it for the next launch.
	if m.cachePool != nil {
		cacheDir, err := m.cachePool.acquire()
		if err != nil {
			m.log.Warnf("[PIPELINE:browser] persistent cache unavailable, continuing without: %v", err)
		} else {
			opts.cacheDir = cacheDir
			b, closeFn, err := launchBrowser(opts, m.log)
			if err != nil {
				m.cachePool.release(cacheDir)
				m.releaseProfileLease(opts)
				return nil, nil, err
			}
			innerOnce := closeFn
			var once sync.Once
			return b, func() {
				once.Do(func() {
					innerOnce()
					m.cachePool.release(cacheDir)
					m.releaseProfileLease(opts)
				})
			}, nil
		}
	}

	b, closeFn, err := m.launch(opts)
	if err != nil {
		m.releaseProfileLease(opts)
		return nil, nil, err
	}
	var once sync.Once
	return b, func() {
		once.Do(func() {
			closeFn()
			m.releaseProfileLease(opts)
		})
	}, nil
}

// launch runs the real browser launcher unless a test seam replaced it.
func (m *Manager) launch(opts launchOptions) (*rod.Browser, func(), error) {
	if m.launchFn != nil {
		return m.launchFn(opts)
	}
	return launchBrowser(opts, m.log)
}

// applyMediaEgress chooses the egress this browser's media tab will use. The
// configured browser proxy is preferred (it is the route the operator picked
// and the one the download manager defaults to), but when the download
// registry has proof that route is rejected by the sources — YouTube
// bot-checks a datacenter IP for the watch page exactly as hard as it does
// for the innertube API, which is what turns a Download & Stream fallback into
// a dead browser tab — the first non-blocked entry of MediaEgresses takes
// over. When every configured egress is blocked the configured one is kept:
// the registry is advisory, never a reason to fail a launch.
func (m *Manager) applyMediaEgress(opts *launchOptions) {
	configured := strings.TrimSpace(opts.browser.Proxy)
	if configured == "" || isDirectSentinel(configured) {
		configured = "direct"
	}
	if m.mediaMgr == nil || !m.mediaMgr.EgressBlocked(configured) {
		return
	}
	for _, p := range m.mediaCfg.MediaEgresses {
		if strings.EqualFold(p, configured) || isDirectSentinel(p) {
			continue
		}
		if !m.mediaMgr.EgressBlocked(p) {
			opts.mediaProxy = p
			m.log.Warnf("[PIPELINE:browser] primary media egress %s is blocked by the source; launching the media browser via %s instead", configured, p)
			return
		}
	}
	// Every configured egress lost at least once: keep the configured one so
	// the session still has a route, and say so instead of failing silently.
	m.log.Warnf("[PIPELINE:browser] primary media egress %s is blocked and no unblocked alternative is configured; keeping it", configured)
}

// applyPersistentProfile points this launch at the owning user's
// persistent Chromium profile when a profile root is configured
// (browser.profile_dir, or the <data_dir>/browser-profiles default
// FromConfig sets when the shared cookie jar is configured). suffix
// separates concurrent browsers of one owner — join-race candidates
// each keep <owner>-<egress>, because Chromium takes an exclusive
// SingletonLock per user-data-dir and parallel candidates cannot share
// one directory; each egress profile still persists across sessions
// and rounds, so Google sees a browser with history on that exit.
// With no root the launch keeps the throwaway temp profile. An empty
// owner falls back to "shared": the cookie jar is the operator's one
// account, so its profile is shared state, not per-request state.
// Returns true when a persistent profile was applied (opts.keepProfile
// is set, so close must not delete the directory).
func (m *Manager) applyPersistentProfile(opts *launchOptions, owner, suffix string) bool {
	if strings.TrimSpace(m.browserCfg.ProfileDir) == "" {
		return false
	}
	owner = m.cleanProfileOwner(owner)
	if owner == "" {
		owner = "shared"
	}
	if suffix = m.cleanProfileOwner(suffix); suffix != "" {
		owner = owner + "-" + suffix
	}
	dir, ok := persistentProfileDir(m.browserCfg.ProfileDir, owner)
	if !ok {
		return false
	}
	m.profileMu.Lock()
	if m.profileInUse == nil {
		m.profileInUse = map[string]bool{}
	}
	if m.profileInUse[dir] {
		m.profileMu.Unlock()
		m.log.Warnf("[PIPELINE:browser] persistent profile %s already in use by a live session; this launch uses a temp profile", dir)
		return false
	}
	m.profileInUse[dir] = true
	m.profileMu.Unlock()
	opts.userData = dir
	opts.keepProfile = true
	opts.profileLease = dir
	return true
}

// releaseProfileLease frees a persistent-profile claim (browser closed
// or launch failed). No-op for temp profiles.
func (m *Manager) releaseProfileLease(opts launchOptions) {
	if opts.profileLease == "" {
		return
	}
	m.profileMu.Lock()
	delete(m.profileInUse, opts.profileLease)
	m.profileMu.Unlock()
}

// WarmUp pre-launches one idle Chromium so the next session skips the cold
// start. The warm browser is only a started process with a blank page: no
// meeting is joined, no camera/mic is enabled, nothing is presented. It is
// consumed by the next acquireWarmBrowser() call; if warm-up is disabled or
// a warm browser is already waiting, this is a no-op.
func (m *Manager) WarmUp() error {
	// With a join race configured the warm browser is never consumed —
	// every candidate launches its own Chromium on its own egress — so
	// keeping one idle only holds ~a candidate's worth of RAM hostage
	// against the race's memory cap. Skip it entirely.
	if len(m.meetCfg.JoinEgresses) > 0 {
		return nil
	}
	// A warm browser carries a throwaway temp profile; consuming it
	// would silently drop the persistent signed-in profile. Cold-launch
	// on the owner's profile instead.
	if strings.TrimSpace(m.browserCfg.ProfileDir) != "" {
		return nil
	}
	m.warmMu.Lock()
	defer m.warmMu.Unlock()
	if m.warm != nil {
		return nil // already warm
	}
	dir, err := tempProfileDir()
	if err != nil {
		return fmt.Errorf("warm-up profile: %w", err)
	}
	opts := launchOptions{browser: m.browserCfg, meet: m.meetCfg, forMeet: true, userData: dir}
	m.applyMediaEgress(&opts)
	if m.cachePool != nil {
		cacheDir, err := m.cachePool.acquire()
		if err == nil {
			opts.cacheDir = cacheDir
		}
	}
	b, closeFn, err := launchBrowser(opts, m.log)
	if err != nil {
		if opts.cacheDir != "" && m.cachePool != nil {
			m.cachePool.release(opts.cacheDir)
		}
		_ = os.RemoveAll(dir)
		return fmt.Errorf("warm-up launch: %w", err)
	}
	// Light handshake sanity check only (about:blank level, no navigation).
	m.warm = &warmBrowser{
		browser:  b,
		cacheDir: opts.cacheDir,
		launchAt: time.Now(),
		close: func() {
			closeFn()
			if opts.cacheDir != "" && m.cachePool != nil {
				m.cachePool.release(opts.cacheDir)
			}
			_ = os.RemoveAll(dir)
		},
	}
	m.log.Infof("[PIPELINE:browser] warm browser ready (cache=%t)", opts.cacheDir != "")
	return nil
}

// acquireWarmBrowser hands the warm browser to a session, if one is ready.
// The second return reports whether a warm browser was consumed. The caller
// still creates its own media/meet tabs; only the process and HTTP cache are
// reused. If the warm browser has died (crash, CDP disconnect), it is cleaned
// up and false is returned so the session falls back to a cold launch.
func (m *Manager) acquireWarmBrowser() (*rod.Browser, func(), bool) {
	m.warmMu.Lock()
	defer m.warmMu.Unlock()
	if m.warm == nil {
		return nil, nil, false
	}
	w := m.warm
	m.warm = nil
	// Liveness check: a crashed warm browser must not be handed out.
	if w.browser == nil {
		w.close()
		return nil, nil, false
	}
	var once sync.Once
	release := func() {
		once.Do(w.close)
	}
	return w.browser, release, true
}

// WarmNeeded reports whether a warm browser is missing while no session is
// running — exactly the state the keep-warm loop refills.
func (m *Manager) WarmNeeded() bool {
	m.warmMu.Lock()
	warm := m.warm != nil
	m.warmMu.Unlock()
	if warm {
		return false
	}
	return len(m.Active()) == 0
}

// KeepWarm refills the warm-browser slot whenever it is consumed and the
// engine is idle, so the NEXT session always skips the cold start — not just
// the first one after process launch. It returns when ctx is cancelled.
// Failures are logged and retried on the next tick; they never crash.
func (m *Manager) KeepWarm(ctx context.Context, every time.Duration) {
	if every <= 0 {
		every = time.Minute
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if !m.WarmNeeded() {
				continue
			}
			if err := m.WarmUp(); err != nil {
				m.log.Warnf("[PIPELINE:browser] keep-warm refill failed (will retry): %v", err)
			}
		}
	}
}

// ShutdownWarm closes any idle warm browser (application shutdown path).
func (m *Manager) ShutdownWarm() {
	m.warmMu.Lock()
	defer m.warmMu.Unlock()
	if m.warm != nil {
		m.warm.close()
		m.warm = nil
	}
}

// cleanProfileOwner turns whatever owner tag a caller supplied into a safe
// single directory name. Only [a-z0-9-_] survives, anything else collapses to
// an underscore, so the value can be used as a path segment without escaping
// <ProfileDir>. An empty owner (the historical default: nobody set it) keeps
// the throwaway temp profile.
func (m *Manager) cleanProfileOwner(in string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, strings.ToLower(strings.TrimSpace(in)))
}

// newSessionID returns a short random id like "s-1a2b3c4d".
func newSessionID() SessionID {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return SessionID(fmt.Sprintf("s-%d", time.Now().UnixNano()%1e8))
	}
	return SessionID("s-" + hex.EncodeToString(buf))
}

// meetCodeRe matches the modern Meet code shape (3-4-3).
var meetCodeRe = regexp.MustCompile(`[a-z0-9]{3}-[a-z0-9]{4}-[a-z0-9]{3}`)

// Shortcode extracts a Meet code from a URL, or "" when there is none.
func Shortcode(meetURL string) string {
	return meetCodeRe.FindString(strings.ToLower(meetURL))
}

// NormalizeMeetURL accepts a bare code, a "meet.google.com/xxx" string or a full
// URL and returns a canonical https URL with hl=en-US.
func NormalizeMeetURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("meet link is empty")
	}
	if !strings.Contains(s, "://") {
		if strings.HasPrefix(strings.ToLower(s), "meet.google.com") {
			s = "https://" + s
		} else {
			s = "https://meet.google.com/" + strings.TrimPrefix(s, "/")
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("invalid meet link: %w", err)
	}
	host := strings.ToLower(u.Host)
	if i := strings.Index(host, ":"); i >= 0 {
		host = host[:i]
	}
	if host != "meet.google.com" {
		return "", fmt.Errorf("not a Google Meet link (expected meet.google.com): %s", raw)
	}
	out := "https://meet.google.com" + u.Path
	if code := Shortcode(u.Path); code != "" {
		out = "https://meet.google.com/" + code
	}
	if out == "https://meet.google.com/" || strings.TrimSpace(u.Path) == "" {
		return "", fmt.Errorf("meet link has no meeting code: %s", raw)
	}
	q := ""
	if hl := u.Query().Get("hl"); hl != "" {
		q = "?hl=" + hl
	} else {
		q = "?hl=en-US"
	}
	if au := u.Query().Get("authuser"); au != "" {
		if q == "" {
			q = "?"
		} else {
			q += "&"
		}
		q += "authuser=" + au
	}
	return out + q, nil
}

// tempProfileDir creates a per-session browser profile directory.
func tempProfileDir() (string, error) {
	base := strings.TrimSpace(os.Getenv("TELEMEETBOT_PROFILE_DIR"))
	if base == "" {
		base = os.TempDir()
	}
	if err := os.MkdirAll(filepath.Join(base, "telemeetbot"), 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(filepath.Join(base, "telemeetbot"), "profile-*")
}

// persistentProfileDir returns the Chromium user-data-dir one owner reuses
// across sessions: <root>/<owner>/, created 0700. The owner key comes from the
// session's lease owner (owner-<session-id> by default; the bot layer overrides
// it with the Telegram user id), so two users never share a profile directory —
// the same isolation user-profiles/<tgid>/ uses for OAuth state. An empty root
// or owner keeps the historical throwaway profile (the temp dir), so the flag
// stays strictly opt-in and never breaks a deployment that did not configure it.
func persistentProfileDir(root, owner string) (string, bool) {
	root = strings.TrimSpace(root)
	owner = strings.TrimSpace(owner)
	if root == "" || owner == "" {
		return "", false
	}
	// The owner key is an identifier, never a path: collapse anything a caller
	// might smuggle in so the profile cannot escape the root.
	clean := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, strings.ToLower(owner))
	if clean == "" {
		return "", false
	}
	dir := filepath.Join(root, clean)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false
	}
	return dir, true
}

// filepathIsAbs / filepathDir / filepathAbs are thin wrappers so the engine
// does not import path/filepath twice under two names.
func filepathIsAbs(p string) bool { return filepathAbs(p) == p && len(p) > 0 && p[0] == '/' }
func filepathDir(p string) string { return pathDir(p) }
func filepathAbs(p string) string { return p }
func pathDir(p string) string     { return p }
