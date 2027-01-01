package engine

// Shared cookie session tests: jar -> CDP conversion rules (the batch
// Chromium used to reject wholesale), domain scoping, expiry, dedupe,
// per-cookie injection fallback, persistent-profile wiring, and a real
// Chromium injection + readback + profile-persistence integration test.
// Cookie values here are synthetic fixtures, never real sessions.

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"

	"github.com/Opselon/TeleMeetBot/internal/config"
)

func jarCookie(domain, name, value string) *http.Cookie {
	return &http.Cookie{Domain: domain, Name: name, Value: value, Path: "/", Secure: true}
}

func TestCookieParamsFromJarRules(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	expired := jarCookie(".google.com", "SID", "old")
	expired.Expires = now.Add(-time.Hour)
	fresh := jarCookie(".google.com", "SID", "new")
	fresh.Expires = now.Add(24 * time.Hour)
	jar := []*http.Cookie{
		expired, // dropped: expired
		fresh,
		jarCookie("meet.google.com", "__Host-1PLSID", "h"),                     // __Host-: URL-addressed
		{Name: "__Secure-1PSID", Value: "s", Domain: ".google.com", Path: "/"}, // secure forced
		jarCookie(".youtube.com", "LOGIN_INFO", "y"),
		jarCookie(".google.ch", "SID", "ch"),
		jarCookie(".example.com", "SID", "nope"),      // unrelated site: not injected
		jarCookie("google.evil.example", "SID", "no"), // lookalike: not injected
		jarCookie(".google.com", "PREF", "first"),
		jarCookie(".google.com", "PREF", "last"), // dedupe keeps last
	}
	params := cookieParamsFromJar(jar, now)
	byName := map[string][]*proto.NetworkCookieParam{}
	for _, p := range params {
		byName[p.Name] = append(byName[p.Name], p)
	}
	if len(byName["SID"]) != 2 { // .google.com fresh + .google.ch
		t.Fatalf("SID params = %d, want 2 (expired/example/lookalike dropped): %+v", len(byName["SID"]), byName["SID"])
	}
	for _, p := range byName["SID"] {
		if p.Value == "old" || p.Value == "nope" || p.Value == "no" {
			t.Fatalf("bad SID survived: %+v", p)
		}
		if p.Domain == ".google.com" && p.Expires == 0 {
			t.Fatal("fresh SID must carry its expiry")
		}
	}
	host := byName["__Host-1PLSID"]
	if len(host) != 1 || host[0].Domain != "" || host[0].URL != "https://meet.google.com/" || !host[0].Secure || host[0].Path != "/" {
		t.Fatalf("__Host- cookie must be URL-addressed, secure, path=/: %+v", host)
	}
	sec := byName["__Secure-1PSID"]
	if len(sec) != 1 || !sec[0].Secure || sec[0].Domain != ".google.com" {
		t.Fatalf("__Secure- cookie must force Secure and keep domain scope: %+v", sec)
	}
	if len(byName["PREF"]) != 1 || byName["PREF"][0].Value != "last" {
		t.Fatalf("dedupe must keep last PREF: %+v", byName["PREF"])
	}
	if got := countAuthCookies(params); got < 3 {
		t.Fatalf("auth cookies counted = %d, want >=3", got)
	}
}

// fakeCDPClient fails batches containing the poison cookie, accepts the
// rest — the Chromium "Invalid cookie fields" shape.
type fakeCDPClient struct{ set int }

func (f *fakeCDPClient) Call(_ context.Context, _, method string, params interface{}) ([]byte, error) {
	var cookies []*proto.NetworkCookieParam
	switch req := params.(type) {
	case proto.NetworkSetCookies:
		cookies = req.Cookies
	case proto.StorageSetCookies:
		cookies = req.Cookies
	default:
		return []byte(`{}`), nil
	}
	for _, c := range cookies {
		if c.Name == "POISON" {
			return nil, errors.New("Invalid cookie fields")
		}
	}
	f.set += len(cookies)
	return []byte(`{}`), nil
}

func TestInjectCookiesPerCookieFallback(t *testing.T) {
	params := []*proto.NetworkCookieParam{
		{Name: "SID", Value: "a", Domain: ".google.com", Path: "/"},
		{Name: "POISON", Value: "x", Domain: ".google.com", Path: "/"},
		{Name: "HSID", Value: "b", Domain: ".google.com", Path: "/"},
	}
	fake := &fakeCDPClient{}
	ok, bad := injectCookies(fake, params)
	if ok != 2 || bad != 1 || fake.set != 2 {
		t.Fatalf("inject = ok %d bad %d stored %d, want 2/1/2 (one bad cookie must not drop the jar)", ok, bad, fake.set)
	}
}

func TestLoadSharedCookiesAndGuestFallback(t *testing.T) {
	// No jar configured: nil, nil (guest flow).
	mgr := NewManager(BrowserConfig{}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	if params, err := mgr.loadSharedCookies(); params != nil || err != nil {
		t.Fatalf("no jar = %v, %v; want nil, nil", params, err)
	}
	// Broken jar: error (caller logs + guest fallback), never params.
	mgr2 := NewManager(BrowserConfig{}, MediaOptions{DownloadCookies: filepath.Join(t.TempDir(), "missing.txt")}, MeetOptions{}, dummyLogger{})
	if params, err := mgr2.loadSharedCookies(); err == nil || params != nil {
		t.Fatalf("broken jar = %v, %v; want nil, error", params, err)
	}
	// Real jar shape (synthetic values), download disabled: still loads —
	// the shared session is not gated on the download manager.
	jar := filepath.Join(t.TempDir(), "cookies.txt")
	body := "# Netscape HTTP Cookie File\n" +
		".google.com\tTRUE\t/\tTRUE\t1999999999\tSID\tsynthetic\n" +
		"meet.google.com\tFALSE\t/\tTRUE\t1999999999\t__Host-1PLSID\tsynthetic\n"
	if err := os.WriteFile(jar, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr3 := NewManager(BrowserConfig{}, MediaOptions{DownloadEnabled: false, DownloadCookies: jar}, MeetOptions{}, dummyLogger{})
	params, err := mgr3.loadSharedCookies()
	if err != nil || len(params) != 2 {
		t.Fatalf("jar load = %d params, %v; want 2, nil", len(params), err)
	}
}

func TestFromConfigSharedJarDefaultsProfileDir(t *testing.T) {
	cfg := config.Default()
	cfg.Paths.DataDir = "/data"
	cfg.Download.CookiesFile = "/data/cookies.txt"
	b, _, _ := FromConfig(cfg)
	if b.ProfileDir != filepath.Join("/data", "browser-profiles") {
		t.Fatalf("ProfileDir = %q, want /data/browser-profiles default", b.ProfileDir)
	}
	// Explicit profile_dir wins; no jar = no default.
	cfg.Browser.ProfileDir = "/elsewhere"
	if b, _, _ := FromConfig(cfg); b.ProfileDir != "/elsewhere" {
		t.Fatalf("explicit ProfileDir overwritten: %q", b.ProfileDir)
	}
	cfg.Browser.ProfileDir = ""
	cfg.Download.CookiesFile = ""
	if b, _, _ := FromConfig(cfg); b.ProfileDir != "" {
		t.Fatalf("no jar must not default a profile dir, got %q", b.ProfileDir)
	}
}

func TestPersistentProfileLeaseAndEgressSuffix(t *testing.T) {
	root := t.TempDir()
	mgr := NewManager(BrowserConfig{PerSession: true, ProfileDir: root}, MediaOptions{}, MeetOptions{}, dummyLogger{})
	a := launchOptions{browser: mgr.browserCfg}
	if !mgr.applyPersistentProfile(&a, "42", "GB") {
		t.Fatal("candidate profile must apply")
	}
	if want := filepath.Join(root, "42-gb"); a.userData != want {
		t.Fatalf("candidate profile = %q, want %q", a.userData, want)
	}
	// Same owner+egress concurrently: lease blocks, temp fallback.
	b := launchOptions{browser: mgr.browserCfg}
	if mgr.applyPersistentProfile(&b, "42", "GB") {
		t.Fatal("second concurrent claim on same profile must fall back")
	}
	// Different egress: distinct profile, applies.
	c := launchOptions{browser: mgr.browserCfg}
	if !mgr.applyPersistentProfile(&c, "42", "FR") {
		t.Fatal("different egress must get its own profile")
	}
	mgr.releaseProfileLease(a)
	mgr.releaseProfileLease(c)
	// After release the profile can be claimed again (next session).
	d := launchOptions{browser: mgr.browserCfg}
	if !mgr.applyPersistentProfile(&d, "42", "GB") {
		t.Fatal("released profile must be claimable again")
	}
	mgr.releaseProfileLease(d)
}

func TestJoinErrTerminalCookiesRotate(t *testing.T) {
	if joinErrTerminal(errors.New("Google account cookies were rejected or expired on this egress")) {
		t.Fatal("cookies-rejected must rotate to other egresses, not terminate the race")
	}
	if !joinErrTerminal(errors.New("this meeting only allows signed-in Google accounts")) {
		t.Fatal("signed-in-only meeting stays terminal")
	}
}

// TestIntegrationSharedCookiesInjectAndPersist drives a real Chromium:
// the converted jar (including __Host-/__Secure- shapes that used to
// poison the batch) injects, reads back as stored auth cookies, and
// the persistent profile directory survives browser close.
func TestIntegrationSharedCookiesInjectAndPersist(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	bin := browserBin(t)
	profileRoot := t.TempDir()
	mgr := NewManager(
		BrowserConfig{Executable: bin, Headless: true, PerSession: true, ProfileDir: profileRoot, WindowWidth: 1280, WindowHeight: 800},
		MediaOptions{},
		MeetOptions{PresentMode: "tab", CaptureSource: "TeleMeet Media"},
		testLogger{t},
	)
	now := time.Now()
	jar := []*http.Cookie{
		{Name: "SID", Value: "synthetic-sid", Domain: ".google.com", Path: "/", Secure: true, Expires: now.Add(24 * time.Hour)},
		{Name: "__Secure-1PSID", Value: "synthetic-psid", Domain: ".google.com", Path: "/", Secure: true, Expires: now.Add(24 * time.Hour)},
		{Name: "__Host-1PLSID", Value: "synthetic-host", Domain: "meet.google.com", Path: "/", Secure: true, Expires: now.Add(24 * time.Hour)},
		{Name: "LOGIN_INFO", Value: "synthetic-yt", Domain: ".youtube.com", Path: "/", Secure: true, Expires: now.Add(24 * time.Hour)},
	}
	params := cookieParamsFromJar(jar, now)
	if len(params) != 4 {
		t.Fatalf("converted %d params, want 4", len(params))
	}
	b, release, err := mgr.acquireBrowserFor("42")
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	ok, bad := injectCookies(b, params)
	if ok != 4 || bad != 0 {
		t.Fatalf("inject ok=%d bad=%d, want 4/0", ok, bad)
	}
	auth, err := verifyInjectedAuthCookies(b)
	if err != nil {
		t.Fatalf("readback: %v", err)
	}
	if auth < 2 {
		t.Fatalf("auth cookies stored = %d, want >=2", auth)
	}
	profileDir := filepath.Join(profileRoot, "42")
	release()
	released = true
	if _, err := os.Stat(profileDir); err != nil {
		t.Fatalf("persistent profile must survive close: %v", err)
	}
	// Second launch reuses the same profile and still holds the cookies
	// (seeded sign-in persists; no re-injection needed to prove it).
	b2, release2, err := mgr.acquireBrowserFor("42")
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	defer release2()
	auth2, err := verifyInjectedAuthCookies(b2)
	if err != nil {
		t.Fatalf("readback 2: %v", err)
	}
	if auth2 < 2 {
		t.Fatalf("auth cookies after relaunch = %d, want >=2 (profile not persisted)", auth2)
	}
	if strings.Contains(profileDir, "profile-") {
		t.Fatal("profile dir looks like a temp dir")
	}
}
