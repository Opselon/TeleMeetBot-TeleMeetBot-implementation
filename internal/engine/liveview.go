// Live view of a session's Meet tab.
//
// The /live link (internal/web) shows the session's Chromium Meet tab as a
// live screenshot and lets the operator click and type into THAT tab only,
// so when the bot is stuck on a join gate he can press the button the bot
// missed (Join now / Ask to join / Continue as guest) himself. The media
// tab is never touched: every method here drives s.meetPage and nothing
// else.
//
// Concurrency: the join loop drives the same tab (Evals, clicks, reloads)
// while the viewer polls screenshots and clicks. rod serializes CDP calls
// per page, so a screenshot or click never corrupts the tab — it only
// queues behind the join loop's own call. A viewer click can race the
// bot's own click or a re-entry reload; the click is then simply lost and
// the viewer clicks again. Screenshots are in-memory PNG bytes only; no
// frame is ever written to disk, and no page content is ever logged.
package engine

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

// liveMaxTypeLen bounds one forwarded typing action.
const liveMaxTypeLen = 512

// liveClickBound bounds one forwarded click: viewport coordinates only.
// The page scales displayed-image coordinates to screenshot pixels, and
// the screenshot is the tab viewport, so anything above this is a bug or
// an abuse attempt, never a real button.
const liveClickBound = 10000

// liveKeys maps the named keys the live page may forward. Anything else
// is rejected: the page only ever needs these to complete a join (name
// field navigation, dismissing dialogs).
var liveKeys = map[string]input.Key{
	"Enter":      input.Enter,
	"Tab":        input.Tab,
	"Backspace":  input.Backspace,
	"Escape":     input.Escape,
	"ArrowDown":  input.ArrowDown,
	"ArrowUp":    input.ArrowUp,
	"ArrowLeft":  input.ArrowLeft,
	"ArrowRight": input.ArrowRight,
}

// MeetScreenshot captures the current Meet tab as a PNG (viewport only).
// A nil tab (Meet not opened yet) is an error the caller turns into 404.
func (s *Session) MeetScreenshot() ([]byte, error) {
	meet := s.meetTab()
	if meet == nil {
		return nil, errors.New("live view: no Meet tab open yet")
	}
	shot, err := meet.Screenshot(false, &proto.PageCaptureScreenshot{Format: proto.PageCaptureScreenshotFormatPng})
	if err != nil {
		return nil, fmt.Errorf("live view: capture Meet tab: %w", err)
	}
	return shot, nil
}

// MeetClick performs a real mouse click at viewport coordinates (x, y)
// in the Meet tab. Coordinates are validated before any CDP call (and
// before the tab is even resolved, so bad input fails fast).
func (s *Session) MeetClick(x, y float64) error {
	if x < 0 || y < 0 || x > liveClickBound || y > liveClickBound {
		return errors.New("live view: click coordinates out of range")
	}
	meet := s.meetTab()
	if meet == nil {
		return errors.New("live view: no Meet tab open yet")
	}
	if err := meet.Mouse.MoveTo(proto.Point{X: x, Y: y}); err != nil {
		return fmt.Errorf("live view: move mouse: %w", err)
	}
	if err := meet.Mouse.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return fmt.Errorf("live view: click: %w", err)
	}
	return nil
}

// MeetType forwards typed text to the focused element in the Meet tab —
// keystroke by keystroke, never logged, never stored. The text lives
// only in this call's argument and in Chromium's input pipeline. The
// text is validated before the tab is resolved, so bad input fails fast.
func (s *Session) MeetType(text string) error {
	runes := []rune(text)
	if len(runes) == 0 {
		return errors.New("live view: nothing to type")
	}
	if len(runes) > liveMaxTypeLen {
		return fmt.Errorf("live view: text too long (%d characters, max %d)", len(runes), liveMaxTypeLen)
	}
	meet := s.meetTab()
	if meet == nil {
		return errors.New("live view: no Meet tab open yet")
	}
	keys := make([]input.Key, 0, len(runes))
	for _, r := range runes {
		keys = append(keys, input.Key(r))
	}
	if err := meet.Keyboard.Type(keys...); err != nil {
		return fmt.Errorf("live view: type text: %w", err)
	}
	return nil
}

// MeetPressKey forwards one named control key (Enter, Tab, Backspace,
// Escape, arrows) to the Meet tab. The key name is validated before the
// tab is resolved, so bad input fails fast.
func (s *Session) MeetPressKey(name string) error {
	key, ok := liveKeys[name]
	if !ok {
		return fmt.Errorf("live view: unsupported key %q", name)
	}
	meet := s.meetTab()
	if meet == nil {
		return errors.New("live view: no Meet tab open yet")
	}
	if err := meet.Keyboard.Press(key); err != nil {
		return fmt.Errorf("live view: press key: %w", err)
	}
	return nil
}

// MeetReading is the bot's own current reading of the Meet page: the
// classifier stage (the same meetStage the join loop uses) plus the
// visible controls the page currently offers. The viewer compares this
// against the screenshot: a button visible in the image but missing here
// is exactly what the bot failed to see. OK is false when the page could
// not be read (no tab yet, or the join loop is holding the page and the
// short read timed out) — the caller then shows the session state
// instead, never a stale reading.
type MeetReading struct {
	Stage    string
	Info     string
	Elements []string
	OK       bool
}

// meetElementsListJS lists the visible controls on the page: buttons by
// their label, inputs by placeholder/label. Same visibility rule as the
// classifier's vis() helper (rect >= 2x2, not hidden). Capped so one
// poll can never return a wall of text.
const meetElementsListJS = `() => {
  const out = [];
  const vis = el => {
    try {
      const r = el.getBoundingClientRect();
      if (r.width < 2 || r.height < 2) return false;
      const cs = getComputedStyle(el);
      return cs.visibility !== 'hidden' && cs.display !== 'none';
    } catch (e) { return false; }
  };
  const label = el => ((el.getAttribute('aria-label') || '') + ' ' + (el.innerText || el.textContent || '')).replace(/\s+/g, ' ').trim().slice(0, 80);
  try {
    document.querySelectorAll('button, [role="button"], div[role="button"]').forEach(el => {
      if (vis(el)) { const l = label(el); if (l) out.push('button: ' + l); }
    });
    document.querySelectorAll('input, textarea, [contenteditable="true"]').forEach(el => {
      if (vis(el)) {
        const l = (el.placeholder || el.getAttribute('aria-label') || el.name || el.type || 'field').toString().replace(/\s+/g, ' ').trim().slice(0, 80);
        out.push('field: ' + l);
      }
    });
  } catch (e) {}
  return out.slice(0, 24);
}`

// meetReadJS runs the bot's own classifier and the control listing in a
// single Eval: one CDP round trip, one timeout, so the live panel never
// pays two queued calls while the join loop holds the page.
func meetReadJS() string {
	return fmt.Sprintf(`() => { const c = (%s)(); const els = (%s)(); return [c[0], c[1], els]; }`, meetClassifyFn, meetElementsListJS)
}

// MeetRead asks the Meet tab what the bot currently sees: the classifier
// stage and the visible controls. The read is bounded (3s): while the
// join loop holds the page in a long Eval the call times out and reports
// OK=false instead of stalling the live page's poll.
func (s *Session) MeetRead() MeetReading {
	meet := s.meetTab()
	if meet == nil {
		return MeetReading{}
	}
	res, err := meet.Timeout(3 * time.Second).Eval(meetReadJS())
	if err != nil {
		return MeetReading{}
	}
	arr := res.Value.Arr()
	if len(arr) < 3 {
		return MeetReading{}
	}
	r := MeetReading{
		Stage: strings.ToLower(arr[0].Str()),
		Info:  strings.TrimSpace(arr[1].Str()),
		OK:    true,
	}
	for _, v := range arr[2].Arr() {
		r.Elements = append(r.Elements, v.Str())
	}
	return r
}

// Owner returns the sanitized owner tag the session was started for (a
// Telegram user id). Empty for sessions started without an owner.
func (s *Session) Owner() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.owner
}

// ActiveForOwner returns the newest running session belonging to owner,
// or nil. The live view uses it so a link only ever shows its own
// user's session.
func (m *Manager) ActiveForOwner(owner string) *Session {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil
	}
	var newest *Session
	var newestCreated time.Time
	for _, s := range m.Active() {
		if s.Owner() != owner {
			continue
		}
		created := s.Snapshot().Created
		if newest == nil || created.After(newestCreated) {
			newest, newestCreated = s, created
		}
	}
	return newest
}
