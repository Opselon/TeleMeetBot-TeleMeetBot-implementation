package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/launcher/flags"
	"github.com/go-rod/rod/lib/proto"
)

// defaultUserAgent is used when browser.user_agent is not configured. Meet
// refuses headless "HeadlessChrome" users, so we present a stock Chrome UA.
const defaultUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// launchOptions bundles everything launchBrowser needs.
type launchOptions struct {
	browser  BrowserConfig
	meet     MeetOptions
	userData string
	// keepUserData keeps userData on close instead of deleting it. It is set
	// only for a persistent per-user profile (see applyPersistentProfile):
	// the profile IS the user's own browser — its cookie store is where the
	// imported Google sign-in lives between sessions — so wiping it at the
	// end of a session would silently un-sign every next launch. A throwaway
	// temp profile keeps keepUserData false and is still deleted, so a
	// crashed or abandoned session cannot fill the disk with dead profiles.
	keepUserData bool
	// forMeet marks a real meeting session. Such a launch never runs without
	// a GL context (see gpuMode): Meet needs WebGL to publish presentation
	// video, and gpu:off otherwise shares a blank surface.
	forMeet bool
	// cacheDir points at a persistent HTTP cache directory reused across
	// launches. Empty disables the persistent cache. Chromium serializes
	// access to a cache directory with a lock file, and per-session profiles
	// keep cookies/storage isolated, so the cache never carries meeting state.
	cacheDir string
	// mediaProxy overrides opts.browser.Proxy for this launch. It is set by
	// Manager.applyMediaEgress when the download registry has proof the
	// configured proxy is rejected by the sources (YouTube bot-checks the
	// datacenter IP for the watch page exactly as it does for the innertube
	// API). Empty keeps browser.Proxy as configured.
	mediaProxy string
}

// detectProxy resolves the proxy for a browser launch. Resolution order:
//
//  1. An explicit browser.proxy is used as written, including the special
//     value "direct" which forces a completely unproxied launch and defeats
//     the ambient probe below. Without that escape hatch an operator whose
//     egress is fast and clean but who also runs a Tor listener (this host:
//     direct 165-232 MB/s vs Tor 0.4-2.8 MB/s, measured 2026-11-05) cannot
//     make the browser use direct at all: an empty browser.proxy and a
//     missing browser.proxy are the same string, so the ambient probe wins
//     either way.
//  2. TELEMEETBOT_PROXY applies when browser.proxy is unset.
//  3. Otherwise an ambient SOCKS5 listener (Tor on 127.0.0.1:9050 or the
//     Docker bridge host 172.17.0.1:9050) is used. That is the historical
//     zero-config path for hosts whose only clean egress is Tor.
func detectProxy(cfg BrowserConfig) string {
	p := strings.TrimSpace(strings.ToLower(cfg.Proxy))
	switch p {
	case "":
	case "direct", "direct://":
		return ""
	default:
		return strings.TrimSpace(cfg.Proxy)
	}
	if p := strings.TrimSpace(os.Getenv("TELEMEETBOT_PROXY")); p != "" {
		return p
	}
	candidates := []string{
		"127.0.0.1:9050",
		"172.17.0.1:9050",
		"host.docker.internal:9050",
	}
	for _, addr := range candidates {
		conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return "socks5://" + addr
		}
	}
	return ""
}

// GPU backend modes accepted by browser.gpu.
const (
	// GPUModeOff disables the GPU process: Chromium composites the shared tab
	// in software without SwiftShader's per-frame GL round trips. Cheapest
	// mode, but it also tears down the GPU process entirely, so pages get no
	// WebGL context at all — Google Meet's media pipeline needs one before it
	// will publish a presentation video track.
	GPUModeOff = "off"
	// GPUModeCompatible keeps the cheap software compositor (no per-frame GL
	// round trip for the shared tab) but still brings up ANGLE/SwiftShader so
	// pages get a working WebGL context. This is the mode Meet sessions run in.
	GPUModeCompatible = "compatible"
	// GPUModeSwiftShader forces ANGLE/SwiftShader software GL for everything,
	// compositing included.
	GPUModeSwiftShader = "swiftshader"
	// GPUModeAuto leaves the compositor choice to Chromium (real-GPU hosts).
	GPUModeAuto = "auto"
)

// gpuMode resolves browser.gpu for one launch. forMeet marks a real meeting
// session: those must never run on GPUModeOff, because a GPU-less Chromium
// gives Google Meet's publisher no WebGL and no video encoder path — the
// session then shares a blank surface while audio keeps flowing. "off" is
// still honoured for capture tests and media/publish probes, where WebGL is
// irrelevant and the cheaper flags are what an operator asked for.
func gpuMode(cfg BrowserConfig, forMeet bool) string {
	switch strings.ToLower(strings.TrimSpace(cfg.GPU)) {
	case "":
		if cfg.Headless {
			if forMeet {
				return GPUModeCompatible
			}
			return GPUModeOff
		}
		return GPUModeAuto
	case "default":
		return GPUModeAuto
	case GPUModeOff, "disable", "disabled", "none":
		if forMeet {
			// Never launch Meet without a GL context: it silently stops
			// publishing video (see gpuMode's doc).
			return GPUModeCompatible
		}
		return GPUModeOff
	case GPUModeCompatible, "meet", "meet-safe", "webgl":
		return GPUModeCompatible
	case GPUModeSwiftShader, "angle", "swangle":
		return GPUModeSwiftShader
	case GPUModeAuto, "on", "hardware":
		if forMeet && cfg.Headless {
			return GPUModeCompatible
		}
		return GPUModeAuto
	default:
		return GPUModeAuto
	}
}

// launchFlags is the Chromium command line for one browser (pure so the flag
// contract is testable without launching anything).
func launchFlags(cfg BrowserConfig, meet MeetOptions, forMeet bool) []string {
	src := captureSource(cfg, meet)
	out := []string{
		"disable-dev-shm-usage",
		"disable-background-timer-throttling",
		"disable-backgrounding-occluded-windows",
		"disable-renderer-backgrounding",
		"disable-notifications",
		"disable-crash-reporter",
		"disable-blink-features=AutomationControlled",
		"autoplay-policy=no-user-gesture-required",
		// Do NOT set use-fake-device-for-media-stream or use-fake-ui-for-media-stream.
		// fake-device replaces every capture with Chromium's green test pattern, and
		// fake-ui makes getDisplayMedia auto-pick a *screen* source that either fails
		// to start (NotReadableError) or falls back to that same green pattern —
		// both end up presenting a green rectangle instead of the media tab.
		// Camera/mic permissions are granted through CDP instead (see grantMedia).
		"enable-usermedia-screen-capturing",
		"auto-select-desktop-capture-source=" + src,
		"auto-select-tab-capture-source-by-title=" + src,
		fmt.Sprintf("window-size=%d,%d", widthOf(cfg), heightOf(cfg)),
		// Headless Chrome exposes one virtual display; this sizes it so tab-capture
		// (and therefore the Meet share) is not stuck at 800x600.
		fmt.Sprintf("screen-info={%dx%d}", widthOf(cfg), heightOf(cfg)),
		"lang=" + languageOf(cfg),
		"accept-lang=" + languageOf(cfg),
		"user-agent=" + userAgentOf(cfg),
		// Prevent WebRTC from degrading outbound presentation bitrate under moderate CPU load.
		"webrtc-max-cpu-consumption-percentage=100",
		// Allow fast direct ICE candidate negotiation without mDNS delays.
		"disable-features=WebRtcHideLocalIpsWithMdns",
	}
	switch gpuMode(cfg, forMeet) {
	case GPUModeSwiftShader:
		out = append(out, "enable-unsafe-swiftshader", "use-gl=angle", "use-angle=swiftshader", "disable-gpu-sandbox")
	case GPUModeCompatible:
		// SwiftShader exists only to hand pages a WebGL context; the frame
		// pipeline (raster + display compositing) stays on the CPU paths that
		// made gpu:off cheap, so a 2-core box keeps its headroom.
		out = append(out,
			"enable-unsafe-swiftshader", "use-gl=angle", "use-angle=swiftshader", "disable-gpu-sandbox",
			"disable-gpu-compositing", "disable-gpu-rasterization",
		)
	case GPUModeOff:
		out = append(out, "disable-gpu")
	}
	return append(out, cfg.ExtraArgs...)
}

// primaryEgressLabel renders the configured (blocked) primary egress for the
// launch log line; "direct" when none is configured.
func primaryEgressLabel(opts launchOptions) string {
	if p := strings.TrimSpace(opts.browser.Proxy); p != "" {
		return p
	}
	return "direct"
}

// meetEgressWord renders whether the meet tab rides the proxy or bypasses it,
// for the launch log line — the two egress splits are exactly what
// browser.meet_via_proxy toggles.
func meetEgressWord(cfg BrowserConfig) string {
	if cfg.MeetViaProxy {
		return "the proxy"
	}
	return "direct egress"
}

// mediaBrowserCfg returns the browser config whose proxy is the media-tab
// override when one was chosen (see Manager.applyMediaEgress), otherwise the
// launch's own config unchanged.
func mediaBrowserCfg(opts launchOptions) BrowserConfig {
	cfg := opts.browser
	if p := strings.TrimSpace(opts.mediaProxy); p != "" {
		// A proxy that lost to YouTube once must not be handed to the media
		// tab again; the override replaces it for this whole launch.
		cfg.Proxy = p
	}
	return cfg
}

// launchBrowser starts Chromium with the flags needed to join Meet and share a
// tab automatically (no screen picker dialog, no user gesture). The returned
// close function must be called exactly once (it is idempotent).
func launchBrowser(opts launchOptions, log Logger) (*rod.Browser, func(), error) {
	cfg := mediaBrowserCfg(opts)
	bin, err := ResolveBrowser(cfg, log)
	if err != nil {
		return nil, nil, err
	}

	l := launcher.New().
		Bin(bin).
		NoSandbox(true).
		Leakless(true) // reaps the whole tree even if our process dies

	if cfg.Headless {
		l.Set("headless", "new")
	} else {
		l.Headless(false)
	}
	if proxy := detectProxy(cfg); proxy != "" {
		l.Proxy(proxy)
		// Historical split: media through the proxy, Meet direct (Google was
		// assumed friendlier to the host's own IP than to a proxied one).
		// Live evidence 2026-11-10 says the opposite for datacenter hosts:
		// Hetzner's IP was served the host gate on EVERY entry attempt while
		// a WARP/proxied egress walked through, so browser.meet_via_proxy
		// keeps the Google domains OUT of the bypass list.
		bypass := "meet.google.com;*.google.com;accounts.google.com;localhost;127.0.0.1;<local>;172.16.0.0/12;10.0.0.0/8;192.168.0.0/16"
		if cfg.MeetViaProxy {
			bypass = "localhost;127.0.0.1;<local>"
		}
		l.Set("proxy-bypass-list", bypass)
		if opts.mediaProxy != "" {
			log.Infof("[PIPELINE:browser] media proxy enabled: %s (primary %s was blocked by the source; meet rides %s)", proxy, primaryEgressLabel(opts), meetEgressWord(cfg))
		} else {
			log.Infof("[PIPELINE:browser] browser proxy enabled: %s (meet rides %s)", proxy, meetEgressWord(cfg))
		}
	}

	for _, f := range launchFlags(cfg, opts.meet, opts.forMeet) {
		if name, vals, ok := splitArg(f); ok {
			l.Set(flags.Flag(name), vals...)
		}
	}

	// Headless mode has no virtual display; when headless=false attach to the
	// configured X display (e.g. Xvfb :99).
	if !cfg.Headless && strings.TrimSpace(cfg.Display) != "" {
		l.Env("DISPLAY=" + cfg.Display)
	}

	dir := ""
	if opts.userData != "" {
		dir = opts.userData
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, nil, err
		}
		l.UserDataDir(dir)
	}

	// Persistent HTTP cache: a dedicated directory inside the app data dir,
	// separate from the throwaway per-session profile, so reusable static
	// resources (fonts, JS bundles) survive profile teardown. Chromium takes
	// an exclusive lock per cache dir, so concurrent processes never share
	// one; each launch points at its own namespaced subdir.
	if opts.cacheDir != "" {
		if err := os.MkdirAll(opts.cacheDir, 0o700); err != nil {
			return nil, nil, fmt.Errorf("create browser cache dir: %w", err)
		}
		l.Set("disk-cache-dir", opts.cacheDir)
	}
	// Bound the on-disk cache so a long-lived volume cannot fill up. 256 MiB
	// is generous for Meet's static assets and well under typical VPS disk.
	l.Set("disk-cache-size", "268435456")

	url, err := l.Launch()
	if err != nil {
		return nil, nil, fmt.Errorf("launch chromium %s: %w", bin, err)
	}
	b := rod.New().ControlURL(url)
	if err := b.Connect(); err != nil {
		l.Kill()
		return nil, nil, fmt.Errorf("connect to chromium: %w", err)
	}
	grantMedia(b, log)

	var closeOnce sync.Once
	closeFn := func() {
		closeOnce.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan struct{})
			go func() {
				_ = b.Close()
				close(done)
			}()
			select {
			case <-done:
			case <-ctx.Done():
			}
			l.Kill()
			// A persistent profile is the user's own browser state: never
			// wipe it. Before this guard the close deleted EVERY
			// user-data-dir, including <profile_dir>/<owner>/, so the
			// "persistent profile" never survived a session and the sign-in
			// only worked because the jar was re-injected fresh at every
			// launch. A throwaway temp profile is still deleted.
			if dir != "" && !opts.keepUserData {
				_ = os.RemoveAll(dir)
			}
		})
	}
	return b, closeFn, nil
}

// grantMedia pre-authorizes camera/microphone for Meet via CDP. The old
// --use-fake-ui-for-media-stream switch did this too, but it also hijacked
// getDisplayMedia into choosing a screen source, which broke tab sharing.
func grantMedia(b *rod.Browser, log Logger) {
	err := proto.BrowserGrantPermissions{
		Origin: "https://meet.google.com",
		Permissions: []proto.BrowserPermissionType{
			proto.BrowserPermissionTypeAudioCapture,
			proto.BrowserPermissionTypeVideoCapture,
		},
	}.Call(b)
	if err != nil {
		log.Warnf("[PIPELINE:browser] grant camera/mic permission: %v", err)
		return
	}
	log.Infof("[PIPELINE:browser] camera/mic permission granted for meet.google.com")
}

// captureSource picks the auto-select value Chromium uses to answer
// getDisplayMedia without showing the picker.
func captureSource(cfg BrowserConfig, meet MeetOptions) string {
	if src := strings.TrimSpace(meet.CaptureSource); src != "" {
		return src
	}
	if meet.PresentMode == "screen" {
		return "Entire screen (monitor 1)"
	}
	return "TeleMeet Media"
}

func widthOf(cfg BrowserConfig) int {
	if cfg.WindowWidth > 0 {
		return cfg.WindowWidth
	}
	return 1920
}

func heightOf(cfg BrowserConfig) int {
	if cfg.WindowHeight > 0 {
		return cfg.WindowHeight
	}
	return 1080
}

func languageOf(cfg BrowserConfig) string {
	if cfg.Lang != "" {
		return cfg.Lang
	}
	return "en-US"
}

func userAgentOf(cfg BrowserConfig) string {
	if cfg.UserAgent != "" {
		return cfg.UserAgent
	}
	return defaultUserAgent
}

// splitArg parses "name=value" or bare "name" extra CLI args.
func splitArg(a string) (name string, vals []string, ok bool) {
	a = strings.TrimSpace(a)
	if a == "" {
		return "", nil, false
	}
	if strings.Contains(a, "=") {
		parts := strings.SplitN(a, "=", 2)
		return parts[0], strings.Split(parts[1], ","), true
	}
	return a, nil, true
}

// checkExecutable verifies a browser path exists and is executable.
func checkExecutable(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("browser path is empty")
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("browser not found at %s: %w", path, err)
	}
	if info.IsDir() {
		return fmt.Errorf("browser path %s is a directory", path)
	}
	if runtime.GOOS == "windows" {
		// Windows has no executable permission bits: os.Stat reports 0666 for
		// every regular file, so the Unix bit check below would reject Chrome
		// itself. A known executable extension is the platform's check.
		switch strings.ToLower(filepath.Ext(path)) {
		case ".exe", ".com", ".bat", ".cmd", "":
			return nil
		default:
			return fmt.Errorf("%s does not look like an executable (extension %s)", path, filepath.Ext(path))
		}
	}
	if info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not executable", path)
	}
	return nil
}

// ResolveBrowser finds a usable Chromium: explicit config first, then PATH, then
// well-known package locations. It never downloads anything (the Docker image
// ships Chromium; on bare metal the wizard installs it).
func ResolveBrowser(cfg BrowserConfig, log Logger) (string, error) {
	if path := strings.TrimSpace(cfg.Executable); path != "" {
		if err := checkExecutable(path); err != nil {
			return "", err
		}
		return path, nil
	}
	if env := strings.TrimSpace(os.Getenv("TELEMEETBOT_BROWSER")); env != "" {
		if err := checkExecutable(env); err == nil {
			return env, nil
		}
	}
	if p, ok := launcher.LookPath(); ok {
		return p, nil
	}
	for _, p := range []string{
		"/usr/bin/chromium", "/usr/bin/chromium-browser", "/usr/lib/chromium/chromium",
		"/usr/lib/chromium-browser/chromium-browser", "/snap/bin/chromium",
		"/opt/chrome-for-testing/chrome-linux64/chrome",
	} {
		if err := checkExecutable(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("no chromium found: install chromium or set browser.executable (e.g. chromium, google-chrome)")
}

// newPage creates a page and applies the UA override so pages do not see a
// HeadlessChrome user agent.
func newPage(b *rod.Browser, cfg BrowserConfig) (*rod.Page, error) {
	if b == nil {
		// A nil browser means acquisition was faked or failed silently: say so
		// instead of dereferencing the pointer and crashing the whole session
		// goroutine. Every caller surfaces this as a normal stage error, which
		// is exactly how a missing tab should be reported.
		return nil, errors.New("no browser available: Chromium was not launched")
	}
	p, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		return nil, err
	}
	_, _ = p.EvalOnNewDocument(`
		try {
			Object.defineProperty(navigator, 'webdriver', { get: () => undefined });
			window.chrome = window.chrome || { runtime: {} };
		} catch (e) {}
	`)
	req := &proto.NetworkSetUserAgentOverride{
		UserAgent:      userAgentOf(cfg),
		AcceptLanguage: languageOf(cfg) + ",en;q=0.9",
		Platform:       "Win32",
	}
	if err := p.SetUserAgent(req); err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}
