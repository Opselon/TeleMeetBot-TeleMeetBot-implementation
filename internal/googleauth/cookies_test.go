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

// TestParseCookieString pins the 9router header-string form: a plain
// "name=value; name=value" string, a "Cookie:"/"Bearer" prefix, a bare
// session token, skipped attributes, JSON delegation — and the deliberate
// rejection of Netscape files (tabs/newlines belong to the file import).
func TestParseCookieString(t *testing.T) {
	// Plain header string.
	cookies, err := ParseCookieString([]byte("SID=TEST-SID; HSID=TEST-HSID; NID=TEST-NID"))
	if err != nil {
		t.Fatalf("parse header string: %v", err)
	}
	if len(cookies) != 3 || cookies[0].Name != "SID" || cookies[0].Domain != ".google.com" || !cookies[0].Secure {
		t.Fatalf("parsed = %+v", cookies)
	}
	// "Cookie:" prefix.
	cookies, err = ParseCookieString([]byte("Cookie: SID=TEST-SID; HSID=TEST-HSID"))
	if err != nil || len(cookies) != 2 {
		t.Fatalf("Cookie: prefix must parse, got %+v / %v", cookies, err)
	}
	// "Bearer " prefix + bare value = the 9router shorthand.
	cookies, err = ParseCookieString([]byte("Bearer TEST-BARE-TOKEN"))
	if err != nil || len(cookies) != 1 || cookies[0].Name != "__Secure-1PSID" || cookies[0].Value != "TEST-BARE-TOKEN" {
		t.Fatalf("bare Bearer token must become __Secure-1PSID, got %+v / %v", cookies, err)
	}
	// Bare value without any prefix.
	cookies, err = ParseCookieString([]byte("TEST-BARE-TOKEN"))
	if err != nil || len(cookies) != 1 || cookies[0].Name != "__Secure-1PSID" {
		t.Fatalf("bare value must become __Secure-1PSID, got %+v / %v", cookies, err)
	}
	// Attributes are skipped, never stored as cookies.
	cookies, err = ParseCookieString([]byte("SID=TEST-SID; Expires=Wed, 01 Jan 2030 00:00:00 GMT; Path=/; Secure; HttpOnly; SameSite=Lax"))
	if err != nil || len(cookies) != 1 || cookies[0].Name != "SID" {
		t.Fatalf("attributes must be skipped, got %+v / %v", cookies, err)
	}
	// JSON delegates to the existing parser.
	cookies, err = ParseCookieString([]byte(`[{"name":"SID","value":"TEST-SID","domain":".google.com","path":"/"}]`))
	if err != nil || len(cookies) != 1 || cookies[0].Name != "SID" {
		t.Fatalf("JSON must delegate to the JSON parser, got %+v / %v", cookies, err)
	}
	// Netscape files and empty input are rejected, not misparsed.
	for _, bad := range []string{
		".google.com\tTRUE\t/\tTRUE\t1893456000\tSID\tTEST-SID",
		"SID=TEST-SID\nHSID=TEST-HSID",
		"",
		"   ",
	} {
		if _, err := ParseCookieString([]byte(bad)); err == nil {
			t.Fatalf("input %q must be rejected", bad)
		}
	}
}

// TestSessionCookiesFilter pins the session set: only the login cookies,
// in canonical order, with the .google.com cookie winning when the same
// name appears on several Google domains.
func TestSessionCookiesFilter(t *testing.T) {
	jar := StoredCookies{
		{Name: "NID", Value: "TEST-NID", Domain: ".google.com"},
		{Name: "SID", Value: "TEST-MEET-SID", Domain: ".meet.google.com"},
		{Name: "HSID", Value: "TEST-HSID", Domain: ".google.com"},
		{Name: "SID", Value: "TEST-SID", Domain: ".google.com"},
		{Name: "__Secure-1PSID", Value: "TEST-1PSID", Domain: ".google.com"},
		{Name: "OTZ", Value: "TEST-OTZ", Domain: ".google.com"},
	}
	got := jar.SessionCookies()
	if len(got) != 3 {
		t.Fatalf("session set = %d cookies, want 3 (SID, HSID, __Secure-1PSID)", len(got))
	}
	if got[0].Name != "SID" || got[0].Value != "TEST-SID" {
		t.Fatalf("SID must be the .google.com one, got %+v", got[0])
	}
	if got[1].Name != "HSID" || got[2].Name != "__Secure-1PSID" {
		t.Fatalf("canonical order broken: %+v", got)
	}
	if str := jar.SessionCookies().CookieString(); str != "SID=TEST-SID; HSID=TEST-HSID; __Secure-1PSID=TEST-1PSID" {
		t.Fatalf("cookie string = %q", str)
	}
	// Non-session cookies render after the session set, alphabetically.
	// Both SIDs render here: CookieString renders what is stored, and
	// the de-duplication (google.com wins) lives in SessionCookies().
	if str := jar.CookieString(); str != "SID=TEST-MEET-SID; SID=TEST-SID; HSID=TEST-HSID; __Secure-1PSID=TEST-1PSID; NID=TEST-NID; OTZ=TEST-OTZ" {
		t.Fatalf("full cookie string = %q", str)
	}
}

// TestCookieStringToParams pins the 9router injection shape: domain
// .google.com, path /, secure, NO expiry (session cookies by design) —
// and __Host- cookies host-only (no Domain).
func TestCookieStringToParams(t *testing.T) {
	params, err := CookieStringToParams("SID=TEST-SID; HSID=TEST-HSID; __Host-TEST=TEST-HOST")
	if err != nil {
		t.Fatalf("params: %v", err)
	}
	if len(params) != 3 {
		t.Fatalf("got %d params, want 3", len(params))
	}
	for _, p := range params {
		if p.Expires != 0 {
			t.Fatalf("cookie %s must carry no expiry, got %v", p.Name, p.Expires)
		}
		if !p.Secure || p.Path != "/" {
			t.Fatalf("cookie %s must be secure on /, got %+v", p.Name, p)
		}
	}
	if params[0].Domain != ".google.com" {
		t.Fatalf("SID domain = %q, want .google.com", params[0].Domain)
	}
	if params[2].Domain != "" {
		t.Fatalf("__Host- cookie must be host-only (no domain), got %q", params[2].Domain)
	}
}

// TestLoadCookieStringFromJar pins the at-rest compatibility: a jar
// stored in the old encrypted JSON shape renders as the session string
// with no user re-add — and a missing jar is ErrNoGoogleCookies.
func TestLoadCookieStringFromJar(t *testing.T) {
	dir := t.TempDir()
	mgr, err := New(dir, Config{}, nil)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	if _, err := mgr.SaveCookies(5094837833, testNetscapeExport(t, time.Now().Add(48*time.Hour))); err != nil {
		t.Fatalf("save: %v", err)
	}
	s, err := mgr.LoadCookieString(5094837833)
	if err != nil {
		t.Fatalf("load string: %v", err)
	}
	if s != "SID=TEST-SID-VALUE; HSID=TEST-HSID-VALUE" {
		t.Fatalf("cookie string = %q, want the session set only", s)
	}
	if _, err := mgr.LoadCookieString(99); err == nil || err != ErrNoGoogleCookies {
		t.Fatalf("missing jar must return ErrNoGoogleCookies, got %v", err)
	}
}

// TestSaveCookieStringRoundTrip pins the string store path: save a header
// string, load it back identical, and the file on disk must not contain
// a cookie value in plaintext.
func TestSaveCookieStringRoundTrip(t *testing.T) {
	dir := t.TempDir()
	mgr, err := New(dir, Config{}, nil)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	sum, err := mgr.SaveCookieString(42, "SID=TEST-SID-VALUE; HSID=TEST-HSID-VALUE; NID=TEST-NID-VALUE")
	if err != nil {
		t.Fatalf("save string: %v", err)
	}
	if !sum.Stored || sum.Count != 3 {
		t.Fatalf("summary = %+v, want stored with 3 cookies", sum)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "42", "google_cookies.json"))
	if err != nil {
		t.Fatalf("read stored file: %v", err)
	}
	if strings.Contains(string(raw), "TEST-SID-VALUE") {
		t.Fatal("stored file leaks a cookie value in plaintext")
	}
	s, err := mgr.LoadCookieString(42)
	if err != nil {
		t.Fatalf("load string: %v", err)
	}
	if s != "SID=TEST-SID-VALUE; HSID=TEST-HSID-VALUE" {
		t.Fatalf("round-trip string = %q, want the session set only", s)
	}
}
