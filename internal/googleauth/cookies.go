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
//   - ParseCookieString accepts a plain "name=value; name=value" header
//     string (the 9router form): the canonical RUNTIME form of the jar.
//     Every session renders it fresh from the stored jar and injects it
//     into a fresh browser context — the bot never depends on Chromium's
//     on-disk cookie store, which is what killed every earlier attempt
//     (session-scoped cookies purged on close, stale state re-exported
//     as "signed in").
//   - ValidateGoogleCookies keeps only .google.com / .meet.google.com
//     cookies and requires the session cookies a Google login actually
//     rests on (SID plus at least one of HSID/SSID/SAPISID/APISID/
//     __Secure-1PSID/__Secure-3PSID), all unexpired.
//   - Storage encrypts the whole jar with the same AES-256-GCM + 0600
//     pattern as google_profile.json. Cookie VALUES never appear in logs,
//     errors or UI — only names, domains and expiry dates.
//
// DEVIATION FROM 9ROUTER (deliberate, recorded): 9router stores the
// cookie string itself as the persisted form. This bot keeps the
// encrypted JSON jar as the at-rest format and renders the string from
// it at every load (LoadCookieString), so a jar stored before this
// rework stays readable with no user re-add. The string — not the jar
// file, not Chromium's profile store — is the canonical runtime form.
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
	"sort"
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

// sessionCookieOrder is the canonical order of the session set in the
// runtime cookie string: the cookies a Google login actually rests on.
// It is the 9router string's shape — SID first, then the corroborators.
var sessionCookieOrder = []string{"SID", "HSID", "SSID", "SAPISID", "APISID", "__Secure-1PSID", "__Secure-3PSID", "__Secure-1PSIDTS"}

// cookieStringAttributeNames are Cookie-header attribute names, never
// cookie names: they are skipped when parsing a header string, with or
// without a value ("Secure" / "HttpOnly" ride bare).
var cookieStringAttributeNames = map[string]bool{
	"expires": true, "max-age": true, "path": true, "domain": true,
	"secure": true, "httponly": true, "samesite": true,
	"partitioned": true, "priority": true,
}

// ParseCookieString parses a plain "name=value; name=value" Cookie header
// string — the 9router form — into stored cookies. It also accepts a
// leading "Cookie:" header name, a "Bearer " prefix, and a JSON cookie
// document (delegated to the existing JSON parser). A bare value with no
// name is the 9router shorthand for the session token itself:
// __Secure-1PSID=<value>. Attribute names (Expires, Path, Secure, …)
// are skipped, never stored as cookies. A Netscape file (tabs/newlines)
// is rejected here on purpose: it belongs to ParseCookiesInput, and
// silently re-reading its lines as one giant cookie value would store
// garbage as __Secure-1PSID.
func ParseCookieString(data []byte) (StoredCookies, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("empty cookie string: paste \"name=value; name=value\"")
	}
	if len(data) > maxCookieImportBytes {
		return nil, fmt.Errorf("cookie string is too large (%d bytes, max %d)", len(data), maxCookieImportBytes)
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return parseJSONCookies(trimmed)
	}
	if bytes.ContainsAny(trimmed, "\t\r\n") {
		return nil, errors.New("not a cookie string: expected \"name=value; name=value\" (a cookies.txt export has tabs/newlines — send it as a file instead)")
	}
	s := strings.TrimSpace(string(trimmed))
	if len(s) >= 7 && strings.EqualFold(s[:7], "cookie:") {
		s = strings.TrimSpace(s[7:])
	}
	if len(s) >= 7 && strings.EqualFold(s[:7], "bearer ") {
		s = strings.TrimSpace(s[7:])
	}
	var out []StoredCookie
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if eq := strings.Index(part, "="); eq >= 0 {
			name := strings.TrimSpace(part[:eq])
			value := strings.TrimSpace(part[eq+1:])
			if name == "" || value == "" {
				continue
			}
			if cookieStringAttributeNames[strings.ToLower(name)] {
				continue
			}
			if seen[name] {
				continue // first occurrence wins
			}
			seen[name] = true
			out = append(out, StoredCookie{Name: name, Value: value, Domain: ".google.com", Path: "/", Secure: true})
		} else {
			// A bare token: an attribute flag ("Secure", "HttpOnly") or
			// the 9router shorthand for the session token itself.
			if cookieStringAttributeNames[strings.ToLower(part)] {
				continue
			}
			if seen["__Secure-1PSID"] {
				continue
			}
			seen["__Secure-1PSID"] = true
			out = append(out, StoredCookie{Name: "__Secure-1PSID", Value: part, Domain: ".google.com", Path: "/", Secure: true})
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no cookies found in cookie string: expected \"name=value; name=value\"")
	}
	return out, nil
}

// SessionCookies returns only the session set — the cookies a Google
// login rests on, in canonical order. When the same name appears on
// several Google domains (a jar can hold both a .google.com SID and a
// .meet.google.com SID), the .google.com one wins: the runtime string
// collapses domains to .google.com, so the meet one must not overwrite
// the google one. Everything else in the jar (NID, OTZ, …) is kept in
// storage but is not part of the sign-in string.
func (cookies StoredCookies) SessionCookies() StoredCookies {
	order := map[string]int{}
	for i, name := range sessionCookieOrder {
		order[name] = i
	}
	byName := map[string]StoredCookie{}
	for _, c := range cookies {
		if _, ok := order[c.Name]; !ok {
			continue
		}
		cur, exists := byName[c.Name]
		if !exists || (!isGoogleComDomain(cur.Domain) && isGoogleComDomain(c.Domain)) {
			byName[c.Name] = c
		}
	}
	out := make(StoredCookies, 0, len(byName))
	for _, name := range sessionCookieOrder {
		if c, ok := byName[name]; ok {
			out = append(out, c)
		}
	}
	return out
}

func isGoogleComDomain(d string) bool {
	return strings.ToLower(strings.TrimSpace(strings.TrimPrefix(d, "."))) == "google.com"
}

// CookieString renders the cookies as a "name=value; name=value" header
// string in stable order: the session set in canonical order first,
// anything else alphabetically after it. Values are never redacted here
// — this string IS the credential — so callers must treat the result
// like a password: store encrypted, never log.
func (cookies StoredCookies) CookieString() string {
	idx := map[string]int{}
	for i, name := range sessionCookieOrder {
		idx[name] = i
	}
	sorted := append(StoredCookies(nil), cookies...)
	sort.SliceStable(sorted, func(i, j int) bool {
		ii, iok := idx[sorted[i].Name]
		jj, jok := idx[sorted[j].Name]
		if iok && jok {
			return ii < jj
		}
		if iok {
			return true
		}
		if jok {
			return false
		}
		return sorted[i].Name < sorted[j].Name
	})
	var parts []string
	for _, c := range sorted {
		if c.Name == "" || c.Value == "" {
			continue
		}
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

// CookieStringToParams converts a cookie string to CDP params for
// injection into a fresh browser context — the 9router injection shape:
// domain .google.com, path /, secure, and NO expiry. A cookie with no
// expiry is a session cookie in Chromium: it lives exactly as long as
// the browser that was seeded with it, which is the whole point —
// nothing is expected to survive the close, because the next launch
// re-renders the string from the jar and injects it again. __Host-
// cookies are host-only by definition, so they carry no Domain.
func CookieStringToParams(s string) ([]*proto.NetworkCookieParam, error) {
	parsed, err := ParseCookieString([]byte(s))
	if err != nil {
		return nil, err
	}
	out := make([]*proto.NetworkCookieParam, 0, len(parsed))
	for _, c := range parsed {
		p := &proto.NetworkCookieParam{
			Name: c.Name, Value: c.Value, Path: "/",
			Domain: ".google.com", Secure: true,
		}
		if strings.HasPrefix(c.Name, "__Host-") {
			p.Domain = ""
		}
		out = append(out, p)
	}
	return out, nil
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
	return m.storeCookies(userID, kept)
}

// SaveCookieString validates a "name=value; name=value" header string and
// stores it encrypted for userID — the 9router form, accepted by the
// manual import and by the live add-profile flow. It replaces any
// previously stored jar.
func (m *Manager) SaveCookieString(userID int64, s string) (CookieSummary, error) {
	if userID <= 0 {
		return CookieSummary{}, errors.New("invalid user id")
	}
	parsed, err := ParseCookieString([]byte(s))
	if err != nil {
		return CookieSummary{}, err
	}
	kept, err := ValidateGoogleCookies(parsed, time.Now())
	if err != nil {
		return CookieSummary{}, err
	}
	return m.storeCookies(userID, kept)
}

// storeCookies writes an already-validated jar to the encrypted store.
func (m *Manager) storeCookies(userID int64, kept StoredCookies) (CookieSummary, error) {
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

// LoadCookieString returns the stored jar as a 9router-style cookie
// string: the session set only, in canonical order. The encrypted JSON
// jar stays the at-rest format (see the package doc): a jar stored
// before this rework stays readable with no user re-add, and the string
// is the canonical runtime form — every launch re-renders it from the
// jar and injects it into a fresh browser context.
func (m *Manager) LoadCookieString(userID int64) (string, error) {
	stored, err := m.LoadCookies(userID)
	if err != nil {
		return "", err
	}
	if len(stored) == 0 {
		return "", ErrNoGoogleCookies
	}
	kept, err := ValidateGoogleCookies(stored, time.Now())
	if err != nil {
		return "", err
	}
	return kept.SessionCookies().CookieString(), nil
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
