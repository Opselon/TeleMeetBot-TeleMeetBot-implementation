// Package config loads, validates and persists the TeleMeetBot configuration.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/Opselon/TeleMeetBot/internal/localbotapi"

	"gopkg.in/yaml.v3"
)

// Version is the application version, injected at build time (see Makefile).
var Version = "dev"

// Config is the full on-disk configuration (YAML).
type Config struct {
	Telegram TelegramConfig  `yaml:"telegram"`
	Server   ServerConfig    `yaml:"server"`
	Browser  BrowserConfig   `yaml:"browser"`
	Media    MediaConfig     `yaml:"media"`
	Meet     MeetConfig      `yaml:"meet"`
	Limits   LimitsConfig    `yaml:"limits"`
	Logging  LoggingConfig   `yaml:"logging"`
	Paths    PathsConfig     `yaml:"paths"`
	Download DownloadConfig  `yaml:"download"`
	Google   GoogleConfig    `yaml:"google"`
	Dash     DashboardConfig `yaml:"dashboard"`

	// path is where the config was loaded from / should be saved to.
	path string
	// mu guards the few fields the running bot mutates (the admin
	// allow-list). It is unexported and therefore invisible to YAML.
	mu sync.RWMutex
}

// DownloadConfig controls the Download & Stream feature: fetching media to
// local disk with yt-dlp or plain HTTP, and the mandatory expiry policy.
type DownloadConfig struct {
	// Enabled turns the feature on. Browser mode always works, with or
	// without this.
	Enabled bool `yaml:"enabled"`
	// Dir is the managed download directory. Only files inside it are ever
	// created or deleted. Empty defaults to <data_dir>/downloads.
	Dir string `yaml:"dir"`
	// TTLMinutes is the orphan-cleanup lifetime of a downloaded file,
	// counted from the moment the download completes. Default 60 (one
	// hour). It does not cap playback: a file an active session is
	// streaming is held for the lifetime of that session (any duration,
	// any pause) and is only freed when the session stops, switches media
	// or fails. The TTL reclaims files whose owning session is gone.
	TTLMinutes int `yaml:"ttl_minutes"`
	// MaxSizeMB is the per-file ceiling. Default 2048 (2 GiB).
	MaxSizeMB int `yaml:"max_size_mb"`
	// MinFreeMB is the minimum free disk space required on Dir before
	// allowing a download. Default 256 (256 MiB).
	MinFreeMB int `yaml:"min_free_mb"`
	// TimeoutSeconds bounds one whole download, transcode included.
	// Default 600 (10 min).
	TimeoutSeconds int `yaml:"timeout_seconds"`
	// MaxConcurrent bounds parallel downloads. Default 1.
	MaxConcurrent int `yaml:"max_concurrent"`
	// YTDLPPath overrides the yt-dlp binary location; empty auto-detects.
	YTDLPPath string `yaml:"ytdlp_path"`
	// FFmpegPath overrides the ffmpeg binary location; empty auto-detects.
	FFmpegPath string `yaml:"ffmpeg_path"`
	// AllowTranscode permits ffmpeg to remux containers Chromium cannot
	// decode (mkv/avi/ogv) into mp4.
	AllowTranscode bool `yaml:"allow_transcode"`
	// Proxy is the egress handed to yt-dlp (and the plain-HTTP fetcher).
	// DIRECT-BY-DEFAULT: empty means a direct connection, which is the
	// configuration that works on an ordinary network with zero manual setup.
	// The download ladder tries the direct route FIRST and only reaches this
	// proxy when the direct route returns an egress-shaped refusal ("Sign in
	// to confirm you're not a bot", "TLS/SSL connection has been closed"),
	// so a proxy that YouTube has throttled can no longer take the whole
	// feature down. This key no longer inherits browser.proxy: an operator
	// who needs the old coupling writes it here explicitly.
	Proxy string `yaml:"proxy"`
	// FallbackProxies are tried, in order, when the primary Proxy fails to
	// extract a YouTube URL. YouTube rate-limits or hard-blocks a single
	// datacenter egress at the API layer (the extractor then dies with
	// "Unable to download API page: N bytes read (caused by <IncompleteRead>)"
	// or "Sign in to confirm you're not a bot"), and a second route — a Tor
	// SOCKS5 port, a second WARP instance, a residential relay — is the
	// difference between a dead session and a working one. Empty keeps the
	// historical single-proxy behaviour.
	FallbackProxies []string `yaml:"fallback_proxies"`
	// CookiesFile is the SHARED cookie session: one Netscape-format jar
	// (e.g. /data/cookies.txt) handed to yt-dlp with --cookies AND
	// injected via CDP into every Chromium (join-race candidates before
	// Meet loads, the session browser, the media tab), so Meet joins
	// signed-in instead of as a host-gated guest and YouTube clears its
	// account gate. Both gates follow the ACCOUNT, not the IP, so no
	// egress on the ladder answers them. Export the jar from a
	// signed-in browser; file must be readable by the container user
	// (0600 recommended — values are session secrets, never logged).
	// Setting it also defaults browser.profile_dir to
	// <data_dir>/browser-profiles so the seeded sign-in persists.
	// A jar Google rejects degrades to the guest join, never a failure.
	// NOTE: a connected Google Account does NOT unlock YouTube/Meet —
	// OAuth tokens authenticate to Google APIs and Google prohibits
	// turning them into browser session cookies.
	CookiesFile string `yaml:"cookies_file"`
}

// TelegramConfig holds bot token and access control.
type TelegramConfig struct {
	Token string `yaml:"token"`
	// APIEndpoint allows using a local Telegram Bot API server (e.g. "http://localhost:8081/bot%s/%s")
	// for handling files up to 2000 MiB. Empty uses the official cloud endpoint.
	APIEndpoint string `yaml:"api_endpoint"`
	// MaxFileSizeMB overrides the maximum allowed file size for Telegram attachments (in MiB).
	// Default is 20 MiB for official cloud Telegram Bot API, up to 2000 MiB for local Bot API servers.
	MaxFileSizeMB int `yaml:"max_file_size_mb"`
	// Admins is the allow-list of Telegram user IDs. Access is fail-closed:
	// an empty list means nobody can control the bot (except when
	// FirstStartClaimsAdmin is enabled and no admin has claimed the bot yet).
	Admins []int64 `yaml:"admins"`
	// FirstStartClaimsAdmin lets the very first /start claim the bot and become
	// the sole admin. Useful for a fresh install: start the bot, press Start,
	// done. Turn this off in hardened deployments.
	FirstStartClaimsAdmin bool `yaml:"first_start_claims_admin"`
	// NotifyChatID receives lifecycle notifications (started, failed, ended).
	// Zero means "notify the admin who created the session".
	NotifyChatID int64 `yaml:"notify_chat_id"`
	// PollTimeoutSeconds is the long-poll timeout used for getUpdates.
	PollTimeoutSeconds int `yaml:"poll_timeout_seconds"`
	// LocalBotAPI configures the embedded or supervised local telegram-bot-api server.
	LocalBotAPI localbotapi.Config `yaml:"local_bot_api"` // UpdateWorkers is the bounded pool size handling Telegram updates
	// (0 = default 8). A fixed pool caps goroutine fan-out under bursts.
	UpdateWorkers int `yaml:"update_workers"`
}

// ServerConfig is the local HTTP surface (health checks only, no remote login).
type ServerConfig struct {
	HealthAddr string `yaml:"health_addr"`
}

// DashboardConfig controls the light web dashboard: Telegram Login for
// authentication, the admin allow-list for authorization, and a small JSON
// API that mirrors the Telegram control surface (start/stop/playback, logs,
// users). Everything else — healthz, the Google OAuth callback — stays on
// the existing server listener.
type DashboardConfig struct {
	// Enabled turns the dashboard on. Default false: the Telegram dashboard
	// remains the primary surface and the web one is opt-in.
	Enabled bool `yaml:"enabled"`
	// Addr is the listen address (":8080"). Empty = ":8080".
	Addr string `yaml:"addr"`
	// PublicBaseURL is the origin users open in a browser (e.g.
	// "https://bot.example.com"); it only feeds the login page hint.
	PublicBaseURL string `yaml:"public_base_url"`
	// SessionHours bounds a login cookie (default 24, 0 = default).
	SessionHours int `yaml:"session_hours"`
}

// BrowserConfig controls the embedded Chromium instance.
type BrowserConfig struct {
	// Executable is an explicit chrome/chromium path. Empty means auto-detect,
	// falling back to rod's managed download.
	Executable string `yaml:"executable"`
	Headless   bool   `yaml:"headless"`
	// PerSession launches one browser per meeting (isolation, more RAM).
	// When false a single browser is shared, one tab per role.
	PerSession   bool     `yaml:"per_session"`
	Display      string   `yaml:"display"` // e.g. ":99" when headless=false
	WindowWidth  int      `yaml:"window_width"`
	WindowHeight int      `yaml:"window_height"`
	Lang         string   `yaml:"lang"`
	ExtraArgs    []string `yaml:"extra_args"`
	// UserAgent overrides the headless UA; empty uses a stock Chrome UA.
	UserAgent string `yaml:"user_agent"`
	// Proxy is passed to Chromium, e.g. "socks5://127.0.0.1:9050".
	Proxy string `yaml:"proxy"`
	// MeetViaProxy stops bypassing the proxy for meet.google.com: the meet
	// tab's egress goes through the proxy too. Default false keeps the
	// historical split (media through the proxy, Meet direct). Enable when
	// the server's own IP is served Google's host gate — datacenter ranges
	// are, and a cleaner proxied egress (WARP/residential) then reaches the
	// room. Requires browser.proxy (or TELEMEETBOT_PROXY) to be set.
	MeetViaProxy bool `yaml:"meet_via_proxy"`
	// GPU selects the compositing backend: "off" (software compositing, the
	// default in headless — measured ~6x less host CPU than SwiftShader for the
	// same shared frames on a 2-core VPS), "swiftshader" (ANGLE/SwiftShader
	// software GL, the pre-1.2 default) or "auto" (let Chromium decide; use on
	// hosts with a real GPU). Empty keeps the default.
	GPU string `yaml:"gpu"`
	// DiskCache enables a persistent Chromium HTTP cache under
	// <data_dir>/browser-cache, so repeated sessions reuse static Meet/YouTube
	// resources across restarts. Only HTTP cache data is stored — never
	// cookies, sessions or meeting state. Default true.
	DiskCache *bool `yaml:"disk_cache"`
	// WarmUp pre-launches one idle Chromium at startup so the first session
	// skips the cold browser start (saves ~1-3s). Default false.
	WarmUp bool `yaml:"warm_up"`
	// ProfileDir stores Chromium user-data-dirs per USER under this root
	// (<ProfileDir>/<owner>/), so cookies, local storage and the Google
	// sign-in survive across sessions: Google's CDN and Meet see a browser
	// with history instead of a brand-new one, and a signed-in profile can
	// be reused without re-authenticating. One directory per user, never
	// shared. Empty (default) keeps the historical throwaway per-session
	// profile. Recommended: <data_dir>/browser-profiles.
	ProfileDir string `yaml:"profile_dir"`
}

// MediaConfig controls playback inside the shared tab.
type MediaConfig struct {
	DefaultVolume      int     `yaml:"default_volume"`
	DefaultSpeed       float64 `yaml:"default_speed"`
	Autoplay           bool    `yaml:"autoplay"`
	MuteUntilConnected bool    `yaml:"mute_until_connected"`
	SeekStepSeconds    int     `yaml:"seek_step_seconds"`
	Loop               bool    `yaml:"loop"`
	DefaultAudioLang   string  `yaml:"default_audio_lang"`
	// SkipYouTubeAds presses YouTube's own "Skip ads" button the moment it
	// becomes available. It never blocks or hides ads: an ad without a visible,
	// enabled skip button plays out in full, and non-YouTube media is not
	// touched. Default true.
	SkipYouTubeAds *bool `yaml:"skip_youtube_ads"`
}

// MeetConfig controls Google Meet join and screen-share behaviour.
type MeetConfig struct {
	// GuestName is the display name used when joining as a guest.
	GuestName string `yaml:"guest_name"`
	// PresentMode is "tab" (share the media tab, works headless) or "screen"
	// (share the whole virtual display, needs Xvfb).
	PresentMode string `yaml:"present_mode"`
	// CaptureSource must match the auto-select desktop-capture-source value:
	// for "tab" it is the media tab title, for "screen" it is e.g.
	// "Entire screen (monitor 1)".
	CaptureSource string `yaml:"capture_source"`
	// JoinTimeoutSeconds bounds the initial join attempt. Once a host wait
	// starts, AdmitWaitSeconds extends the deadline past the wait's start
	// (see below), so the effective wait can exceed this value.
	JoinTimeoutSeconds    int `yaml:"join_timeout_seconds"`
	PresentTimeoutSeconds int `yaml:"present_timeout_seconds"`
	// AdmitWaitSeconds bounds the host-gate/lobby patience: once a host
	// wait starts (blocked page, knock lobby, bounced sign-in screen), the
	// join deadline is EXTENDED by this long past the wait's start. The
	// effective wait is therefore join_timeout_seconds + admit_wait_seconds
	// (defaults 120s + 300s = 5m), not either value alone — the timeout
	// error names both. 0 keeps the 300s default (it does not wait forever).
	AdmitWaitSeconds int `yaml:"admit_wait_seconds"`
	// JoinEgresses enables the parallel join race: Google's guest
	// acceptance is per-exit-IP intermittent (one egress is served the
	// host gate for every re-entry while another walks straight in), so
	// the join stage races one Chromium per listed egress — each with its
	// own temp profile and proxy, same guest name, muted prejoin — and
	// the first candidate to reach the meeting wins; every loser is
	// closed immediately. The media tab opens only in the winner, after
	// admission; the download leg still runs in parallel. Empty (the
	// default) keeps the historical single-browser join on
	// browser.proxy exactly as before.
	//
	// Example (Psiphon country forwarders on the Docker bridge):
	//   join_egresses:
	//     - {name: FR, proxy: "socks5://172.17.0.1:40001"}
	//     - {name: DE, proxy: "socks5://172.17.0.1:40002"}
	//     - {name: NL, proxy: "socks5://172.17.0.1:40003"}
	//     - {name: GB, proxy: "socks5://172.17.0.1:40004"}
	// Entries past JoinParallel are fallbacks: one launches only when a
	// running candidate fails terminally and join budget remains.
	JoinEgresses []JoinEgressConfig `yaml:"join_egresses"`
	// JoinParallel caps how many race candidates run at once. 0 keeps
	// the default of 3 (or the egress count when smaller). The effective
	// concurrency is additionally capped by available memory — see
	// JoinCandidateMemoryMB / JoinMemoryReserveMB — so a small host
	// degrades to fewer candidates instead of swapping.
	JoinParallel int `yaml:"join_parallel"`
	// JoinStaggerSeconds spaces candidate launches so a fast first
	// candidate can win before later browsers are even started (and so
	// three Chromium cold starts do not hit the CPU in the same second).
	// Unset keeps the 3s default; an explicit 0 launches all at once.
	JoinStaggerSeconds *int `yaml:"join_stagger_seconds"`
	// JoinCandidateMemoryMB is the per-candidate memory budget used by
	// the concurrency cap (measured ~520 MiB PSS for one headful
	// 1920x1080 Meet prejoin Chromium on the production host). 0 keeps
	// the 550 MiB default.
	JoinCandidateMemoryMB int `yaml:"join_candidate_memory_mb"`
	// JoinMemoryReserveMB is the available memory the race must leave
	// for the rest of the host (download, winner growth into media +
	// share, other services). 0 keeps the 400 MiB default.
	JoinMemoryReserveMB int `yaml:"join_memory_reserve_mb"`
}

// JoinEgressConfig is one named join-race egress: a display label for the
// card/log (a country code by convention) and the proxy that candidate's
// Chromium uses for the Meet tab. "direct" races the host's own egress.
type JoinEgressConfig struct {
	Name  string `yaml:"name"`
	Proxy string `yaml:"proxy"`
}

// LimitsConfig caps resource usage.
type LimitsConfig struct {
	MaxSessions int `yaml:"max_sessions"`
}

// LoggingConfig controls the logger.
type LoggingConfig struct {
	Level string `yaml:"level"` // debug, info, warn, error
	File  string `yaml:"file"`
}

// GoogleConfig controls the Google OAuth 2.0 / OpenID Connect integration.
type GoogleConfig struct {
	// Enabled toggles the Google OAuth integration. When ClientID is provided,
	// Enabled is automatically considered true.
	Enabled bool `yaml:"enabled"`
	// ClientID is the OAuth 2.0 Client ID from Google Cloud Console.
	ClientID string `yaml:"client_id"`
	// ClientSecret is the OAuth 2.0 Client Secret from Google Cloud Console.
	ClientSecret string `yaml:"client_secret"`
	// RedirectURL is the authorized redirect URI registered in Google Cloud Console
	// (e.g. "https://example.com/auth/google/callback" or "http://127.0.0.1:18080/auth/google/callback").
	RedirectURL string `yaml:"redirect_url"`
	// TokenEncryptionKey is a 32-byte hex-encoded key for AES-256-GCM token encryption at rest.
	// If empty, an encryption key is securely generated and saved in <data_dir>/secrets/oauth_cipher.key.
	TokenEncryptionKey string `yaml:"token_encryption_key"`
	// Scopes specifies the OAuth scopes. Defaults to ["openid", "email", "profile"].
	Scopes []string `yaml:"scopes"`
}

// PathsConfig holds writable locations.
type PathsConfig struct {
	DataDir string `yaml:"data_dir"`
}

// Default returns a fully populated, sane configuration.
func Default() *Config {
	return &Config{
		Telegram: TelegramConfig{
			FirstStartClaimsAdmin: true,
			PollTimeoutSeconds:    30,
		},
		Server: ServerConfig{HealthAddr: "127.0.0.1:18080"},
		Browser: BrowserConfig{
			Headless:     true,
			PerSession:   true,
			Display:      ":99",
			WindowWidth:  1280,
			WindowHeight: 800,
			Lang:         "en-US",
		},
		Media: MediaConfig{
			DefaultVolume:      80,
			DefaultSpeed:       1.0,
			Autoplay:           true,
			MuteUntilConnected: true,
			SeekStepSeconds:    10,
			DefaultAudioLang:   "fa",
		},
		Meet: MeetConfig{
			GuestName:             "TeleMeet Bot",
			PresentMode:           "tab",
			CaptureSource:         "TeleMeet Media",
			JoinTimeoutSeconds:    120,
			PresentTimeoutSeconds: 45,
			AdmitWaitSeconds:      300,
		},
		Limits: LimitsConfig{MaxSessions: 2},
		Download: DownloadConfig{
			Enabled:        true,
			TTLMinutes:     60,
			MaxSizeMB:      2048,
			MinFreeMB:      256,
			TimeoutSeconds: 600,
			MaxConcurrent:  1,
			AllowTranscode: true,
		},
		Logging: LoggingConfig{Level: "info"},
		Paths:   PathsConfig{DataDir: "data"},
		Google: GoogleConfig{
			Scopes: []string{
				"openid",
				"https://www.googleapis.com/auth/userinfo.email",
				"https://www.googleapis.com/auth/userinfo.profile",
			},
		},
	}
}

// ResolvePath picks the config file: explicit flag, env var, ./telemeetbot.yml,
// the platform's system config, in that order. The first existing candidate
// wins; otherwise the first candidate is returned so the wizard can create it.
func ResolvePath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if p := os.Getenv("TELEMEETBOT_CONFIG"); p != "" {
		return p
	}
	candidates := []string{"telemeetbot.yml", filepath.Join(SystemConfigDir(), "config.yml")}
	if runtime.GOOS == "windows" {
		// A per-user config wins over the machine-wide one when both exist:
		// the wizard writes LOCALAPPDATA for a non-admin Windows install.
		candidates = []string{"telemeetbot.yml"}
		if local := os.Getenv("LOCALAPPDATA"); strings.TrimSpace(local) != "" {
			candidates = append(candidates, filepath.Join(local, "TeleMeetBot", "config.yml"))
		}
		candidates = append(candidates, filepath.Join(SystemConfigDir(), "config.yml"))
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			abs, err := filepath.Abs(c)
			if err == nil {
				return abs
			}
			return c
		}
	}
	abs, err := filepath.Abs(candidates[0])
	if err != nil {
		return candidates[0]
	}
	return abs
}

// Load reads the YAML file at path, starting from Default() so omitted keys keep
// their defaults.
func Load(path string) (*Config, error) {
	cfg := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.path = path
	cfg.normalize()
	return cfg, nil
}

// Exists reports whether a config file is present at path.
func Exists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// Backup copies the config at path to "<path>.bak" (overwriting any previous
// backup) so a wizard re-run or an upgrade can be rolled back by hand. It is
// best-effort: a missing file or an unwritable directory returns an error the
// caller may warn about, never one that aborts an install.
func Backup(path string) (string, error) {
	if path == "" {
		return "", errors.New("no config path given")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read config for backup: %w", err)
	}
	dst := path + ".bak"
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		return "", fmt.Errorf("write backup %s: %w", dst, err)
	}
	return dst, nil
}

// RestoreBackup moves the .bak file created by Backup back over the config.
// It is the rollback half of the pair; a missing backup is reported as an
// error rather than silently clearing the live config.
func RestoreBackup(path string) error {
	if path == "" {
		return errors.New("no config path given")
	}
	bak := path + ".bak"
	raw, err := os.ReadFile(bak)
	if err != nil {
		return fmt.Errorf("read backup %s: %w", bak, err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return fmt.Errorf("restore %s: %w", path, err)
	}
	return nil
}

// Path returns the file the config was loaded from.
func (c *Config) Path() string { return c.path }

// normalize fills derived/legacy fields.
func (c *Config) normalize() {
	if strings.TrimSpace(c.Browser.Lang) == "" {
		c.Browser.Lang = "en-US"
	}
	if c.Browser.WindowWidth <= 0 {
		c.Browser.WindowWidth = 1280
	}
	if c.Browser.WindowHeight <= 0 {
		c.Browser.WindowHeight = 800
	}
	if c.Media.SeekStepSeconds <= 0 {
		c.Media.SeekStepSeconds = 10
	}
	if c.Media.DefaultSpeed <= 0 {
		c.Media.DefaultSpeed = 1.0
	}
	if strings.TrimSpace(c.Media.DefaultAudioLang) == "" {
		c.Media.DefaultAudioLang = "fa"
	}
	if c.Telegram.PollTimeoutSeconds <= 0 {
		c.Telegram.PollTimeoutSeconds = 30
	}
	if c.Telegram.UpdateWorkers < 0 {
		c.Telegram.UpdateWorkers = 0
	}
	if c.Dash.Enabled && strings.TrimSpace(c.Dash.Addr) == "" {
		c.Dash.Addr = ":8080"
	}
	if c.Dash.SessionHours < 0 {
		c.Dash.SessionHours = 0
	}
	c.Telegram.LocalBotAPI.EnvOverrides()
	if c.Telegram.LocalBotAPI.Enabled {
		if c.Telegram.LocalBotAPI.HTTPPort <= 0 {
			c.Telegram.LocalBotAPI.HTTPPort = 8081
		}
		if c.Telegram.LocalBotAPI.APIID <= 0 {
			c.Telegram.LocalBotAPI.APIID = 17349
		}
		if c.Telegram.LocalBotAPI.APIHash == "" {
			c.Telegram.LocalBotAPI.APIHash = "344583e45741c457fe1862106095a5eb"
		}
		if strings.TrimSpace(c.Telegram.LocalBotAPI.Dir) == "" {
			dataDir := c.Paths.DataDir
			if dataDir == "" {
				dataDir = os.TempDir()
			}
			c.Telegram.LocalBotAPI.Dir = filepath.Join(dataDir, "telegram-bot-api")
		}
		if strings.TrimSpace(c.Telegram.LocalBotAPI.TempDir) == "" {
			c.Telegram.LocalBotAPI.TempDir = filepath.Join(os.TempDir(), "telegram-bot-api")
		}
		if strings.TrimSpace(c.Telegram.APIEndpoint) == "" {
			c.Telegram.APIEndpoint = fmt.Sprintf("http://127.0.0.1:%d/bot%%s/%%s", c.Telegram.LocalBotAPI.HTTPPort)
		}
		if c.Telegram.MaxFileSizeMB <= 0 || c.Telegram.MaxFileSizeMB == 20 {
			c.Telegram.MaxFileSizeMB = 2000
		}
	}
	if strings.TrimSpace(c.Meet.PresentMode) == "" {
		c.Meet.PresentMode = "tab"
	}
	if strings.TrimSpace(c.Meet.CaptureSource) == "" {
		if c.Meet.PresentMode == "screen" {
			c.Meet.CaptureSource = "Entire screen (monitor 1)"
		} else {
			c.Meet.CaptureSource = "TeleMeet Media"
		}
	}
	for i := range c.Meet.JoinEgresses {
		c.Meet.JoinEgresses[i].Name = strings.TrimSpace(c.Meet.JoinEgresses[i].Name)
		c.Meet.JoinEgresses[i].Proxy = strings.TrimSpace(c.Meet.JoinEgresses[i].Proxy)
	}
	if c.Limits.MaxSessions <= 0 {
		c.Limits.MaxSessions = 1
	}
	if c.Download.TTLMinutes < 0 {
		c.Download.TTLMinutes = 0
	}
	if c.Download.TimeoutSeconds < 0 {
		c.Download.TimeoutSeconds = 0
	}
	if c.Download.MaxConcurrent < 0 {
		c.Download.MaxConcurrent = 0
	}
	if c.Download.MaxSizeMB < 0 {
		c.Download.MaxSizeMB = 0
	}
	if tok := os.Getenv("TELEGRAM_TOKEN"); tok != "" && c.Telegram.Token == "" {
		c.Telegram.Token = tok
	} else if tok := os.Getenv("TELEMEETBOT_TOKEN"); tok != "" && c.Telegram.Token == "" {
		c.Telegram.Token = tok
	}
	if admins := os.Getenv("TELEGRAM_ADMINS"); admins != "" && len(c.Telegram.Admins) == 0 {
		for _, part := range strings.Split(admins, ",") {
			part = strings.TrimSpace(part)
			if id, err := strconv.ParseInt(part, 10, 64); err == nil && id > 0 {
				c.Telegram.Admins = append(c.Telegram.Admins, id)
			}
		}
	}
	if nchat := os.Getenv("TELEGRAM_NOTIFY_CHAT_ID"); nchat != "" && c.Telegram.NotifyChatID == 0 {
		if id, err := strconv.ParseInt(strings.TrimSpace(nchat), 10, 64); err == nil {
			c.Telegram.NotifyChatID = id
		}
	}
	if pxy := os.Getenv("TELEMEETBOT_PROXY"); pxy != "" {
		c.Browser.Proxy = strings.TrimSpace(pxy)
	} else if pxy := os.Getenv("BROWSER_PROXY"); pxy != "" && c.Browser.Proxy == "" {
		c.Browser.Proxy = strings.TrimSpace(pxy)
	}
	if apiIDStr := os.Getenv("TELEGRAM_API_ID"); apiIDStr != "" {
		if id, err := strconv.Atoi(strings.TrimSpace(apiIDStr)); err == nil && id > 0 {
			c.Telegram.LocalBotAPI.APIID = id
		}
	}
	if apiHash := os.Getenv("TELEGRAM_API_HASH"); apiHash != "" {
		c.Telegram.LocalBotAPI.APIHash = strings.TrimSpace(apiHash)
	}
	if c.Telegram.LocalBotAPI.APIID > 0 && c.Telegram.LocalBotAPI.APIHash != "" {
		c.Telegram.LocalBotAPI.Enabled = true
	}
	if cid := os.Getenv("GOOGLE_OAUTH_CLIENT_ID"); cid != "" {
		c.Google.ClientID = strings.TrimSpace(cid)
	} else if cid := os.Getenv("TELEMEETBOT_GOOGLE_CLIENT_ID"); cid != "" {
		c.Google.ClientID = strings.TrimSpace(cid)
	}
	if csec := os.Getenv("GOOGLE_OAUTH_CLIENT_SECRET"); csec != "" {
		c.Google.ClientSecret = strings.TrimSpace(csec)
	} else if csec := os.Getenv("TELEMEETBOT_GOOGLE_CLIENT_SECRET"); csec != "" {
		c.Google.ClientSecret = strings.TrimSpace(csec)
	}
	if rurl := os.Getenv("GOOGLE_OAUTH_REDIRECT_URL"); rurl != "" {
		c.Google.RedirectURL = strings.TrimSpace(rurl)
	} else if rurl := os.Getenv("TELEMEETBOT_GOOGLE_REDIRECT_URL"); rurl != "" {
		c.Google.RedirectURL = strings.TrimSpace(rurl)
	}
	if tkey := os.Getenv("GOOGLE_OAUTH_TOKEN_ENCRYPTION_KEY"); tkey != "" {
		c.Google.TokenEncryptionKey = strings.TrimSpace(tkey)
	} else if tkey := os.Getenv("TELEMEETBOT_GOOGLE_TOKEN_ENCRYPTION_KEY"); tkey != "" {
		c.Google.TokenEncryptionKey = strings.TrimSpace(tkey)
	}
	if strings.TrimSpace(c.Google.ClientID) != "" && !c.Google.Enabled {
		c.Google.Enabled = true
	}
	if len(c.Google.Scopes) == 0 {
		c.Google.Scopes = []string{
			"openid",
			"https://www.googleapis.com/auth/userinfo.email",
			"https://www.googleapis.com/auth/userinfo.profile",
		}
	}
}

// Save writes the config back to disk (0600, atomic replace).
func (c *Config) Save(path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.saveLocked(path)
}

// saveLocked is Save without the mutex.
func (c *Config) saveLocked(path string) error {
	if path == "" {
		path = c.path
	}
	if path == "" {
		return errors.New("no config path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	out, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	c.path = path
	return os.Chmod(path, 0o600)
}

// Validate checks invariants that must hold before the bot starts.
func (c *Config) Validate() error {
	var problems []string
	if strings.TrimSpace(c.Telegram.Token) == "" {
		problems = append(problems, "telegram.token is empty")
	} else if !strings.Contains(c.Telegram.Token, ":") {
		problems = append(problems, "telegram.token does not look like <bot_id>:<secret>")
	}
	if len(c.Telegram.Admins) == 0 && !c.Telegram.FirstStartClaimsAdmin {
		problems = append(problems, "telegram.admins is empty and first_start_claims_admin is disabled: nobody could control the bot")
	}
	for _, id := range c.Telegram.Admins {
		if id <= 0 {
			problems = append(problems, "telegram.admins contains a non-positive id")
			break
		}
	}
	switch c.Meet.PresentMode {
	case "tab", "screen":
	default:
		problems = append(problems, `meet.present_mode must be "tab" or "screen"`)
	}
	switch strings.ToLower(strings.TrimSpace(c.Browser.GPU)) {
	case "", "off", "disable", "disabled", "none", "swiftshader", "angle", "swangle", "compatible", "meet", "meet-safe", "webgl", "auto", "default", "on", "hardware":
	default:
		problems = append(problems, `browser.gpu must be "off", "compatible", "swiftshader" or "auto"`)
	}
	if strings.TrimSpace(c.Meet.CaptureSource) == "" {
		problems = append(problems, "meet.capture_source is empty")
	}
	// The pool may be large (prod races 16 Psiphon exits): candidates
	// rotate through join_parallel slots, so pool size costs no extra
	// RAM. Cap only guards against a runaway generated config.
	if len(c.Meet.JoinEgresses) > 32 {
		problems = append(problems, "meet.join_egresses must list at most 32 egresses")
	}
	joinNames := map[string]bool{}
	joinProxies := map[string]bool{}
	for i, e := range c.Meet.JoinEgresses {
		if e.Name == "" {
			problems = append(problems, fmt.Sprintf("meet.join_egresses[%d].name is empty", i))
		} else if joinNames[strings.ToLower(e.Name)] {
			problems = append(problems, fmt.Sprintf("meet.join_egresses[%d].name %q is duplicated", i, e.Name))
		}
		joinNames[strings.ToLower(e.Name)] = true
		p := strings.TrimSpace(e.Proxy)
		if p == "" {
			problems = append(problems, fmt.Sprintf("meet.join_egresses[%d].proxy is empty", i))
			continue
		}
		// Two candidates on the same egress are not a race: Google's
		// guest gate is per exit IP, so a duplicated proxy only burns
		// RAM. Reject it at config time instead of silently racing
		// one egress against itself.
		if joinProxies[strings.ToLower(p)] {
			problems = append(problems, fmt.Sprintf("meet.join_egresses[%d].proxy duplicates an earlier egress; each candidate needs a different exit IP", i))
		}
		joinProxies[strings.ToLower(p)] = true
		if strings.EqualFold(p, "direct") || strings.EqualFold(p, "direct://") {
			continue
		}
		u, err := url.Parse(p)
		switch {
		case err != nil || u.Host == "":
			problems = append(problems, fmt.Sprintf("meet.join_egresses[%d].proxy is not a valid proxy URL (want scheme://host:port or \"direct\")", i))
		case u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h":
			problems = append(problems, fmt.Sprintf("meet.join_egresses[%d].proxy scheme must be http, https, socks5 or socks5h", i))
		}
	}
	if c.Meet.JoinParallel < 0 || c.Meet.JoinParallel > 6 {
		problems = append(problems, "meet.join_parallel must be within 0..6 (0 keeps the default of 3)")
	}
	if c.Meet.JoinStaggerSeconds != nil && (*c.Meet.JoinStaggerSeconds < 0 || *c.Meet.JoinStaggerSeconds > 15) {
		problems = append(problems, "meet.join_stagger_seconds must be within 0..15")
	}
	if c.Meet.JoinCandidateMemoryMB < 0 || c.Meet.JoinCandidateMemoryMB > 4096 {
		problems = append(problems, "meet.join_candidate_memory_mb must be within 0..4096 (0 keeps the 550 default)")
	}
	if c.Meet.JoinMemoryReserveMB < 0 || c.Meet.JoinMemoryReserveMB > 8192 {
		problems = append(problems, "meet.join_memory_reserve_mb must be within 0..8192 (0 keeps the 400 default)")
	}
	if c.Meet.PresentMode == "tab" && strings.Contains(strings.ToLower(c.Meet.CaptureSource), "entire screen") {
		problems = append(problems, `meet.capture_source looks like a screen source but present_mode is "tab"`)
	}
	if c.Media.DefaultVolume < 0 || c.Media.DefaultVolume > 100 {
		problems = append(problems, "media.default_volume must be within 0..100")
	}
	if c.Media.DefaultSpeed < 0.25 || c.Media.DefaultSpeed > 4 {
		problems = append(problems, "media.default_speed must be within 0.25..4")
	}
	if c.Limits.MaxSessions < 1 || c.Limits.MaxSessions > 8 {
		problems = append(problems, "limits.max_sessions must be within 1..8")
	}
	if strings.TrimSpace(c.Paths.DataDir) == "" {
		problems = append(problems, "paths.data_dir is empty")
	}
	if c.Download.Enabled {
		switch {
		case c.Download.TTLMinutes == 0:
			// 0 keeps the built-in default of 60; only negative is an error.
		case c.Download.TTLMinutes < 1:
			problems = append(problems, "download.ttl_minutes must be positive")
		case c.Download.TTLMinutes > 1440:
			problems = append(problems, "download.ttl_minutes must be at most 1440 (24h); the default policy is 60")
		}
		if c.Download.TimeoutSeconds == 0 || c.Download.TimeoutSeconds > 3600 {
			problems = append(problems, "download.timeout_seconds must be within 1..3600")
		}
		if c.Download.MaxSizeMB != 0 && (c.Download.MaxSizeMB < 1 || c.Download.MaxSizeMB > 8192) {
			problems = append(problems, "download.max_size_mb must be within 1..8192 (0 keeps the 2048 default)")
		}
		if c.Download.MaxConcurrent < 0 || c.Download.MaxConcurrent > 8 {
			problems = append(problems, "download.max_concurrent must be within 0..8")
		}
		if p := strings.TrimSpace(c.Download.Proxy); p != "" {
			u, err := url.Parse(p)
			switch {
			case err != nil || u.Host == "":
				problems = append(problems, "download.proxy is not a valid proxy URL (want scheme://host:port)")
			case u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h":
				problems = append(problems, "download.proxy scheme must be http, https, socks5 or socks5h")
			}
		}
		for i, fp := range c.Download.FallbackProxies {
			fp = strings.TrimSpace(fp)
			c.Download.FallbackProxies[i] = fp
			if fp == "" {
				problems = append(problems, "download.fallback_proxies entries must not be empty")
				continue
			}
			u, err := url.Parse(fp)
			switch {
			case err != nil || u.Host == "":
				problems = append(problems, fmt.Sprintf("download.fallback_proxies[%d] is not a valid proxy URL (want scheme://host:port)", i))
			case u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h":
				problems = append(problems, fmt.Sprintf("download.fallback_proxies[%d] scheme must be http, https, socks5 or socks5h", i))
			}
		}
		switch strings.ToLower(strings.TrimSpace(c.Download.Dir)) {
		case "/", "/etc", "/usr", "/bin", "/sbin", "/var", "/root", "/home":
			problems = append(problems, "download.dir must not be a system directory")
		}
		// The cookie jar must exist when named: a missing file would
		// otherwise surface as a per-download failure with a generic
		// yt-dlp error instead of a clear config problem.
		if cf := strings.TrimSpace(c.Download.CookiesFile); cf != "" {
			if info, err := os.Stat(cf); err != nil || info.IsDir() {
				problems = append(problems, "download.cookies_file must be an existing readable file (Netscape cookie jar)")
			}
		}
	}
	if c.Google.Enabled {
		if strings.TrimSpace(c.Google.ClientID) == "" {
			problems = append(problems, "google.client_id is required when google auth is enabled")
		}
		if strings.TrimSpace(c.Google.ClientSecret) == "" {
			problems = append(problems, "google.client_secret is required when google auth is enabled")
		}
		if strings.TrimSpace(c.Google.RedirectURL) == "" {
			problems = append(problems, "google.redirect_url is required when google auth is enabled")
		} else {
			u, err := url.Parse(c.Google.RedirectURL)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
				problems = append(problems, "google.redirect_url must be a valid http or https URL")
			}
		}
	}
	if c.Telegram.LocalBotAPI.Enabled {
		if c.Telegram.LocalBotAPI.APIID <= 0 {
			problems = append(problems, "telegram.local_bot_api.api_id must be positive")
		}
		if strings.TrimSpace(c.Telegram.LocalBotAPI.APIHash) == "" {
			problems = append(problems, "telegram.local_bot_api.api_hash must not be empty")
		}
		if c.Telegram.LocalBotAPI.HTTPPort < 1024 || c.Telegram.LocalBotAPI.HTTPPort > 65535 {
			problems = append(problems, "telegram.local_bot_api.http_port must be within 1024..65535")
		}
	}
	if c.Telegram.MaxFileSizeMB < 0 || c.Telegram.MaxFileSizeMB > 4000 {
		problems = append(problems, "telegram.max_file_size_mb must be within 0..4000")
	}
	if len(problems) > 0 {
		return errors.New("invalid config: " + strings.Join(problems, "; "))
	}
	return nil
}

// IsAdmin reports whether a Telegram user may control the bot.
func (c *Config) IsAdmin(userID int64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, id := range c.Telegram.Admins {
		if id == userID {
			return true
		}
	}
	return false
}

// AdminIDs returns a copy of the configured admin allow-list.
func (c *Config) AdminIDs() []int64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]int64, len(c.Telegram.Admins))
	copy(out, c.Telegram.Admins)
	return out
}

// ClaimAdmin records userID as the only admin (first /start flow).
// It returns true when the claim happened.
func (c *Config) ClaimAdmin(userID int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.Telegram.Admins) > 0 || !c.Telegram.FirstStartClaimsAdmin || userID <= 0 {
		return false
	}
	c.Telegram.Admins = []int64{userID}
	return true
}

// StateFile returns the persisted state file path.
func (c *Config) StateFile() string {
	return filepath.Join(c.Paths.DataDir, "state.json")
}

// MeetingsFile returns the SQLite database path for saved meetings.
func (c *Config) MeetingsFile() string {
	return filepath.Join(c.Paths.DataDir, "meetings.db")
}

// PlaylistsFile returns the SQLite database path for user playlists. It is a
// separate database from meetings.db on purpose: a damaged playlist library
// can be reset without touching saved meeting links.
func (c *Config) PlaylistsFile() string {
	return filepath.Join(c.Paths.DataDir, "playlists.db")
}

// UsersFile returns the SQLite database path for per-user preferences and
// session-queue metadata. It is separate from meetings.db and playlists.db
// for the same reason: resetting user settings must never touch saved
// meetings or playlist libraries.
func (c *Config) UsersFile() string {
	return filepath.Join(c.Paths.DataDir, "users.db")
}

// AddAdmin appends a Telegram user id to the admin allow-list. It returns
// false when the id is invalid or already present.
func (c *Config) AddAdmin(userID int64) bool {
	if userID <= 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range c.Telegram.Admins {
		if id == userID {
			return false
		}
	}
	c.Telegram.Admins = append(c.Telegram.Admins, userID)
	return true
}

// RemoveAdmin drops a Telegram user id from the allow-list. The last admin
// cannot be removed: that would lock every operator out of the bot.
func (c *Config) RemoveAdmin(userID int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.Telegram.Admins) <= 1 {
		return false
	}
	for i, id := range c.Telegram.Admins {
		if id != userID {
			continue
		}
		c.Telegram.Admins = append(c.Telegram.Admins[:i], c.Telegram.Admins[i+1:]...)
		return true
	}
	return false
}

// TokenPreview redacts the bot token for logs and UI.
func (c *Config) TokenPreview() string {
	t := strings.TrimSpace(c.Telegram.Token)
	if t == "" {
		return "(unset)"
	}
	if i := strings.Index(t, ":"); i > 0 {
		return t[:i] + ":***"
	}
	return "***"
}
