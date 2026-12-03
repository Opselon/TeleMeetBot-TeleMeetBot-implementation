package googleauth

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// All cookie values below are clearly fake ("TEST-..."); they are never
// sent anywhere and never touch a real Google account.
func testNetscapeExport(t *testing.T, sidExpiry time.Time) []byte {
	t.Helper()
	return []byte(fmt.Sprintf(`# Netscape HTTP Cookie File
#HttpOnly_.google.com	TRUE	/	TRUE	%d	SID	TEST-SID-VALUE
.google.com	TRUE	/	TRUE	%d	HSID	TEST-HSID-VALUE
.google.com	TRUE	/	FALSE	%d	NID	TEST-NID-VALUE
.meet.google.com	TRUE	/	TRUE	%d	SID	TEST-MEET-SID-VALUE
.example.com	TRUE	/	FALSE	%d	TRACKER	TEST-TRACKER-VALUE
`, sidExpiry.Unix(), sidExpiry.Unix(), sidExpiry.Unix(), sidExpiry.Unix(), sidExpiry.Unix()))
}

func TestParseNetscapeCookies(t *testing.T) {
	cookies, err := ParseCookiesInput(testNetscapeExport(t, time.Now().Add(24*time.Hour)))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(cookies) != 5 {
		t.Fatalf("got %d cookies, want 5 (including the non-Google one, pre-validation)", len(cookies))
	}
	if !cookies[0].HTTPOnly {
		t.Fatal("the #HttpOnly_ prefix must mark the cookie HttpOnly")
	}
	if !cookies[0].Secure {
		t.Fatal("SID must parse Secure=TRUE")
	}
	if cookies[0].ExpiresAt.IsZero() {
		t.Fatal("SID must carry its expiry")
	}
}

func TestParseJSONCookies(t *testing.T) {
	raw := []byte(`[{"name":"SID","value":"TEST-SID-VALUE","domain":".google.com","path":"/","expires":1893456000,"secure":true},{"name":"HSID","value":"TEST-HSID-VALUE","domain":".google.com","path":"/","expires":1893456000}]`)
	cookies, err := ParseCookiesInput(raw)
	if err != nil {
		t.Fatalf("parse JSON: %v", err)
	}
	if len(cookies) != 2 || cookies[0].Name != "SID" {
		t.Fatalf("got %+v", cookies)
	}
}

func TestValidateGoogleCookiesRequiresSIDAndCorroboration(t *testing.T) {
	now := time.Now()
	// No SID at all.
	if _, err := ValidateGoogleCookies([]StoredCookie{
		{Name: "HSID", Value: "TEST-HSID", Domain: ".google.com", ExpiresAt: now.Add(time.Hour)},
	}, now); err == nil || !strings.Contains(err.Error(), "SID") {
		t.Fatalf("missing SID must fail, got %v", err)
	}
	// SID but no corroborating cookie.
	if _, err := ValidateGoogleCookies([]StoredCookie{
		{Name: "SID", Value: "TEST-SID", Domain: ".google.com", ExpiresAt: now.Add(time.Hour)},
	}, now); err == nil || !strings.Contains(err.Error(), "HSID/SSID") {
		t.Fatalf("SID without corroboration must fail, got %v", err)
	}
	// SID expired.
	if _, err := ValidateGoogleCookies([]StoredCookie{
		{Name: "SID", Value: "TEST-SID", Domain: ".google.com", ExpiresAt: now.Add(-time.Hour)},
		{Name: "HSID", Value: "TEST-HSID", Domain: ".google.com", ExpiresAt: now.Add(time.Hour)},
	}, now); err == nil || !errorsIsExpired(err) {
		t.Fatalf("expired SID must fail with the expiry error, got %v", err)
	}
	// Happy path: non-Google domains dropped, expired non-required dropped.
	kept, err := ValidateGoogleCookies([]StoredCookie{
		{Name: "SID", Value: "TEST-SID", Domain: ".google.com", ExpiresAt: now.Add(24 * time.Hour)},
		{Name: "HSID", Value: "TEST-HSID", Domain: ".google.com", ExpiresAt: now.Add(24 * time.Hour)},
		{Name: "TRACKER", Value: "TEST-X", Domain: ".example.com", ExpiresAt: now.Add(24 * time.Hour)},
		{Name: "NID", Value: "TEST-NID", Domain: ".google.com", ExpiresAt: now.Add(-time.Hour)},
	}, now)
	if err != nil {
		t.Fatalf("valid jar must pass: %v", err)
	}
	if len(kept) != 2 {
		t.Fatalf("got %d kept cookies, want 2 (SID + HSID)", len(kept))
	}
	for _, c := range kept {
		if strings.Contains(c.Value, "TRACKER") || c.Name == "NID" {
			t.Fatalf("dropped cookie leaked into kept set: %+v", c)
		}
		if !strings.HasPrefix(c.Domain, ".") {
			t.Fatalf("domain must keep its leading dot, got %q", c.Domain)
		}
	}
}

func errorsIsExpired(err error) bool {
	return err != nil && strings.Contains(err.Error(), "expired or incomplete")
}

func TestSaveLoadCookiesRoundTripEncrypted(t *testing.T) {
	dir := t.TempDir()
	mgr, err := New(dir, Config{}, nil)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	sum, err := mgr.SaveCookies(5094837833, testNetscapeExport(t, time.Now().Add(48*time.Hour)))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if !sum.Stored || sum.Count != 4 { // SID + HSID + NID + meet SID; tracker dropped
		t.Fatalf("summary = %+v, want stored with 4 cookies", sum)
	}
	// The file on disk must not contain a cookie value in plaintext.
	raw, err := os.ReadFile(filepath.Join(dir, "5094837833", "google_cookies.json"))
	if err != nil {
		t.Fatalf("read stored file: %v", err)
	}
	for _, leaked := range []string{"TEST-SID-VALUE", "TEST-HSID-VALUE", "TEST-MEET-SID-VALUE"} {
		if strings.Contains(string(raw), leaked) {
			t.Fatalf("stored file leaks a cookie value in plaintext: %s", leaked)
		}
	}
	if fi, err := os.Stat(filepath.Join(dir, "5094837833", "google_cookies.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("stored file must be 0600, got %v", fi.Mode())
	}
	// Round-trip: values come back intact through decryption.
	loaded, err := mgr.LoadCookies(5094837833)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(loaded) != 4 {
		t.Fatalf("loaded %d cookies, want 4", len(loaded))
	}
	params := loaded.ToNetworkParams()
	if len(params) != 4 || params[0].Name != "SID" || params[0].Value != "TEST-SID-VALUE" {
		t.Fatalf("params = %+v", params)
	}
	if params[0].Expires == 0 {
		t.Fatal("SID param must carry its expiry")
	}
	// Summary is redacted: counts and dates only.
	cs := mgr.CookiesSummary(5094837833)
	if !cs.Stored || cs.Count != 4 || !cs.HasExpiry {
		t.Fatalf("cookie summary = %+v", cs)
	}
	if _, err := mgr.LoadCookieParams(5094837833); err != nil {
		t.Fatalf("load params: %v", err)
	}
}

func TestLoadCookieParamsExpiredJarFailsHonest(t *testing.T) {
	dir := t.TempDir()
	mgr, err := New(dir, Config{}, nil)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	// Save a jar that is valid now, then move time past its expiry by
	// saving a second jar with a short expiry and checking validation
	// directly: LoadCookieParams must refuse an expired SID.
	if _, err := mgr.SaveCookies(42, testNetscapeExport(t, time.Now().Add(24*time.Hour))); err != nil {
		t.Fatalf("save: %v", err)
	}
	stored, err := mgr.LoadCookies(42)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for i := range stored {
		stored[i].ExpiresAt = time.Now().Add(-time.Hour)
	}
	if _, err := ValidateGoogleCookies(stored, time.Now()); err == nil {
		t.Fatal("an all-expired jar must fail validation")
	}
	// No jar at all: a distinct, honest error — not a silent guest join.
	if _, err := mgr.LoadCookieParams(99); err == nil || err != ErrNoGoogleCookies {
		t.Fatalf("missing jar must return ErrNoGoogleCookies, got %v", err)
	}
	// Delete removes the jar.
	if err := mgr.DeleteCookies(42); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if cs := mgr.CookiesSummary(42); cs.Stored {
		t.Fatalf("summary after delete = %+v, want not stored", cs)
	}
}

func TestSaveCookiesRejectsJunk(t *testing.T) {
	dir := t.TempDir()
	mgr, err := New(dir, Config{}, nil)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	for _, raw := range [][]byte{
		[]byte(``),
		[]byte("hello world\n"),
		[]byte(`[{"name":"SID","value":"TEST","domain":".example.com","path":"/"}]`),
	} {
		if _, err := mgr.SaveCookies(7, raw); err == nil {
			t.Fatalf("junk input %q must be rejected", string(raw))
		}
	}
	if cs := mgr.CookiesSummary(7); cs.Stored {
		t.Fatal("a rejected import must not leave a stored jar behind")
	}
}
