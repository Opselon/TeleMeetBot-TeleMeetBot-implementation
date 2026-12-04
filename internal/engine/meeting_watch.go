package engine

// Out-of-meeting detection.
//
// Production evidence (session s-9e5ee80e): after the bot was removed from
// the meeting, Meet redirected its tab to the marketing landing page. The
// watch loop then burned ~2 minutes re-presenting into a page with no
// meeting UI (three 45 s present-flow timeouts, full toolbar dumps every
// 10 s) before failing with the misleading "screen share was dropped".
//
// The fix: when the share is missing, check whether the Meet tab is still in
// a meeting at all. A landing/ended page fails the session immediately with
// an honest reason; only an actual meeting page earns re-present attempts.

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// leftMeetingJS reports whether the Meet tab shows an actual meeting.
// Signals of a real meeting: the URL still carries a meeting code. Signals
// of a landing/ended page: marketing markers ("Open the Sign Up page",
// "Sign in to Google") or a bare meet.google.com URL without a code.
const leftMeetingJS = `() => {
  const url = location.href || "";
  const code = url.match(/meet\.google\.com\/([a-z]{3}-[a-z]{4}-[a-z]{3})/i);
  const marketing = /Open the (Sign Up|Continue) page|Sign in to Google/i.test(document.body ? document.body.innerText.slice(0, 4000) : "");
  const landing = /meet\.google\.com\/?(#|\?|$)/.test(url);
  return JSON.stringify({inMeeting: !!code && !landing, marketing: marketing, landing: landing && !code, url: url.slice(0, 120)});
}`

// leftMeetingState is the parsed probe result.
type leftMeetingState struct {
	InMeeting bool   `json:"inMeeting"`
	Marketing bool   `json:"marketing"`
	Landing   bool   `json:"landing"`
	URL       string `json:"url"`
}

// Reason renders the human explanation for the session card and the log.
func (l *leftMeetingState) Reason() string {
	switch {
	case l.Marketing:
		return "the Meet tab is showing a marketing/landing page — the bot is no longer in the meeting (removed, or the meeting ended)"
	case l.Landing:
		return "the Meet tab left the meeting URL — the meeting ended or the bot was removed"
	default:
		return "the Meet tab no longer shows a meeting"
	}
}

// probeLeftMeeting evaluates the detector on the Meet tab. A probe error is
// reported as "unknown" (nil, false) so a transient CDP hiccup cannot kill a
// live session through this path.
func (s *Session) probeLeftMeeting() (*leftMeetingState, bool) {
	meet := s.meetTab()
	if meet == nil {
		return nil, false
	}
	res, err := meet.Timeout(5 * time.Second).Eval(leftMeetingJS)
	if err != nil {
		return nil, false
	}
	body := strings.TrimSpace(res.Value.Str())
	if !strings.HasPrefix(body, "{") {
		return nil, false
	}
	st := &leftMeetingState{}
	if err := json.Unmarshal([]byte(body), st); err != nil {
		return nil, false
	}
	return st, true
}

// ---- "You are the only one here" prompt ---------------------------------
//
// When the bot is the only person in a meeting for a few minutes, Meet shows
// a prompt ("You're the only one here") with two options — leave, or stay.
// If nobody answers within ~2 minutes, Meet removes the bot automatically.
// The bot must NEVER leave a meeting on its own initiative: only the user's
// Telegram stop ends a session. So the watch loop answers the prompt with
// "Stay in call" every time it appears, for the whole session.
//
// Labels (Meet UI, en-US): the dialog text is "You're the only one here"
// (also seen as "You are the only one here"); the stay button reads "Stay
// in", "Stay in call" or "Stay in the call"; the leave button reads "Leave
// now" or "Leave call". The matcher is deliberately asymmetric: it only
// ever clicks a button whose label matches the stay pattern, and it never
// clicks anything matching "leave" — if no stay button is found, it does
// nothing and the prompt is left alone (the next check retries).
//
// A related pre-join dialog ("Are you still there? ... keep waiting to
// join?") is NOT this one: that prompt appears in the lobby before joining
// and is a different flow.

// aloneDialogJS probes the Meet tab for the empty-call prompt. It returns
// JSON: {alone: bool, stayLabel: string}. alone is true only when the
// "only one here" text is visible AND a visible stay button exists.
// stayLabel is the stay button's label, for the log.
const aloneDialogJS = `() => {
  const norm = (s) => (s || "").replace(/\s+/g, " ").trim().toLowerCase();
  const visible = (el) => {
    if (!el) return false;
    const r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) return false;
    const cs = getComputedStyle(el);
    return cs.display !== "none" && cs.visibility !== "hidden" && cs.opacity !== "0";
  };
  const labelOf = (el) => norm(el.getAttribute("aria-label") || el.getAttribute("data-tooltip") || el.innerText || el.textContent);
  const body = document.body ? document.body.innerText : "";
  const alone = /you(?:'re| are) the only one here|only one here/i.test(body);
  if (!alone) return JSON.stringify({alone: false, stayLabel: ""});
  const stayRe = /^(stay in|stay in call|stay in the call|stay)$/;
  let stay = "";
  for (const b of document.querySelectorAll("button, [role='button']")) {
    if (!visible(b)) continue;
    const lab = labelOf(b);
    if (stayRe.test(lab)) { stay = lab; break; }
  }
  return JSON.stringify({alone: stay !== "", stayLabel: stay});
}`

// aloneDialogState is the parsed probe result.
type aloneDialogState struct {
	Alone     bool   `json:"alone"`
	StayLabel string `json:"stayLabel"`
}

// probeAloneDialog evaluates the empty-call detector on the Meet tab. A probe
// error (or a missing tab) reads as "no dialog" (nil, false): a transient
// CDP hiccup must never cost a stay click, and the next check retries.
func (s *Session) probeAloneDialog() (*aloneDialogState, bool) {
	meet := s.meetTab()
	if meet == nil {
		return nil, false
	}
	res, err := meet.Timeout(5 * time.Second).Eval(aloneDialogJS)
	if err != nil {
		return nil, false
	}
	body := strings.TrimSpace(res.Value.Str())
	if !strings.HasPrefix(body, "{") {
		return nil, false
	}
	st := &aloneDialogState{}
	if err := json.Unmarshal([]byte(body), st); err != nil {
		return nil, false
	}
	return st, true
}

// aloneStayClickJS clicks the stay button of the empty-call prompt. It
// re-matches the stay pattern in-page (the same matcher as the detector)
// and clicks the first visible match; it returns the clicked label, or ""
// when no stay button was found. It never clicks a leave button.
const aloneStayClickJS = `() => {
  const norm = (s) => (s || "").replace(/\s+/g, " ").trim().toLowerCase();
  const visible = (el) => {
    if (!el) return false;
    const r = el.getBoundingClientRect();
    if (r.width <= 0 || r.height <= 0) return false;
    const cs = getComputedStyle(el);
    return cs.display !== "none" && cs.visibility !== "hidden" && cs.opacity !== "0";
  };
  const labelOf = (el) => norm(el.getAttribute("aria-label") || el.getAttribute("data-tooltip") || el.innerText || el.textContent);
  const stayRe = /^(stay in|stay in call|stay in the call|stay)$/;
  for (const b of document.querySelectorAll("button, [role='button']")) {
    if (!visible(b)) continue;
    const lab = labelOf(b);
    if (stayRe.test(lab)) { b.click(); return lab; }
  }
  return "";
}`

// clickStayInCall answers the empty-call prompt with "Stay in call". It
// returns (clicked, label): clicked is true only when a stay button was
// actually pressed. A missing tab, a missing dialog, or a probe error all
// return false — the caller retries on the next check.
func (s *Session) clickStayInCall() (bool, string) {
	meet := s.meetTab()
	if meet == nil {
		return false, ""
	}
	res, err := meet.Timeout(8 * time.Second).Eval(aloneStayClickJS)
	if err != nil {
		return false, ""
	}
	label := strings.TrimSpace(res.Value.Str())
	return label != "", label
}

// checkAloneDialog is the watch loop's empty-call answer: when Meet shows
// the "you are the only one here" prompt, click "Stay in call". It runs on
// the watch tick (~2s), so a prompt that comes back is answered again — and
// the steady state. It never fails the session and never leaves.
func (s *Session) checkAloneDialog() {
	st, ok := s.probeAloneDialog()
	if !ok || st == nil || !st.Alone {
		return
	}
	clicked, label := s.clickStayInCall()
	if clicked {
		s.logger().Infof("[PIPELINE:meet] session %s: empty-call prompt answered — stayed in call (%q)", s.ID, label)
		return
	}
	// The detector saw the prompt but the clicker found no stay button
	// (a label variant, or the dialog vanished between probe and click).
	// Log once per appearance so the operator can see it; the next check
	// retries, and the bot never leaves on its own.
	s.logger().Warnf("[PIPELINE:meet] session %s: empty-call prompt visible but no stay button found (label=%q) — staying anyway", s.ID, st.StayLabel)
}

// the tab is demonstrably out of the meeting, continue when in a meeting or
// when the probe cannot tell. Pure function so the table test pins it.
func decideMeetingExit(st *leftMeetingState, probeOK bool) error {
	if !probeOK || st == nil {
		return nil
	}
	if st.InMeeting {
		return nil
	}
	return fmt.Errorf("%s (tab: %s)", st.Reason(), st.URL)
}

// checkMeetingPresence runs the out-of-meeting detector when the share is
// missing. It returns a non-nil error when the session must fail fast (the
// tab is demonstrably out of the meeting) — this replaces up to three blind
// re-present rounds and their 45 s timeouts. A nil error means "keep the
// normal recovery path": either the meeting is still there or the probe
// could not tell.
func (s *Session) checkMeetingPresence() error {
	st, ok := s.probeLeftMeeting()
	if err := decideMeetingExit(st, ok); err != nil {
		s.setDetail("left the meeting")
		return err
	}
	return nil
}
