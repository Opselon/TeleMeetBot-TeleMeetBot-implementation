package media

import (
	"bufio"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// Netscape cookie jar loading for the shared cookie session.
//
// YouTube's "Sign in to confirm you're not a bot" and Google Meet's guest
// host gate are both ACCOUNT gates: they follow the account, not the IP, so
// neither the egress ladder nor a different datacenter can answer them. The
// one supported remedy is a real authenticated session (SID/HSID/
// __Secure-1PSID cookies) exported from a logged-in browser.
//
// This file parses the Netscape format yt-dlp itself documents
// (https://everything.curl.dev/http/cookies) so ONE jar
// (download.cookies_file) serves every engine, the telegram-to-rubika
// COOKIES_FILE pattern:
//   - yt-dlp gets it as --cookies FILE, unchanged;
//   - the engine injects the Google/YouTube cookies into every Chromium
//     (join-race candidates before the Meet tab loads, the legacy session
//     browser, and the media tab) via CDP, so Meet sees a signed-in
//     account instead of a guest and the watch page clears the same gate
//     instead of dying on LOGIN_REQUIRED.
//
// A connected Google Account is NOT this: it holds OAuth Bearer tokens,
// and Google prohibits converting OAuth tokens into first-party session
// cookies. The tokens authenticate the user to Google APIs; they do not
// log a browser into youtube.com or meet.google.com.
//
// Cookie VALUES are secrets: nothing in this package (or its callers) may
// log them — counts and cookie names only.

// LoadCookiesFile parses a Netscape-format cookie jar. It returns the
// cookies in CDP-injectable form. A file that cannot be read or parsed
// yields an error — never a silent empty jar, which would look like
// "the bot check won" instead of "the config is wrong".
//
// Domain semantics: a leading dot is PRESERVED when the jar says the
// cookie covers subdomains (domain column ".google.com" or the
// include-subdomains column TRUE) and absent for host-only cookies
// ("meet.google.com"). The CDP conversion relies on that distinction:
// flattening both to a bare host either widens a host-only cookie to
// every subdomain or narrows a domain cookie so Meet never sees it.
func LoadCookiesFile(path string) ([]*http.Cookie, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	return parseNetscapeCookies(path)
}

// parseNetscapeCookies reads and parses the jar.
func parseNetscapeCookies(path string) ([]*http.Cookie, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cookies_file: %w", err)
	}
	defer f.Close()

	var out []*http.Cookie
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		httpOnly := false
		if strings.HasPrefix(line, "#HttpOnly_") {
			// curl/yt-dlp convention: HttpOnly cookies are written as a
			// comment-shaped line so old parsers skip them. They are
			// exactly the session cookies that matter here — parse them.
			httpOnly = true
			line = strings.TrimPrefix(line, "#HttpOnly_")
		} else if strings.HasPrefix(line, "#") {
			continue // the format's own comments and header line
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		// domain<TAB>include_subdomains<TAB>path<TAB>secure<TAB>expires<TAB>name<TAB>value
		fields := strings.Split(line, "\t")
		if len(fields) < 7 {
			continue // a malformed line is skipped, not fatal
		}
		domain := strings.TrimSpace(fields[0])
		includeSub := strings.EqualFold(strings.TrimSpace(fields[1]), "TRUE")
		pathAttr := fields[2]
		if pathAttr == "" {
			pathAttr = "/"
		}
		secure := strings.EqualFold(strings.TrimSpace(fields[3]), "TRUE")
		name := strings.TrimSpace(fields[5])
		if domain == "" || name == "" {
			continue
		}
		if includeSub && !strings.HasPrefix(domain, ".") {
			domain = "." + domain
		}
		c := &http.Cookie{
			Name:     name,
			Value:    strings.Join(fields[6:], "\t"),
			Domain:   domain,
			Path:     pathAttr,
			Secure:   secure,
			HttpOnly: httpOnly,
		}
		// Expires is unix seconds; 0 (or unparseable) is a session cookie.
		if secs, err := strconv.ParseInt(strings.TrimSpace(fields[4]), 10, 64); err == nil && secs > 0 {
			c.Expires = time.Unix(secs, 0).UTC()
		}
		out = append(out, c)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("cookies_file: read %s: %w", path, err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("cookies_file: %s contains no cookies (expected Netscape format: domain<TAB>subdomains<TAB>path<TAB>secure<TAB>expires<TAB>name<TAB>value)", path)
	}
	return out, nil
}
