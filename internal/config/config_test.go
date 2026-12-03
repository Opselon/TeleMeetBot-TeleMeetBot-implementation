package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validConfig() *Config {
	c := Default()
	c.Telegram.Token = "123456:AAHtesttoken"
	c.Telegram.Admins = []int64{5094837833}
	return c
}

func TestDefaultIsValidWithToken(t *testing.T) {
	c := validConfig()
	if err := c.Validate(); err != nil {
		t.Fatalf("default config should validate: %v", err)
	}
}

func TestValidateCatchesProblems(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*Config)
		wantSub string
	}{
		{"no token", func(c *Config) { c.Telegram.Token = "" }, "telegram.token is empty"},
		{"malformed token", func(c *Config) { c.Telegram.Token = "nope" }, "does not look like"},
		{"no way to be admin", func(c *Config) {
			c.Telegram.Admins = nil
			c.Telegram.FirstStartClaimsAdmin = false
		}, "nobody could control the bot"},
		{"bad present mode", func(c *Config) { c.Meet.PresentMode = "window" }, `must be "tab" or "screen"`},
		{"tab mode with screen source", func(c *Config) {
			c.Meet.CaptureSource = "Entire screen (monitor 1)"
		}, "looks like a screen source"},
		{"volume", func(c *Config) { c.Media.DefaultVolume = 140 }, "0..100"},
		{"speed", func(c *Config) { c.Media.DefaultSpeed = 9 }, "0.25..4"},
		{"sessions", func(c *Config) { c.Limits.MaxSessions = 0 }, "1..8"},
		{"data dir", func(c *Config) { c.Paths.DataDir = " " }, "paths.data_dir is empty"},
		{"google auth enabled missing client_id", func(c *Config) {
			c.Google.Enabled = true
			c.Google.ClientSecret = "secret"
			c.Google.RedirectURL = "http://localhost:18080/auth/google/callback"
		}, "google.client_id is required"},
		{"google auth enabled missing client_secret", func(c *Config) {
			c.Google.Enabled = true
			c.Google.ClientID = "client-id"
			c.Google.RedirectURL = "http://localhost:18080/auth/google/callback"
		}, "google.client_secret is required"},
		{"google auth enabled missing redirect_url", func(c *Config) {
			c.Google.Enabled = true
			c.Google.ClientID = "client-id"
			c.Google.ClientSecret = "secret"
		}, "google.redirect_url is required"},
		{"google auth enabled invalid redirect_url", func(c *Config) {
			c.Google.Enabled = true
			c.Google.ClientID = "client-id"
			c.Google.ClientSecret = "secret"
			c.Google.RedirectURL = "ftp://invalid-url"
		}, "google.redirect_url must be a valid http or https URL"},
		{"local bot api invalid port", func(c *Config) {
			c.Telegram.LocalBotAPI.Enabled = true
			c.Telegram.LocalBotAPI.APIID = 12345
			c.Telegram.LocalBotAPI.APIHash = "validhash"
			c.Telegram.LocalBotAPI.HTTPPort = 80
		}, "telegram.local_bot_api.http_port must be within 1024..65535"},
		{"local bot api missing hash", func(c *Config) {
			c.Telegram.LocalBotAPI.Enabled = true
			c.Telegram.LocalBotAPI.HTTPPort = 8081
			c.Telegram.LocalBotAPI.APIHash = ""
		}, "telegram.local_bot_api.api_hash must not be empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			tc.mutate(c)
			err := c.Validate()
			if err == nil {
				t.Fatalf("expected an error")
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q does not contain %q", err, tc.wantSub)
			}
		})
	}
}

func TestSaveLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "telemeetbot.yml")
	c := validConfig()
	c.Meet.GuestName = "Stream Bot"
	c.Browser.ExtraArgs = []string{"mute-audio"}
	c.Media.DefaultVolume = 42
	if err := c.Save(path); err != nil {
		t.Fatalf("save: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("config permissions = %o, want 600", perm)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.Telegram.Token != c.Telegram.Token || got.Meet.GuestName != "Stream Bot" {
		t.Fatalf("round trip mismatch: %+v", got)
	}
	if got.Media.DefaultVolume != 42 || len(got.Browser.ExtraArgs) != 1 {
		t.Fatalf("round trip lost fields: %+v", got)
	}
	if got.Path() != path {
		t.Fatalf("Path() = %q", got.Path())
	}
}

func TestLoadKeepsDefaultsForOmittedKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "min.yml")
	body := "telegram:\n  token: \"1:abc\"\n  admins: [42]\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c.Limits.MaxSessions != Default().Limits.MaxSessions {
		t.Fatalf("defaults not preserved: %d", c.Limits.MaxSessions)
	}
	if c.Meet.PresentMode != "tab" || c.Meet.CaptureSource != "TeleMeet Media" {
		t.Fatalf("meet defaults wrong: %+v", c.Meet)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("minimal config should validate: %v", err)
	}
}

func TestLoadDefaultsPersistentProfileDir(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "min.yml")
	body := "telegram:\n  token: \"1:abc\"\n  admins: [42]\npaths:\n  data_dir: " + filepath.Join(dir, "data") + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if want := filepath.Join(dir, "data", "browser-profiles"); c.Browser.ProfileDir != want {
		t.Fatalf("ProfileDir = %q, want the default %q", c.Browser.ProfileDir, want)
	}
	// "-" is the explicit opt-out: the historical throwaway profile.
	path2 := filepath.Join(dir, "off.yml")
	body2 := body + "browser:\n  profile_dir: \"-\"\n"
	if err := os.WriteFile(path2, []byte(body2), 0o600); err != nil {
		t.Fatal(err)
	}
	c2, err := Load(path2)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if c2.Browser.ProfileDir != "" {
		t.Fatalf("ProfileDir = %q, want empty (disabled)", c2.Browser.ProfileDir)
	}
}

func TestClaimAdmin(t *testing.T) {
	c := Default()
	c.Telegram.Token = "1:abc"
	if !c.ClaimAdmin(7) {
		t.Fatal("first claim should succeed")
	}
	if !c.IsAdmin(7) || c.IsAdmin(8) {
		t.Fatal("claim did not stick")
	}
	if c.ClaimAdmin(8) {
		t.Fatal("second claim must be refused")
	}

	c2 := Default()
	c2.Telegram.Token = "1:abc"
	c2.Telegram.Admins = []int64{1}
	if c2.ClaimAdmin(2) {
		t.Fatal("claim must be refused when admins already exist")
	}

	c3 := Default()
	c3.Telegram.FirstStartClaimsAdmin = false
	if c3.ClaimAdmin(3) {
		t.Fatal("claim must be refused when disabled")
	}
}

func TestResolvePathEnvWins(t *testing.T) {
	t.Setenv("TELEMEETBOT_CONFIG", "/tmp/custom-config.yml")
	if got := ResolvePath(""); got != "/tmp/custom-config.yml" {
		t.Fatalf("ResolvePath() = %q", got)
	}
	if got := ResolvePath("/explicit.yml"); got != "/explicit.yml" {
		t.Fatalf("explicit path ignored: %q", got)
	}
}

func TestTokenPreview(t *testing.T) {
	c := Default()
	if c.TokenPreview() != "(unset)" {
		t.Fatalf("unset preview = %q", c.TokenPreview())
	}
	c.Telegram.Token = "123456:secret"
	if c.TokenPreview() != "123456:***" {
		t.Fatalf("preview = %q", c.TokenPreview())
	}
	if strings.Contains(c.TokenPreview(), "secret") {
		t.Fatal("preview leaks the secret")
	}
}

func TestLocalBotAPIDefaultsAndOverrides(t *testing.T) {
	t.Setenv("TELEMEETBOT_TELEGRAM_LOCAL_API_ENABLED", "true")
	c := validConfig()
	c.Telegram.LocalBotAPI.Enabled = true
	c.normalize()

	if c.Telegram.MaxFileSizeMB != 2000 {
		t.Errorf("expected MaxFileSizeMB=2000, got %d", c.Telegram.MaxFileSizeMB)
	}
	expectedEndpoint := "http://127.0.0.1:8081/bot%s/%s"
	if c.Telegram.APIEndpoint != expectedEndpoint {
		t.Errorf("expected APIEndpoint %s, got %s", expectedEndpoint, c.Telegram.APIEndpoint)
	}
}

func TestEnvOverridesGeneral(t *testing.T) {
	t.Setenv("TELEGRAM_TOKEN", "123:env-token")
	t.Setenv("TELEGRAM_ADMINS", "5094837833, 999888")
	t.Setenv("TELEGRAM_NOTIFY_CHAT_ID", "5094837833")
	t.Setenv("TELEMEETBOT_PROXY", "socks5://127.0.0.1:9050")

	c := validConfig()
	c.Telegram.Token = ""
	c.Telegram.Admins = nil
	c.Telegram.NotifyChatID = 0
	c.Browser.Proxy = ""
	c.normalize()

	if c.Telegram.Token != "123:env-token" {
		t.Errorf("expected token 123:env-token, got %s", c.Telegram.Token)
	}
	if len(c.Telegram.Admins) != 2 || c.Telegram.Admins[0] != 5094837833 || c.Telegram.Admins[1] != 999888 {
		t.Errorf("unexpected admins: %v", c.Telegram.Admins)
	}
	if c.Telegram.NotifyChatID != 5094837833 {
		t.Errorf("unexpected notify chat id: %d", c.Telegram.NotifyChatID)
	}
	if c.Browser.Proxy != "socks5://127.0.0.1:9050" {
		t.Errorf("unexpected proxy: %s", c.Browser.Proxy)
	}
}

func TestEnvOverridesGoogleAndLocalBotAPI(t *testing.T) {
	t.Setenv("TELEGRAM_API_ID", "17349")
	t.Setenv("TELEGRAM_API_HASH", "test_hash_abcdef")
	t.Setenv("GOOGLE_OAUTH_CLIENT_ID", "test_client_id.apps.googleusercontent.com")
	t.Setenv("GOOGLE_OAUTH_CLIENT_SECRET", "test_secret_123")
	t.Setenv("GOOGLE_OAUTH_REDIRECT_URL", "https://googlemeet.example.com/callback")

	c := validConfig()
	c.Telegram.LocalBotAPI.APIID = 0
	c.Telegram.LocalBotAPI.APIHash = ""
	c.Telegram.LocalBotAPI.Enabled = false
	c.Google.Enabled = false
	c.Google.ClientID = ""
	c.Google.ClientSecret = ""
	c.Google.RedirectURL = ""
	c.normalize()

	if !c.Telegram.LocalBotAPI.Enabled {
		t.Errorf("expected LocalBotAPI.Enabled=true from env vars")
	}
	if c.Telegram.LocalBotAPI.APIID != 17349 {
		t.Errorf("expected APIID=17349, got %d", c.Telegram.LocalBotAPI.APIID)
	}
	if c.Telegram.LocalBotAPI.APIHash != "test_hash_abcdef" {
		t.Errorf("expected APIHash=test_hash_abcdef, got %s", c.Telegram.LocalBotAPI.APIHash)
	}
	if !c.Google.Enabled {
		t.Errorf("expected Google.Enabled=true from env vars")
	}
	if c.Google.ClientID != "test_client_id.apps.googleusercontent.com" {
		t.Errorf("unexpected Google.ClientID: %s", c.Google.ClientID)
	}
	if c.Google.ClientSecret != "test_secret_123" {
		t.Errorf("unexpected Google.ClientSecret: %s", c.Google.ClientSecret)
	}
	if c.Google.RedirectURL != "https://googlemeet.example.com/callback" {
		t.Errorf("unexpected Google.RedirectURL: %s", c.Google.RedirectURL)
	}
}
