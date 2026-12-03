// Cookie import for signed-in Google Meet joins.
//
// OAuth tokens CANNOT become first-party Google session cookies (Google's
// own boundary; see accountHelpText). The only way the bot joins a meeting
// signed in is with real browser session cookies the user exports from his
// own logged-in browser and hands to the bot. This file is that bridge:
//
//   - ParseCookiesInput accepts the standard Netscape cookies.txt export
//     (what Chrome/Firefox extensions produce) and a JSON array of cookie
//     objects, so the user can paste either form.
//   - ValidateGoogleCookies keeps only .google.com / .meet.google.com
//     cookies and requires the session cookies a Google login actually
//     rests on (SID plus at least one of HSID/SSID/SAPISID/APISID/
//     __Secure-1PSID/__Secure-3PSID), all unexpired.
//   - Storage encrypts the whole jar with the same AES-256-GCM + 0600
//     pattern as google_profile.json. Cookie VALUES never appear in logs,
//     errors or UI — only names, domains and expiry dates.
//
// A stored jar that is expired when a session starts must fail the launch
// honestly (ErrGoogleCookiesExpired) — the bot never silently falls back
// to a guest join when signed-in was requested.
package googleauth

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

// StoredCookies is the imported jar.
type StoredCookies []StoredCookie

// StoredCookie is one imported Google session cookie. Values live only in
// the encrypted payload on disk and in memory; they are never logged.
type StoredCookie struct {
	Name      string    `json:"name"`
	Value     string    `json:"value"`
	Domain    string    `json:"domain"`
	Path      string    `json:"path"`
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	Secure    bool      `json:"secure,omitempty"`
	HTTPOnly  bool      `json:"http_only,omitempty"`
	SameSite  string    `json:"same_site,omitempty"`
}

// CookieSummary is the safe, redacted status of a user's stored jar: counts
// and dates only, never values.
type CookieSummary struct {
	Stored         bool      `json:"stored"`
	Count          int       `json:"count"`
	EarliestExpiry time.Time `json:"earliest_expiry,omitempty"`
	HasExpiry      bool      `json:"has_expiry"`
	ImportedAt     time.Time `json:"imported_at,omitempty"`
}

// ErrGoogleCookiesExpired is returned when stored Google cookies are missing
// the required session cookies or they have expired. The caller must tell
// the user to re-export via /account; it must never fall back to guest.
var ErrGoogleCookiesExpired = errors.New("stored Google cookies are expired or incomplete; please re-export them from your browser via /account")

// ErrNoGoogleCookies is returned when no cookie jar is stored at all.
var ErrNoGoogleCookies = errors.New("no Google cookies stored; import them via /account to join signed in")

// Required session cookies for a Google login. SID is the session
// identifier; the others corroborate it. One corroborating cookie is
// enough — different browsers/exports carry different subsets.
var requiredGoogleCookieNames = []string{"HSID", "SSID", "SAPISID", "APISID", "__Secure-1PSID", "__Secure-3PSID"}

const maxCookieImportBytes = 1 << 20 // 1 MiB: a cookies.txt export is kilobytes.

// googleCookieDomains are the only domains an imported jar may carry.
// Anything else in the export is dropped, never stored.
func isGoogleCookieDomain(domain string) bool {
	d := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(domain, ".")))
	return d == "google.com" || d == "meet.google.com"
}

// ParseCookiesInput parses a cookies export: Netscape cookies.txt (the
// standard browser-extension export) or a JSON array/object of cookies.
// It returns the raw cookies; call ValidateGoogleCookies before storing.
func ParseCookiesInput(data []byte) (StoredCookies, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("empty cookie file: send a cookies.txt export or paste its contents")
	}
	if len(data) > maxCookieImportBytes {
		return nil, fmt.Errorf("cookie file is too large (%d bytes, max %d)", len(data), maxCookieImportBytes)
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return parseJSONCookies(trimmed)
	}
	return parseNetscapeCookiesInput(trimmed)
}

// parseNetscapeCookiesInput parses Netscape format lines:
// domain<TAB>include_subdomains<TAB>path<TAB>secure<TAB>expires<TAB>name<TAB>value
// Lines starting with '#' are comments, except the "#HttpOnly_" domain
// prefix, which marks the cookie HttpOnly.
func parseNetscapeCookiesInput(data []byte) (StoredCookies, error) {
	var out []StoredCookie
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "#HttpOnly_") {
			continue
		}
		httpOnly := false
		if strings.HasPrefix(line, "#HttpOnly_") {
			httpOnly = true
			line = strings.TrimPrefix(line, "#HttpOnly_")
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 7 {
			continue // a malformed line is skipped, not fatal
		}
		expiresUnix, _ := strconv.ParseInt(strings.TrimSpace(fields[4]), 10, 64)
		c := StoredCookie{
			Domain:   strings.TrimSpace(fields[0]),
			Path:     strings.TrimSpace(fields[2]),
			Secure:   strings.EqualFold(strings.TrimSpace(fields[3]), "TRUE"),
			Name:     strings.TrimSpace(fields[5]),
			Value:    fields[6],
			HTTPOnly: httpOnly,
		}
		if expiresUnix > 0 {
			c.ExpiresAt = time.Unix(expiresUnix, 0).UTC()
		}
		if c.Name == "" || c.Value == "" {
			continue
		}
		out = append(out, c)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read cookie export: %w", err)
	}
	if len(out) == 0 {
		return nil, errors.New("no cookies found: expected Netscape format (domain, path, secure, expires, name, value) or a JSON cookie array")
	}
	return out, nil
}

// jsonCookie is the accepted JSON shape: an array of these objects (or a
// single object, or {"cookies": [...]}). expires may be a unix timestamp
// or an RFC3339 string; 0 / "" means a session cookie.
type jsonCookie struct {
	Name      string      `json:"name"`
	Value     string      `json:"value"`
	Domain    string      `json:"domain"`
	Path      string      `json:"path"`
	Expires   interface{} `json:"expires"`
	ExpiresAt interface{} `json:"expires_at"`
	Secure    bool        `json:"secure"`
	HTTPOnly  bool        `json:"httpOnly"`
	SameSite  string      `json:"sameSite"`
}

func parseJSONCookies(data []byte) (StoredCookies, error) {
	var raw []jsonCookie
	if err := json.Unmarshal(data, &raw); err != nil {
		var single jsonCookie
		if err2 := json.Unmarshal(data, &single); err2 == nil && single.Name != "" {
			raw = []jsonCookie{single}
		} else {
			var wrapped struct {
				Cookies []jsonCookie `json:"cookies"`
			}
			if err3 := json.Unmarshal(data, &wrapped); err3 != nil || len(wrapped.Cookies) == 0 {
				return nil, fmt.Errorf("parse JSON cookies: %w", err)
			}
			raw = wrapped.Cookies
		}
	}
	var out []StoredCookie
	for _, jc := range raw {
		if jc.Name == "" || jc.Value == "" {
			continue
		}
		c := StoredCookie{Name: jc.Name, Value: jc.Value, Domain: jc.Domain, Path: jc.Path, Secure: jc.Secure, HTTPOnly: jc.HTTPOnly, SameSite: jc.SameSite}
		if c.Path == "" {
			c.Path = "/"
		}
		if exp, ok := parseJSONExpiry(jc.Expires); ok {
			c.ExpiresAt = exp
		} else if exp, ok := parseJSONExpiry(jc.ExpiresAt); ok {
			c.ExpiresAt = exp
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, errors.New("no cookies found in JSON export")
	}
	return out, nil
}

func parseJSONExpiry(v interface{}) (time.Time, bool) {
	switch t := v.(type) {
	case nil:
		return time.Time{}, false
	case float64:
		if t <= 0 {
			return time.Time{}, false
		}
		return time.Unix(int64(t), 0).UTC(), true
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return time.Time{}, false
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			return time.Unix(n, 0).UTC(), true
		}
		if parsed, err := time.Parse(time.RFC3339, s); err == nil {
			return parsed.UTC(), true
		}
		return time.Time{}, false
	}
	return time.Time{}, false
}

// ValidateGoogleCookies keeps only Google/Meet cookies, drops expired ones,
// and requires the session cookies a Google login rests on. It returns the
// kept cookies (never the dropped ones) or an error naming only the missing
// / expired cookie NAMES — values are never included.
func ValidateGoogleCookies(cookies StoredCookies, now time.Time) (StoredCookies, error) {
	var kept []StoredCookie
	var expiredNames []string
	seen := map[string]bool{}
	for _, c := range cookies {
		if !isGoogleCookieDomain(c.Domain) {
			continue
		}
		name := strings.TrimSpace(c.Name)
		if name == "" || c.Value == "" {
			continue
		}
		domain := "." + strings.ToLower(strings.TrimSpace(strings.TrimPrefix(c.Domain, ".")))
		if !c.ExpiresAt.IsZero() && !c.ExpiresAt.After(now) {
			expiredNames = append(expiredNames, name)
			continue
		}
		key := domain + "\x00" + name + "\x00" + c.Path
		if seen[key] {
			continue
		}
		seen[key] = true
		kept = append(kept, StoredCookie{
			Name: name, Value: c.Value, Domain: domain,
			Path:      firstNonEmpty(c.Path, "/"),
			ExpiresAt: c.ExpiresAt, Secure: c.Secure,
			HTTPOnly: c.HTTPOnly, SameSite: c.SameSite,
		})
	}
	if len(kept) == 0 {
		if len(expiredNames) > 0 {
			return nil, fmt.Errorf("%w (expired: %s)", ErrGoogleCookiesExpired, strings.Join(uniqueNames(expiredNames), ", "))
		}
		return nil, fmt.Errorf("%w: no .google.com / .meet.google.com cookies in the export", ErrGoogleCookiesExpired)
	}
	var missing []string
	if !hasUnexpired(kept, "SID", now) {
		missing = append(missing, "SID")
	}
	corroborated := false
	for _, n := range requiredGoogleCookieNames {
		if hasUnexpired(kept, n, now) {
			corroborated = true
			break
		}
	}
	if !corroborated {
		missing = append(missing, "one of HSID/SSID/SAPISID/APISID")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("%w: missing required session cookie(s): %s", ErrGoogleCookiesExpired, strings.Join(missing, ", "))
	}
	return kept, nil
}

func hasUnexpired(cookies StoredCookies, name string, now time.Time) bool {
	for _, c := range cookies {
		if c.Name == name && (c.ExpiresAt.IsZero() || c.ExpiresAt.After(now)) {
			return true
		}
	}
	return false
}

func uniqueNames(names []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ToNetworkParams converts stored cookies to CDP cookie params for
// injection into the Meet browser context. Domain keeps its leading dot
// (include subdomains); Expires is omitted for session cookies.
func (cookies StoredCookies) ToNetworkParams() []*proto.NetworkCookieParam {
	out := make([]*proto.NetworkCookieParam, 0, len(cookies))
	for _, c := range cookies {
		p := &proto.NetworkCookieParam{
			Name: c.Name, Value: c.Value, Domain: c.Domain,
			Path: c.Path, Secure: c.Secure, HTTPOnly: c.HTTPOnly,
		}
		if c.SameSite != "" {
			p.SameSite = proto.NetworkCookieSameSite(c.SameSite)
		}
		if !c.ExpiresAt.IsZero() {
			p.Expires = proto.TimeSinceEpoch(float64(c.ExpiresAt.Unix()))
		}
		out = append(out, p)
	}
	return out
}

// EarliestExpiry returns the soonest non-zero expiry among the cookies.
func (cookies StoredCookies) EarliestExpiry() (time.Time, bool) {
	var earliest time.Time
	found := false
	for _, c := range cookies {
		if c.ExpiresAt.IsZero() {
			continue
		}
		if !found || c.ExpiresAt.Before(earliest) {
			earliest, found = c.ExpiresAt, true
		}
	}
	return earliest, found
}

func (m *Manager) cookiesPath(userID int64) string {
	if userID <= 0 {
		return ""
	}
	return filepath.Join(m.baseDir, strconv.FormatInt(userID, 10), "google_cookies.json")
}

func (m *Manager) cookiesAAD(userID int64) string {
	return fmt.Sprintf("google-cookies:%d", userID)
}

// storedCookieFile is the on-disk shape: the jar is one AES-256-GCM
// ciphertext; the metadata beside it carries counts and dates only.
type storedCookieFile struct {
	EncryptedPayload string    `json:"encrypted_payload"`
	Count            int       `json:"count"`
	EarliestExpiry   time.Time `json:"earliest_expiry,omitempty"`
	ImportedAt       time.Time `json:"imported_at"`
}

// SaveCookies validates a raw export and stores it encrypted for userID.
// It replaces any previously stored jar. Only counts, domains and expiry
// are logged — never cookie values.
func (m *Manager) SaveCookies(userID int64, raw []byte) (CookieSummary, error) {
	if userID <= 0 {
		return CookieSummary{}, errors.New("invalid user id")
	}
	parsed, err := ParseCookiesInput(raw)
	if err != nil {
		return CookieSummary{}, err
	}
	kept, err := ValidateGoogleCookies(parsed, time.Now())
	if err != nil {
		return CookieSummary{}, err
	}
	plain, err := json.Marshal(kept)
	if err != nil {
		return CookieSummary{}, fmt.Errorf("marshal cookies: %w", err)
	}
	enc, err := encryptToken(m.cipherKey, string(plain), m.cookiesAAD(userID))
	if err != nil {
		return CookieSummary{}, fmt.Errorf("encrypt cookies: %w", err)
	}
	earliest, hasExpiry := kept.EarliestExpiry()
	sum := CookieSummary{
		Stored: true, Count: len(kept),
		EarliestExpiry: earliest, HasExpiry: hasExpiry,
		ImportedAt: time.Now().UTC(),
	}
	doc := storedCookieFile{
		EncryptedPayload: enc, Count: len(kept),
		EarliestExpiry: earliest, ImportedAt: sum.ImportedAt,
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return CookieSummary{}, fmt.Errorf("marshal cookie file: %w", err)
	}
	path := m.cookiesPath(userID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return CookieSummary{}, fmt.Errorf("create user profile dir: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return CookieSummary{}, fmt.Errorf("write cookies: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return CookieSummary{}, fmt.Errorf("commit cookies: %w", err)
	}
	if m.log != nil {
		m.log.Infof("[PIPELINE:googleauth] user %d: stored %d Google cookies (earliest expiry %s)", userID, len(kept), expiryString(earliest, hasExpiry))
	}
	return sum, nil
}

// LoadCookies returns the stored jar for userID, or (nil, nil) when none is
// stored. A stored jar that no longer decrypts or parses is an error, not
// an empty result: silently joining as a guest would hide the breakage.
func (m *Manager) LoadCookies(userID int64) (StoredCookies, error) {
	if userID <= 0 {
		return nil, errors.New("invalid user id")
	}
	path := m.cookiesPath(userID)
	m.mu.RLock()
	data, err := os.ReadFile(path)
	m.mu.RUnlock()
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read cookies: %w", err)
	}
	var doc storedCookieFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("corrupt cookie file: %w", err)
	}
	plain, err := decryptToken(m.cipherKey, doc.EncryptedPayload, m.cookiesAAD(userID))
	if err != nil {
		return nil, fmt.Errorf("decrypt cookies: %w", err)
	}
	var cookies StoredCookies
	if err := json.Unmarshal([]byte(plain), &cookies); err != nil {
		return nil, fmt.Errorf("corrupt cookie payload: %w", err)
	}
	return cookies, nil
}

// LoadCookieParams returns the stored jar as CDP params, validated and
// unexpired. ErrNoGoogleCookies when nothing is stored, ErrGoogleCookiesExpired
// when the stored jar no longer has the required session cookies.
func (m *Manager) LoadCookieParams(userID int64) ([]*proto.NetworkCookieParam, error) {
	stored, err := m.LoadCookies(userID)
	if err != nil {
		return nil, err
	}
	if len(stored) == 0 {
		return nil, ErrNoGoogleCookies
	}
	kept, err := ValidateGoogleCookies(stored, time.Now())
	if err != nil {
		return nil, err
	}
	return kept.ToNetworkParams(), nil
}

// CookiesSummary returns the redacted status of the stored jar.
func (m *Manager) CookiesSummary(userID int64) CookieSummary {
	if userID <= 0 {
		return CookieSummary{}
	}
	path := m.cookiesPath(userID)
	data, err := os.ReadFile(path)
	if err != nil {
		return CookieSummary{}
	}
	var doc storedCookieFile
	if err := json.Unmarshal(data, &doc); err != nil {
		return CookieSummary{}
	}
	sum := CookieSummary{
		Stored: true, Count: doc.Count,
		EarliestExpiry: doc.EarliestExpiry,
		HasExpiry:      !doc.EarliestExpiry.IsZero(),
		ImportedAt:     doc.ImportedAt,
	}
	return sum
}

// DeleteCookies removes the stored jar for userID.
func (m *Manager) DeleteCookies(userID int64) error {
	if userID <= 0 {
		return errors.New("invalid user id")
	}
	path := m.cookiesPath(userID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete cookies: %w", err)
	}
	if m.log != nil {
		m.log.Infof("[PIPELINE:googleauth] user %d: deleted stored Google cookies", userID)
	}
	return nil
}

func expiryString(t time.Time, has bool) string {
	if !has {
		return "session-only"
	}
	return t.Format("2006-01-02 15:04 UTC")
}
