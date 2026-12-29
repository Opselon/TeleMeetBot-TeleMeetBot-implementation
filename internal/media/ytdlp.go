package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ytdlpResult is what a yt-dlp fetch yields.
type ytdlpResult struct {
	Path        string
	ContentType string
	Bytes       int64
	Transcoded  bool
	Note        string
	// Selected is the format yt-dlp reports it chose, parsed from the run's
	// own --print output. Zero value = not reported.
	Selected SelectedFormat
}

// maxExecRetries bounds retries on a transient yt-dlp failure.
const maxExecRetries = 2

// proxyBlocked reports whether a yt-dlp failure is an egress block rather
// than a genuine "this URL cannot be downloaded" verdict. These are the two
// shapes YouTube uses to wall off a single datacenter egress at the API
// layer:
//
//   - "Unable to download API page: N bytes read (caused by <IncompleteRead>)"
//   - YouTube truncates the innertube response mid-body, which is a
//     per-IP rate limit, not a property of the video.
//   - "Sign in to confirm you're not a bot" - the datacenter IP itself is
//     flagged.
//
// Neither says anything about the requested media, so both are worth a
// different route. Everything else (unsupported URL, missing format,
// age-restricted content) is a real verdict and must NOT burn a fallback.
func proxyBlocked(stderr []byte) bool {
	t := strings.ToLower(string(stderr))
	// Covers the bare http.client marker ("IncompleteRead(...)") and yt-dlp's
	// wrapped form ("<IncompleteRead: N bytes read>"). Matching the short
	// stem keeps this from drifting with yt-dlp's phrasing.
	if strings.Contains(t, "incomplet") {
		return true
	}
	return strings.Contains(t, "sign in to confirm you're not a bot") ||
		strings.Contains(t, "sign in to confirm you’re not a bot") ||
		strings.Contains(t, "http error 429") ||
		strings.Contains(t, "http error 403") ||
		strings.Contains(t, "unable to download api page") ||
		strings.Contains(t, "unable to download webpage") ||
		strings.Contains(t, "unable to download video data") ||
		strings.Contains(t, "tls/ssl connection has been closed") ||
		strings.Contains(t, "connection has been closed") ||
		strings.Contains(t, "connection reset") ||
		strings.Contains(t, "sslerror") ||
		strings.Contains(t, "ssleoferror") ||
		strings.Contains(t, "proxyerror") ||
		strings.Contains(t, "unable to connect to proxy")
}

// unreachableProxy reports whether a yt-dlp failure is a PROXY-side transport
// failure — the route itself is dead (nothing listening, the tunnel refused the
// connection, the SOCKS handshake never completed) — as opposed to the source
// refusing this egress.
//
// The distinction matters for pacing, not for ladder order. A source refusal
// ("Sign in to confirm you're not a bot", HTTP 429) can flip between attempts,
// so the historical bounded retries are worth their cost. A dead listener
// cannot: every retry of the same argv talks to the same closed port. Verified
// live 2026-11-09 — a configured fallback whose port had moved from the docker
// bridge to loopback spent 3 attempts and ~22 s producing
// "Unable to download API page: [Errno 111] Connection refused", and the
// resulting mark then steered the media browser away from a route that had in
// fact never been asked anything. Failing the route on the FIRST attempt keeps
// the ladder's total latency honest and lets the next route answer.
func unreachableProxy(stderr []byte) bool {
	t := strings.ToLower(string(stderr))
	return strings.Contains(t, "connection refused") ||
		strings.Contains(t, "[errno 111]") ||
		strings.Contains(t, "unable to connect to proxy") ||
		strings.Contains(t, "proxyerror") ||
		strings.Contains(t, "failed to establish a new connection")
}

// stderrOf pulls the embedded yt-dlp stderr text out of a wrapped fetch
// error (the %w in "yt-dlp: exit status 1: ERROR: ..."). The ladder decision
// reads the real diagnosis, not a bare "exit status 1".
func stderrOf(err error) []byte {
	if err == nil {
		return nil
	}
	return []byte(err.Error())
}

// transientFailure reports whether a subprocess failure looks like a
// short-lived transport problem (connection reset, broken pipe, TLS EOF)
// rather than a completed run that returned a verdict. The diagnosis lives in
// yt-dlp's stderr, so both the error text and the stderr are inspected. The
// historical behaviour retried these, and the retry counters the logs rely on
// come from that contract.
func transientFailure(err error, stderr []byte) bool {
	t := strings.ToLower(string(stderr))
	if err != nil {
		t += " " + strings.ToLower(err.Error())
	}
	return strings.Contains(t, "connection reset") ||
		strings.Contains(t, "broken pipe") ||
		strings.Contains(t, "eof") ||
		strings.Contains(t, "no such file or directory")
}

// egresses returns the ordered ladder of egresses a YouTube download may use.
//
// DIRECT FIRST. The empty string means "direct connection" — no proxy, no
// custom DNS, nothing an end user would have to configure. Verified live:
// unproxied egress extracts and downloads YouTube cleanly on an ordinary
// server, while a proxy that YouTube has throttled (rotating free pools are
// the textbook case) is what actually returns "Sign in to confirm you're not
// a bot" and "TLS/SSL connection has been closed (EOF)". Running the direct
// route first therefore satisfies both directions at once: a zero-config
// install works out of the box, and a partially-blocked proxy stops being
// able to take the whole feature down.
//
// Configured proxies follow in operator order (primary first, then each
// fallback) and are only reached when the direct route returns an
// egress-shaped refusal. An operator whose network genuinely needs a proxy
// therefore keeps exactly the previous behaviour; one whose proxy is the
// problem instead gets a working download.
func (m *Manager) egresses() []string {
	out := []string{""} // direct, always first
	if p := strings.TrimSpace(m.opts.Proxy); p != "" {
		out = append(out, p)
	}
	for _, p := range m.opts.FallbackProxies {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// egressLabel renders one ladder entry for a log line. The direct entry is
// labelled "direct" rather than printed as an empty string, so an operator
// reading the log can tell "no proxy was used" apart from "proxy unknown".
func egressLabel(proxy string) string {
	if strings.TrimSpace(proxy) == "" {
		return "direct"
	}
	return proxy
}

// ytdlpClientCapabilities guards the client configuration passed to the
// YouTube extractor against an installed yt-dlp that does not understand it.
// `player_client` landed in yt-dlp 2024.03.05 and the ability to LIST a
// client's own supported values landed later still, so a binary from a distro
// backport or a pinned older release silently rejects the argv with a
// non-obvious error. Ask yt-dlp itself which clients it supports (and only
// fall back to the documented ladder when it cannot say) rather than assuming
// the shipped binary understands every flag we pass.
//
// Probe shape: `yt-dlp --list-extractor-args youtube` prints the arguments
// the youtube extractor accepts plus, on new-enough builds, the values each
// accepts. On older builds it exits 0 with only the argument names, so the
// returned list is only a subset guard: unknown-clients are filtered, and
// when the list itself is missing we keep the configured order as-is.
type ytdlpClientCapabilities struct {
	// clients is the set of client names yt-dlp reported support for. Empty
	// means "the probe could not enumerate" — callers must keep the
	// configured list unchanged rather than discarding it.
	clients map[string]bool
	// version reports the yt-dlp release the probe asked the binary for.
	// Empty means it did not need to (the capability list answered) or the
	// binary would not say.
	version string
}

// ytdlpMinClientListVersion is the first release known to enumerate accepted
// client values for `player_client`. Older builds only print argument names;
// for those the configured list is used as-is.
const ytdlpMinClientListVersion = "2025.01.15"

// parseYTDLPVersion extracts the dotted release number from a `yt-dlp
// --version` line ("2026.10.26" from "2026.10.26@master"). Exactly three
// numeric components; anything else (a tag prefix, a four-part build number,
// garbage) reports not-ok so the caller never assumes support.
func parseYTDLPVersion(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return "", false
	}
	// Strip a channel/build suffix: "2026.10.26@master" -> "2026.10.26".
	if i := strings.IndexAny(line, "@ "); i > 0 {
		line = line[:i]
	}
	parts := strings.Split(line, ".")
	if len(parts) != 3 {
		return "", false
	}
	for _, p := range parts {
		if p == "" {
			return "", false
		}
		for _, r := range p {
			if r < '0' || r > '9' {
				return "", false
			}
		}
	}
	return line, true
}

// ytdlpVersionAtLeast reports whether the reported version is not older than
// target. Both must parse (three dotted numeric components); a version that
// cannot be parsed reports false so an unknown binary is never assumed to be
// newer than something it may not support.
func ytdlpVersionAtLeast(reported, target string) bool {
	r, ok := parseYTDLPVersion(reported)
	if !ok {
		return false
	}
	t, ok := parseYTDLPVersion(target)
	if !ok {
		return false
	}
	rp := strings.Split(r, ".")
	tp := strings.Split(t, ".")
	for i := range tp {
		if i >= len(rp) {
			return false
		}
		ri, _ := strconv.Atoi(rp[i])
		ti, _ := strconv.Atoi(tp[i])
		if ri != ti {
			return ri > ti
		}
	}
	return true
}

// youtubeClientOrder is the documented client ladder for the YouTube
// extractor. yt-dlp's OWN defaults since 2026.10.21 are
// ('tv_samsung','visionos','web') — those are the clients YouTube still
// serves on an egress it has flagged for the android/ios/web challenge
// ("Sign in to confirm you're not a bot"), verified live: a video that
// hard-bot-checks android/ios/web on every route still extracts cleanly
// through tv_samsung+visionos over Tor. The mobile clients stay in the
// ladder as cheap first attempts on a clean egress (they skip the web
// challenge entirely); tv_samsung/visionos are the ones that recover a
// flagged egress, and web stays last as the documented catch-all.
// Mirror this order in whatever survives filtering.
var youtubeClientOrder = []string{"tv_samsung", "visionos", "android", "ios", "web"}

// ytdlpClientAddedVersion maps a YouTube player client to the first yt-dlp
// release that understands it. Before yt-dlp could enumerate its accepted
// clients this is the only way to keep the argv honest on an older binary:
// passing a client the extractor has never heard of makes yt-dlp warn and
// skip it (harmless), but a binary old enough to reject `player_client`
// entirely exits with a non-obvious error. The version floor is therefore
// only consulted when the capability probe could not answer.
var ytdlpClientAddedVersion = map[string]string{
	"android":    "2024.03.05", // player_client itself landed here
	"ios":        "2024.03.05",
	"web":        "2024.03.05",
	"visionos":   "2026.08.19", // #17184
	"tv_samsung": "2026.10.21", // #17723, then made a default in #17805
}

// configuredYouTubeClients returns the client list the argv should carry,
// filtered by what the installed yt-dlp reports it supports. unsupported is
// the subset of requested clients the binary rejected (for diagnostics).
func configuredYouTubeClients(requested []string, caps *ytdlpClientCapabilities) (kept, unsupported []string) {
	if caps == nil || len(caps.clients) == 0 {
		return dedupeClients(requested), nil
	}
	for _, c := range dedupeClients(requested) {
		if caps.clients[strings.ToLower(strings.TrimSpace(c))] {
			kept = append(kept, c)
			continue
		}
		unsupported = append(unsupported, c)
	}
	return kept, unsupported
}

// dedupeClients removes repeats and blanks while preserving order.
func dedupeClients(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range in {
		c = strings.ToLower(strings.TrimSpace(c))
		if c == "" || seen[c] {
			continue
		}
		// "youtube:player_client=android,ios,web" may arrive as one argv
		// token; split it on commas so a partially-populated extract still
		// filters correctly.
		for _, part := range strings.Split(c, ",") {
			part = strings.TrimSpace(part)
			if part == "" || seen[part] {
				continue
			}
			seen[part] = true
			out = append(out, part)
		}
	}
	return out
}

// playerClientArgValue extracts the client list from a `--extractor-args
// youtube:player_client=...` argv pair, or "" when the pair is absent.
func playerClientArgValue(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "--extractor-args" {
			continue
		}
		v := args[i+1]
		if !strings.HasPrefix(v, "youtube:") {
			continue
		}
		for _, kv := range strings.Split(strings.TrimPrefix(v, "youtube:"), ";") {
			kv = strings.TrimSpace(kv)
			if after, ok := stringsCutPrefix(kv, "player_client="); ok {
				return after
			}
		}
	}
	return ""
}

// stringsCutPrefix is strings.CutPrefix for Go 1.19-era compatibility of the
// helper set (the module builds across several Go versions).
func stringsCutPrefix(s, prefix string) (string, bool) {
	if !strings.HasPrefix(s, prefix) {
		return s, false
	}
	return s[len(prefix):], true
}

// probeYTDLPVersion asks the installed yt-dlp its release ("2026.10.26").
// Empty means the binary could not or would not say; callers must keep their
// configured client ladder unchanged rather than guessing. Bounded hard: a
// probe must never hang the download it is supposed to protect.
func (m *Manager) probeYTDLPVersion(ctx context.Context, bin string) string {
	if m.ytdlpVersionProbe != nil {
		return m.ytdlpVersionProbe(ctx, bin)
	}
	defer func() {
		if r := recover(); r != nil {
			m.log.Warnf("[PIPELINE:download] youtube version probe panicked (%v)", r)
		}
	}()
	vctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var out strings.Builder
	cmd := exec.CommandContext(vctx, bin, "--version")
	setProcessGroup(cmd)
	cmd.Stdout = &boundedWriter{w: &out, max: 4 * 1024}
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		return ""
	}
	line := out.String()
	if i := strings.IndexByte(line, '\n'); i > 0 {
		line = line[:i]
	}
	if v, ok := parseYTDLPVersion(line); ok {
		return v
	}
	return ""
}

// probeYouTubeClientCapabilities asks the installed yt-dlp which YouTube
// clients it supports. Failures are never fatal — the probe returns an empty
// capability set, and the caller falls back to the configured client list.
func (m *Manager) probeYouTubeClientCapabilities(ctx context.Context, bin string) *ytdlpClientCapabilities {
	defer func() {
		if r := recover(); r != nil {
			m.log.Warnf("[PIPELINE:download] youtube client probe panicked (%v); using configured client list", r)
		}
	}()
	// One short-lived subprocess, bounded hard: a probe must never hang the
	// download it is supposed to protect.
	pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	args := []string{"--list-extractor-args", "youtube"}
	var stdout strings.Builder
	cmd := exec.CommandContext(pctx, bin, args...)
	setProcessGroup(cmd)
	cmd.Stdout = &boundedWriter{w: &stdout, max: 512 * 1024}
	cmd.Stderr = nil
	if err := cmd.Run(); err != nil {
		// `--list-extractor-args` was REMOVED in yt-dlp 2026.x (the option
		// no longer exists, so the binary exits 2 with "no such option").
		// That is not "an older binary" — it is a NEWER one that cannot
		// answer the question this way anymore, and the historical
		// "keep the configured list" fallback silently keeps a ladder that
		// may name clients yt-dlp no longer honours. Recover by asking
		// `--version` instead: the release number determines which clients
		// the extractor understands (see ytdlpClientAddedVersion), so the
		// argv still only carries clients the binary supports.
		version := m.probeYTDLPVersion(ctx, bin)
		if version == "" {
			// Neither probe could answer: keep the configured ladder as-is.
			m.log.Infof("[ PIPELINE:download] youtube client probe unavailable (%v); keeping configured client list", err)
			return &ytdlpClientCapabilities{}
		}
		clients := map[string]bool{}
		for _, c := range youtubeClientOrder {
			if floor, ok := ytdlpClientAddedVersion[c]; ok && ytdlpVersionAtLeast(version, floor) {
				clients[c] = true
			}
		}
		m.log.Infof("[PIPELINE:download] youtube client probe: --list-extractor-args unsupported (yt-dlp %s); validated clients via version: %v", version, clients)
		return &ytdlpClientCapabilities{clients: clients, version: version}
	}
	caps := &ytdlpClientCapabilities{clients: map[string]bool{}}
	// Typical output: "    player_client: android, ios, web, ...". Any
	// comma-separated list attached to player_client counts.
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "player_client") {
			continue
		}
		rest := strings.TrimPrefix(line, "player_client")
		rest = strings.TrimLeft(rest, " \t=:")
		for _, c := range strings.FieldsFunc(rest, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
			c = strings.ToLower(strings.TrimSpace(c))
			if c != "" {
				caps.clients[c] = true
			}
		}
	}
	return caps
}

// youtubeExtractorArgs builds the `--extractor-args youtube:...` pairs for
// one run: mobile clients first (not subject to the web client's bot
// challenges), web last, and player_skip=configs to avoid the challenge-script
// round trips the JS engine would otherwise have to solve. Each key gets its
// own argv pair — a ";" separator would trip the shell-free argv contract.
// `caps` may be nil.
func youtubeExtractorArgs(caps *ytdlpClientCapabilities) (pairs []string, dropped []string) {
	kept, dropped := configuredYouTubeClients(youtubeClientOrder, caps)
	if len(kept) == 0 {
		// Every requested client was reported unsupported: keep the documented
		// order anyway. yt-dlp's own list can lag the extractor (a client
		// listed as unknown still works when the extractor accepts it), and an
		// argv with no clients at all is a guaranteed extraction failure.
		kept = youtubeClientOrder
		dropped = nil
	}
	pairs = []string{
		"--extractor-args", "youtube:player_client=" + strings.Join(kept, ","),
		"--extractor-args", "youtube:player_skip=configs",
	}
	return pairs, dropped
}

// ytdlpArgs builds the vetted argv for one yt-dlp run. proxy is the egress
// that run must use; the empty string means a direct connection (no --proxy
// flag at all).
func (m *Manager) ytdlpArgs(u, id, quality, subLang, proxy string) []string {
	return m.ytdlpArgsMax(u, id, quality, subLang, proxy, m.opts.MaxBytes)
}

// ytdlpArgsMax is ytdlpArgs with an explicit --max-filesize ceiling (the
// per-request override).
func (m *Manager) ytdlpArgsMax(u, id, quality, subLang, proxy string, maxBytes int64) []string {
	args := []string{
		"--no-playlist", // one item, never a playlist avalanche
		"--no-warnings",
		"--newline",
		"--no-check-certificate", // the SSRF gate already validated the host
		// Network resilience. The proxied egress (WARP/free-pool xray inbound
		// on 172.17.0.1:3339) periodically tears sockets down mid-handshake:
		// the extractor then reports "Unable to download API page:
		// TLS/SSL connection has been closed (EOF)" and, without retries below,
		// the whole session dies on a single dropped TLS handshake.
		"--retries", "10", // -R: HTTP/network attempts, covers TLS EOF resets
		"--extractor-retries", "3",
		"--file-access-retries", "3",
		// Typed sleeps use the TYPE:EXPR form (colon, not equals): yt-dlp
		// rejects "file_access=1" with "invalid http retry sleep expression".
		"--retry-sleep", "http:1:4", // bounded backoff between network retries
		"--retry-sleep", "extractor:1",
		"--retry-sleep", "file_access:1",
		"--socket-timeout", "30", // a hung socket must not pin the download
	}
	// Work around YouTube Innertube API datacenter blocking and TLS drops:
	// emulate mobile (android/ios) client API endpoints which are not subject
	// to the web client bot challenges and TLS EOF resets. The client list is
	// validated against the installed yt-dlp's own reported capabilities; a
	// probe failure keeps the documented ladder unchanged.
	ext, droppedClients := youtubeExtractorArgs(m.ytdlpCaps)
	args = append(args, ext...)
	if len(droppedClients) > 0 {
		m.log.Warnf("[PIPELINE:download] %s: yt-dlp does not list youtube client(s) %q; using %q", id, droppedClients, ext)
	}
	args = append(args,
		// Maximize download throughput across network interface:
		// Multi-threaded fragment fetching + optimized HTTP chunk and buffer sizes.
		"--concurrent-fragments", "8",
		"--buffer-size", "1024K",
		"--http-chunk-size", "10M",
		// Real-time progress output for live progress reporting:
		"--progress",
		"--progress-delta", "0.5",
		"--progress-template", "download:%(progress.downloaded_bytes)s/%(progress.total_bytes)s/%(progress.total_bytes_estimate)s/%(progress.speed)s",
	)
	// Datacenter egress is bot-blocked by YouTube, so a configured proxy still
	// wins for the run that carries it — but the ladder tries the direct route
	// first, so a proxy that YouTube has throttled can no longer take the
	// whole feature down (see egresses).
	if p := strings.TrimSpace(proxy); p != "" {
		args = append(args, "--proxy", p)
	}
	// An authenticated cookie jar is the only thing that answers YouTube's
	// account gate ("Sign in to confirm you're not a bot"). It applies to
	// every route on the ladder: the challenge follows the ACCOUNT, not the
	// IP, so a cookie that clears it clears it on direct and Tor alike.
	if cf := strings.TrimSpace(m.opts.CookiesFile); cf != "" {
		args = append(args, "--cookies", cf)
	}
	// ffmpeg decides whether the merge ladder is usable at all: asking
	// yt-dlp for bv*+ba without it just fails the download.
	selector := FormatSelectorFor(quality, m.FFmpegOK())
	args = append(args,
		"-f", selector, // policy ladder: best format at or below the cap
		"--merge-output-format", "mp4", // pin the container ffmpeg produces
		"-o", m.opts.Dir+string(os.PathSeparator)+id+".%(ext)s",
		// NEVER add --print-json: it implies --simulate, so yt-dlp prints
		// metadata and writes no file. That is exactly what made every
		// Download & Stream session die at ~3s with "no output file with the
		// expected name" and an empty stderr.
		"--no-simulate",
	)
	if lang := strings.ToLower(strings.TrimSpace(subLang)); lang != "" && lang != "off" {
		// Ride the caption track along with the video: the manual track when
		// the source ships one, automatic otherwise. The artifact is
		// verified and converted after the fetch (prepareSubtitle).
		args = append(args,
			"--write-subs",
			"--write-auto-subs",
			"--sub-langs", lang,
			"--sub-format", "vtt/srt/best",
		)
	}
	if maxBytes > 0 {
		// Abort an oversized download while it runs. Never use --match-filter
		// here: a DASH-merged selection has no exact `filesize` (only
		// filesize_approx), so the filter rejected every format and yt-dlp
		// exited 0 having written nothing.
		args = append(args, "--max-filesize", fmt.Sprintf("%d", maxBytes))
	}
	args = append(args,
		// Report what was actually selected. With --no-simulate, --print
		// WHEN:TEMPLATE prints during the real download; after_move runs
		// once per output file. The comma-separated fields are parsed in
		// collectYTDLP and end up on the session's quality info. Commas (not
		// pipes) keep the argv free of shell metacharacters.
		"--print", "after_move:%(format_id)s,%(width)s,%(height)s,%(fps)s,%(vcodec)s,%(acodec)s,%(ext)s,%(tbr)s",
		// The URL is the positional argument and must come last: an argument
		// that follows it is treated as a second video.
		u,
	)
	return args
}

// ensureYTDLPClientCaps fills m.ytdlpCaps once. The YouTube extractor's client
// list is only useful when the installed yt-dlp understands the clients the
// argv names, so the binary is asked (once) which it supports. Sync.Once
// guards the field: concurrent downloads share the probe result, and a test
// that installs ytdlpCapsProbe before the first fetch still wins.
func (m *Manager) ensureYTDLPClientCaps(ctx context.Context, bin string) {
	m.ytdlpCapsOnce.Do(func() {
		if m.ytdlpCapsProbe != nil {
			m.ytdlpCaps = m.ytdlpCapsProbe(ctx, bin)
			return
		}
		m.ytdlpCaps = m.probeYouTubeClientCapabilities(ctx, bin)
	})
}

// fetchYTDLP runs yt-dlp to fetch url into the managed directory.
//
// Security: yt-dlp receives exactly two vetted arguments — the output template
// (built from a server-generated id, never user text) and the validated URL.
// There is no shell anywhere in the chain, so no command injection surface.
func (m *Manager) fetchYTDLP(ctx context.Context, u, id, quality, subLang string) (*ytdlpResult, error) {
	return m.fetchYTDLPMax(ctx, u, id, quality, subLang, m.opts.MaxBytes)
}

// fetchYTDLPMax is fetchYTDLP with an explicit size ceiling (the
// per-request override), threaded to --max-filesize and verification.
func (m *Manager) fetchYTDLPMax(ctx context.Context, u, id, quality, subLang string, maxBytes int64) (*ytdlpResult, error) {
	bin, ok := m.YTDLP()
	if !ok {
		return nil, &ErrMissingTool{
			Name: "yt-dlp",
			Path: firstNonEmpty(m.opts.YTDLPPath, "yt-dlp"),
			Hint: "install yt-dlp (https://github.com/yt-dlp/yt-dlp#installation) to enable Download & Stream for this source",
		}
	}
	// Validate the YouTube client configuration against the installed binary
	// once per manager (cheap, bounded, and the argv depends on the answer).
	// A probe failure is explicitly non-fatal: the documented client ladder
	// stays in the argv and the download proceeds.
	m.ensureYTDLPClientCaps(ctx, bin)
	// The output template is server-generated and id is alphanumeric; the
	// final name (with the container yt-dlp picked) is discovered afterwards
	// by listing the managed directory.
	if _, err := SafeJoin(m.opts.Dir, id+".mp4"); err != nil {
		return nil, fmt.Errorf("output path: %w", err)
	}

	onProgress := func(line string) {
		if !strings.HasPrefix(line, "download:") {
			return
		}
		parts := strings.Split(strings.TrimPrefix(line, "download:"), "/")
		if len(parts) >= 4 {
			var downloaded, total, speed int64
			_, _ = fmt.Sscanf(parts[0], "%d", &downloaded)
			if _, err := fmt.Sscanf(parts[1], "%d", &total); err != nil || total <= 0 {
				_, _ = fmt.Sscanf(parts[2], "%d", &total)
			}
			_, _ = fmt.Sscanf(parts[3], "%d", &speed)
			if downloaded > 0 {
				m.reportProgress(Progress{
					URL: u, ID: id, Bytes: downloaded, Total: total, Speed: speed,
					Stage: StageDownload, Kind: "yt-dlp",
					Percent: percentOf(downloaded, total),
					ETA:     etaOf(downloaded, total, speed),
				})
			}
		}
	}

	// Egress ladder: DIRECT FIRST, then the configured primary proxy and each
	// fallback. Verified live: an unproxied route extracts and downloads
	// YouTube cleanly on an ordinary server, while a proxy YouTube has
	// throttled (rotating free pools are the textbook case) is what returns
	// "Sign in to confirm you're not a bot" or "TLS/SSL connection has been
	// closed (EOF)". So the direct route runs first — a zero-config install
	// works out of the box — and a configured proxy is only reached when the
	// direct route returned an egress-shaped refusal. Genuine verdicts
	// ("unsupported URL", "Requested format is not available") fail fast on
	// the first route. stderr carries the last run's diagnosis so the ladder
	// decision below sees the real failure text.
	//
	// The bot-check verdict ("Sign in to confirm you're not a bot") is
	// egress-shaped: verified live on this deployment (2026-11-07), it
	// follows the IP PER VIDEO, so another route on the ladder genuinely
	// can answer it. proxyBlocked() keeps classifying it and the ladder
	// advances; only a genuine extractor verdict ("Unsupported URL",
	// "Requested format is not available") fails fast on the first route.
	routes := m.egresses()
	var res *ytdlpResult
	var last error
	var stderr []byte
	var attempted []string
	for ri, proxy := range routes {
		args := m.ytdlpArgsMax(u, id, quality, subLang, proxy, maxBytes)
		label := egressLabel(proxy)
		attempted = append(attempted, label)
		for attempt := 0; attempt <= maxExecRetries; attempt++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if attempt > 0 {
				d := time.Duration(attempt) * time.Second
				if m.retryDelay != nil {
					d = m.retryDelay(attempt)
				}
				if d > 0 {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(d):
					}
				}
			}
			stdout, runStderr, rerr := m.runYTDLP(ctx, bin, args, onProgress)
			if rerr == nil {
				res, rerr = m.collectYTDLPMax(ctx, id, stdout, runStderr, maxBytes)
				if rerr == nil {
					if ri > 0 {
						m.log.Infof("[PIPELINE:download] %s: downloaded via fallback egress %s (direct and %d earlier route(s) were rejected)", id, label, ri)
					} else {
						m.log.Infof("[PIPELINE:download] %s: downloaded via direct egress (no proxy required)", id)
					}
					return res, nil
				}
				last = rerr
				continue
			}
			// A missing dependency is not retryable.
			var missing *ErrMissingTool
			if errors.As(rerr, &missing) {
				return nil, rerr
			}
			// Keep the last diagnosis for the egress-ladder decision below:
			// proxyBlocked() reads exactly this text.
			stderr = runStderr
			if len(stderr) == 0 {
				stderr = stderrOf(rerr)
			}
			// Carry yt-dlp's own diagnosis into the error: "exit status 1" alone
			// tells the operator nothing, while stderr names the real cause
			// (bot check, unsupported URL, missing format).
			last = fmt.Errorf("yt-dlp: %w%s", rerr, stderrSuffix(stderr))
			m.log.Warnf("[PIPELINE:download] %s: yt-dlp attempt %d via %s failed: %s", id, attempt+1, label, truncateForLog(string(stderr), 200))
			// A deterministic extractor verdict ("Requested format is not
			// available", "Unsupported URL") does not change between attempts:
			// stop rerunning identical argv and let the egress ladder decide
			// whether another route could help. Transient, rate-limit-shaped
			// failures keep the historical bounded retries to ride out a flap.
			// A DEAD proxy listener is equally deterministic — see
			// unreachableProxy — so it fails the route on its first attempt.
			if !proxyBlocked(stderr) && !transientFailure(rerr, stderr) {
				break
			}
			if unreachableProxy(stderr) {
				m.log.Warnf("[PIPELINE:download] %s: egress %s is unreachable (%s); failing this route on the first attempt instead of retrying a closed socket",
					id, label, truncateForLog(strings.TrimSpace(string(stderr)), 120))
				break
			}
		}
		if ri+1 < len(routes) && proxyBlocked(stderr) {
			// NOTE: the "Sign in to confirm you're not a bot" verdict is NOT
			// a reason to stop here. Verified live on this deployment
			// (2026-11-07): the challenge follows the EGRESS IP PER VIDEO,
			// not the account — a video that bot-checks the direct route
			// extracts cleanly over the configured fallback egress. Stopping
			// at the first route therefore throws away the one working path
			// the operator configured, and the browser fallback then reuses
			// the same rejected route and dies too. Walk the ladder.
			m.MarkEgressBlocked(proxy)
			// Name the failure honestly: a dead listener is not the source
			// refusing this egress, and an operator reading "blocked by the
			// source" for a closed port goes hunting for the wrong problem.
			why := "blocked by the source"
			if unreachableProxy(stderr) {
				why = "unreachable"
			}
			m.log.Warnf("[PIPELINE:download] %s: egress %s %s (%s); trying next egress %s", id, label, why, truncateForLog(strings.TrimSpace(string(stderr)), 120), egressLabel(routes[ri+1]))
			continue
		}
		// A real verdict (or a route error that is not egress-shaped): the
		// remaining fallbacks cannot help either. Still record an egress-shaped
		// final failure: the engine's media browser consults this registry to
		// avoid opening the YouTube tab through the very route that just lost.
		if proxyBlocked(stderr) {
			m.MarkEgressBlocked(proxy)
		}
		break
	}
	if last == nil {
		last = errors.New("yt-dlp produced no usable file")
	}
	// The caller (engine, and through it the Telegram card) shows this error
	// to the user as the reason Download & Stream failed. Attach the ladder
	// that was tried so the message is diagnostic rather than a bare retry
	// status — but only the route names: stderr already carried the source's
	// own text and proxy URLs are identifiers, not credentials. The last
	// route is the one the failure came from, so it is named explicitly.
	last = fmt.Errorf("%w [egress ladder tried: %s]", last, strings.Join(attempted, " → "))
	return nil, last
}

// ytDLPJoinOK is the nil sentinel the output-path check compares against.
var ytDLPJoinOK error

// FFmpegOK reports whether a usable ffmpeg binary is configured: the merge
// ladders are only valid when a merge can actually happen.
func (m *Manager) FFmpegOK() bool {
	_, ok := m.FFmpeg()
	return ok
}

// collectYTDLP finds the file yt-dlp wrote (its name carries the real
// extension), verifies it, and optionally transcodes.
func (m *Manager) collectYTDLP(ctx context.Context, id string, stdout, stderr []byte) (*ytdlpResult, error) {
	return m.collectYTDLPMax(ctx, id, stdout, stderr, m.opts.MaxBytes)
}

// collectYTDLPMax is collectYTDLP with an explicit size ceiling.
func (m *Manager) collectYTDLPMax(ctx context.Context, id string, stdout, stderr []byte, maxBytes int64) (*ytdlpResult, error) {
	path, err := m.findYTDLPFile(id, stdout)
	if err != nil {
		m.log.Warnf("[PIPELINE:download] %s: could not locate yt-dlp output: %v (stderr: %s)",
			id, err, truncateForLog(string(stderr), 200))
		return nil, err
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat yt-dlp file: %w", err)
	}
	if st.IsDir() {
		return nil, errors.New("yt-dlp target is a directory")
	}
	if st.Size() == 0 {
		_ = os.Remove(path)
		return nil, errors.New("yt-dlp produced an empty file")
	}
	if maxBytes > 0 && st.Size() > maxBytes {
		_ = os.Remove(path)
		return nil, fmt.Errorf("%w: yt-dlp wrote %s", errSizeLimit, humanBytes(st.Size()))
	}
	res := &ytdlpResult{Path: path, Bytes: st.Size(), ContentType: contentTypeForExt(path)}
	res.Selected = parseSelectedFromPrint(stdout)
	// Containers Chromium cannot decode (mkv/avi/ogv) get remuxed to mp4 when
	// ffmpeg is present; without ffmpeg the file is rejected with an
	// actionable error rather than played as a black frame.
	if needsTranscode(path) {
		if !m.opts.AllowTranscode {
			_ = os.Remove(path)
			return nil, fmt.Errorf("container %q needs transcoding but download.allow_transcode is off", extOf(path))
		}
		bin, ok := m.FFmpeg()
		if !ok {
			_ = os.Remove(path)
			return nil, &ErrMissingTool{
				Name: "ffmpeg",
				Path: firstNonEmpty(m.opts.FFmpegPath, "ffmpeg"),
				Hint: "install ffmpeg to remux incompatible containers (mkv/avi/ogv) to mp4",
			}
		}
		out, err := SafeJoin(m.opts.Dir, id+"-x.mp4")
		if err != nil {
			_ = os.Remove(path)
			return nil, fmt.Errorf("transcode output path: %w", err)
		}
		_ = os.Remove(out)
		if err := m.runFFmpeg(ctx, bin, path, out); err != nil {
			_ = os.Remove(path)
			_ = os.Remove(out)
			return nil, fmt.Errorf("ffmpeg transcode: %w", err)
		}
		// The remuxed file replaces the original.
		_ = os.Remove(path)
		final := out
		// Amend the manifest path/name to the transcoded file.
		res.Path = final
		res.Bytes = fileSizeOf(final)
		res.ContentType = "video/mp4"
		res.Transcoded = true
		res.Note = "remuxed to mp4 for Chromium compatibility"
	}
	return res, nil
}

// findYTDLPFile locates the file yt-dlp wrote for id: the template is
// id + ".%(ext)s", so any file with the stem is the output.
func (m *Manager) findYTDLPFile(id string, stdout []byte) (string, error) {
	ents, err := os.ReadDir(m.opts.Dir)
	if err != nil {
		return "", fmt.Errorf("read download dir: %w", err)
	}
	prefix := id + "."
	var found []os.DirEntry
	for _, ent := range ents {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, prefix) && !strings.HasPrefix(name, ".tmp-") {
			found = append(found, ent)
		}
	}
	if len(found) == 0 {
		return "", errors.New("no output file with the expected name")
	}
	// Prefer the newest when several extensions matched.
	newest := found[0]
	for _, ent := range found[1:] {
		if i, err := ent.Info(); err == nil {
			if j, err2 := newest.Info(); err2 == nil && i.ModTime().After(j.ModTime()) {
				newest = ent
			}
		}
	}
	path, err := SafeJoin(m.opts.Dir, newest.Name())
	if err != nil {
		return "", err
	}
	return path, nil
}

// lineWriter splits incoming process output into lines and intercepts download progress.
type lineWriter struct {
	buf     strings.Builder
	onLine  func(string)
	lineBuf []byte
}

func (lw *lineWriter) Write(p []byte) (n int, err error) {
	for _, b := range p {
		if b == '\n' || b == '\r' {
			if len(lw.lineBuf) > 0 {
				line := string(lw.lineBuf)
				lw.lineBuf = lw.lineBuf[:0]
				if lw.onLine != nil {
					lw.onLine(line)
				}
				if !strings.HasPrefix(line, "download:") {
					lw.buf.WriteString(line)
					lw.buf.WriteByte('\n')
				}
			}
		} else {
			lw.lineBuf = append(lw.lineBuf, b)
		}
	}
	return len(p), nil
}

func (lw *lineWriter) flush() {
	if len(lw.lineBuf) > 0 {
		line := string(lw.lineBuf)
		lw.lineBuf = lw.lineBuf[:0]
		if lw.onLine != nil {
			lw.onLine(line)
		}
		if !strings.HasPrefix(line, "download:") {
			lw.buf.WriteString(line)
			lw.buf.WriteByte('\n')
		}
	}
}

// runYTDLP executes the vetted argv (test-overridable).
func (m *Manager) runYTDLP(ctx context.Context, binary string, args []string, onLine func(string)) ([]byte, []byte, error) {
	if m.ytdlpFn != nil {
		return m.ytdlpFn(ctx, args)
	}
	return runExec(ctx, binary, args, m.opts.Timeout, onLine)
}

// runFFmpeg executes one transcode (test-overridable).
func (m *Manager) runFFmpeg(ctx context.Context, binary, in, out string) error {
	if m.ffmpegFn != nil {
		_, _, err := m.ffmpegFn(ctx, []string{"-y", "-i", in, "-c", "copy", out})
		return err
	}
	// "-c copy" remuxes without re-encoding: cheap, lossless, and usually
	// all that is needed to make a container Chromium understands.
	_, _, err := runExec(ctx, binary, []string{"-y", "-i", in, "-c", "copy", out}, m.opts.Timeout, nil)
	return err
}

// runExec runs a command with a bounded timeout and captures both streams.
// No shell is involved: argv comes from vetted Go strings only. The command
// runs in its own process group so a timeout or cancellation kills the
// children yt-dlp/ffmpeg spawn, not just the parent: an orphaned transcode
// keeps the output file open and burns CPU after the fetch has already been
// reported as failed. Both captured streams are bounded so a hostile source
// cannot exhaust memory with an enormous progress log.
func runExec(ctx context.Context, binary string, args []string, timeout time.Duration, onLine func(string)) ([]byte, []byte, error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	setProcessGroup(cmd)
	// CommandContext kills only cmd.Process on ctx cancellation; the group
	// kill below takes the spawned children (ffmpeg) with it.
	cmd.Cancel = func() error { killProcessGroup(cmd); return nil }
	lw := &lineWriter{onLine: onLine}
	var stderr strings.Builder
	cmd.Stdout = &boundedWriter{w: lw, max: maxExecOutputBytes}
	cmd.Stderr = &boundedWriter{w: &stderr, max: maxExecOutputBytes}
	err := cmd.Run()
	lw.flush()
	return []byte(lw.buf.String()), []byte(stderr.String()), normalizeExecError(err, ctx)
}

// maxExecOutputBytes bounds the subprocess output held in memory. yt-dlp's
// progress lines and ffmpeg's stderr are diagnostic; 4 MiB is far beyond any
// useful log and far below a hostile blob.
const maxExecOutputBytes = 4 << 20

// boundedWriter forwards to w until max bytes have been written, then drops
// the rest (counting it, so the caller still sees a non-empty stream instead
// of a silently truncated one). A hostile or runaway source cannot turn the
// captured output into unbounded memory.
type boundedWriter struct {
	w   interface{ Write([]byte) (int, error) }
	max int
	n   int
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	if b.n >= b.max {
		// Keep accounting without storing: the caller still sees how much
		// was produced, and nothing more is buffered.
		b.n += len(p)
		return len(p), nil
	}
	if b.n+len(p) > b.max {
		p = p[:b.max-b.n]
	}
	n, err := b.w.Write(p)
	b.n += n
	return n, err
}

// normalizeExecError maps an exec failure to a descriptive error, distinguishing
// "binary missing" (actionable, Browser mode unaffected) from a normal failure.
func normalizeExecError(err error, ctx context.Context) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return &ErrMissingTool{Name: "binary", Path: "(exec)", Hint: err.Error()}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("cancelled: %w", ctx.Err())
	}
	return err
}

// needsTranscode reports whether Chromium cannot decode the container without
// help. Chromium supports mp4 (h264/aac), webm (vp8/vp9/opus) natively.
func needsTranscode(path string) bool {
	switch strings.ToLower(extOf(path)) {
	case ".mkv", ".avi", ".ogv", ".oga", ".flac", ".wav", ".aac", ".m4a":
		return true
	default:
		return false
	}
}

// extOf is the lower-cased extension of path.
func extOf(path string) string {
	i := strings.LastIndexByte(path, '.')
	if i < 0 {
		return ""
	}
	return strings.ToLower(path[i:])
}

// contentTypeForExt maps an extension to a MIME type for the loopback player.
func contentTypeForExt(path string) string {
	switch strings.ToLower(extOf(path)) {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mkv":
		return "video/x-matroska"
	case ".mov":
		return "video/quicktime"
	case ".ogv":
		return "video/ogg"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".flac":
		return "audio/flac"
	case ".wav":
		return "audio/wav"
	case ".ogg":
		return "audio/ogg"
	case ".opus":
		return "audio/opus"
	default:
		return "application/octet-stream"
	}
}

// fileSizeOf is nil-safe stat.
func fileSizeOf(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// firstNonEmpty returns the first non-empty string.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// stderrSuffix renders the last meaningful stderr line as an error suffix, so
// the caller sees yt-dlp's reason instead of a bare exit status. Empty when
// stderr carries nothing usable.
func stderrSuffix(stderr []byte) string {
	lines := strings.Split(strings.TrimSpace(string(stderr)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		return ": " + truncateForLog(line, 300)
	}
	return ""
}

// isBinaryMissing recognises the shell's "not found" report on stderr. yt-dlp
// failing on a bad URL is an ordinary error, not a missing tool.
func isBinaryMissing(stderr []byte) bool {
	t := strings.ToLower(string(stderr))
	return strings.Contains(t, "not found") || strings.Contains(t, "no such file or directory")
}
