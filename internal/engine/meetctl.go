package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// meetClassifyFn is the page script classifying where the bot is. It must stay
// in function form (no IIFE wrap) for rod's Eval, and it returns [stage,
// detail] — stages: meeting, lobby, blocked, prejoin, signin-dialog, botcheck,
// login, unknown. For "blocked" the detail is the page's own (lowercased)
// excerpt so the Go side can tell terminal blocks from host-gated waits.
//
// Stage classification is body-text based (see references/meet-guest-flow.md);
// the in-meeting stage additionally takes ground truth from the publisher hook
// (meetPeerHookJS): Meet only opens RTCPeerConnections for media transport
// once the bot is inside the call — the prejoin screen and the lobby never
// create one. That signal survives Meet redesigns and localized UI where the
// English aria-label heuristics do not.
const meetClassifyFn = `() => {
  // Media-transport ground truth: Meet's PREJOIN screen creates
  // capability-check RTCPeerConnections, so bare connections prove nothing
  // (the bot once claimed "Admitted" from the prejoin screen because of
  // them). Only a connected connection whose senders carry live tracks is
  // the actual media transport — that exists only inside the call.
  let transport = false;
  try {
    const pcs = window.__tmPCs || [];
    for (const pc of pcs) {
      try {
        if (pc.connectionState !== "connected") continue;
        const senders = (pc.getSenders ? pc.getSenders() : []) || [];
        if (senders.some(s => s.track && s.track.readyState === "live")) { transport = true; break; }
      } catch (e) {}
    }
  } catch (e) {}
  const vis = sel => {
    try {
      const els = document.querySelectorAll(sel);
      for (const el of els) {
        const r = el.getBoundingClientRect();
        if (r.width >= 2 && r.height >= 2) {
          const cs = getComputedStyle(el);
          if (cs.visibility !== "hidden" && cs.display !== "none") return true;
        }
      }
      return false;
    } catch (e) { return false; }
  };
  // A visible button whose label is exactly "Continue as guest" — the
  // guest entry point of Google's sign-in dialog. Shared by the classifier
  // (signin-dialog stage) and the click helper on the Go side.
  const hasGuestButton = () => {
    try {
      for (const el of document.querySelectorAll('button, [role=button], div[role=button]')) {
        const t = ((el.getAttribute('aria-label') || "") + " " + (el.innerText || el.textContent || "")).replace(/\s+/g, " ").trim().toLowerCase();
        if (t === "continue as guest" || t.startsWith("continue as guest")) {
          const r = el.getBoundingClientRect();
          if (r.width >= 2 && r.height >= 2) return true;
        }
      }
    } catch (e) {}
    return false;
  };

  // In-meeting controls that only exist once the call is active. Checked
  // before the body-text walk (innerText forces a full layout pass) because
  // the transport signal answers without it.
  const controls = vis('[aria-label*="Leave call" i]') ||
                   vis('[aria-label*="Leave meeting" i]') ||
                   vis('[data-tooltip*="Leave call" i]') ||
                   vis('[aria-label*="Present" i]') ||
                   vis('[data-tooltip*="Present" i]') ||
                   vis('[aria-label*="Share screen" i]') ||
                   vis('[aria-label*="Share your screen" i]') ||
                   vis('[aria-label*="Stop presenting" i]') ||
                   vis('[data-tooltip*="Stop presenting" i]') ||
                   vis('[aria-label*="Stop sharing" i]') ||
                   vis('[data-tooltip*="Stop sharing" i]') ||
                   vis('[aria-label*="Raise hand" i]') ||
                   vis('[aria-label*="People" i]') ||
                   vis('[aria-label*="Chat with everyone" i]') ||
                   vis('[aria-label*="Meeting details" i]');
  if (controls || transport) {
    return ["meeting", transport ? "meeting media transport active" : "meeting controls visible"];
  }

  const body = (((document.body || {}).innerText) || "").toLowerCase();
  const snippet = (re) => {
    const m = body.match(re);
    return m ? String(m[0]).slice(0, 120) : "";
  };
  const excerpt = body.replace(/\s+/g, " ").trim().slice(0, 240);

  if (/you are presenting|you're presenting|stop presenting|you are sharing|you're sharing|stop sharing/.test(body)) {
    return ["meeting", "presentation indicators visible"];
  }
  // Google's sign-in dialog ("To join this meeting, sign in to the email
  // account where you received the invite", with "Continue as guest" /
  // "Sign in with Google") — served to signed-out guests BEFORE the prejoin
  // screen, and sometimes as a modal OVER it. It is checked BEFORE prejoin:
  // the prejoin screen is visible behind the modal, so the prejoin branch
  // would match first and the bot would fill the name and click Join now
  // behind the modal — Google ignores that click because no guest identity
  // was ever established, and serves the blocked page instead (session
  // s-6b7d9068, 2026-12-03: one "blocked" classification, then 19
  // re-entry reloads of a gate that could never lift). A visible
  // "Continue as guest" button is the decisive signal; the invite sentence
  // is the fallback for builds that render the button where
  // querySelectorAll cannot see it. This stage is distinct from "login"
  // below: the login stage is the bounced home screen ("Sign in"), while
  // this dialog is served ON the meeting link and must be answered, not
  // re-entered around.
  if (hasGuestButton() || /continue as guest|sign in to the email account where you received the invite|to join this meeting, sign in/.test(body)) {
    return ["signin-dialog", "google sign-in dialog: continue as guest"];
  }
  // Prejoin is checked BEFORE the lobby and BEFORE botcheck: the prejoin
  // screen itself carries lobby-like helper text ("You'll be able to join
  // when the host lets you in"), so checking the lobby first misreads the
  // prejoin as the lobby — and the bot then waits forever for an admission
  // nobody can give, because no knock was ever sent (session s-9eceaf4e,
  // 2026-11-24: blocked, then straight to "lobby" with no prejoin
  // observation and no click at all). A visible join button is what makes
  // a page the prejoin screen; the real lobby has no join button left to
  // click, so this order cannot misread a real lobby as prejoin.
  //
  // The same ordering applies to botcheck: the prejoin screen's footer
  // carries the bot-verification disclaimer ("System info will be sent to
  // confirm you're not a bot"), so checking botcheck first misreads the
  // prejoin as the interstitial (session s-842f4f8b, 2026-11-24: the check
  // HAD resolved — the live tab showed "This call is open to anyone" with
  // a "Join now" button — but the bot kept waiting in botcheck, never
  // reached the prejoin case, never filled the guest name, and the Join
  // now button stayed disabled on the empty name field).
  //
  // The prejoin signals are deliberately redundant: body text ("Join now",
  // "Ask to join", "This call is open to anyone" — the live s-842f4f8b
  // screen) and a visible name input. Shadow-DOM controls are a known gap:
  // querySelectorAll cannot see into a closed shadow root, so a Meet build
  // that renders prejoin entirely inside shadow DOM classifies as unknown,
  // not prejoin.
  if (/join now|ask to join|ready to join|this call is open to anyone|open to anyone/.test(body) || vis('input[placeholder*="name" i]') || vis('input[aria-label*="name" i]')) {
    return ["prejoin", "prejoin screen"];
  }
  // Google's bot-verification interstitial ("Getting ready... System info
  // will be sent to confirm you're not a bot"), shown to datacenter
  // headless browsers before the prejoin screen. It carries lobby-like
  // text ("You'll be able to join") AND a "Sign in" button, so without
  // this branch it misreads as the lobby (session s-83495cdb, 2026-11-24:
  // the live tab's DOM proved it) and the bot waits for an admission
  // nobody can give. Checked after prejoin (see above) but before blocked
  // and lobby; the phrases are unique to the interstitial's body, while
  // "getting ready" alone is too generic to trust. The wording varies
  // between Meet builds ("verifying your browser", "are you a robot"),
  // so the set is deliberately broad — but every phrase still names the
  // verification itself, never a bare "you'll be able to join".
  if (/confirm you're not a bot|system info will be sent|verifying your browser|checking your browser|browser verification|are you a robot|not a robot|verify you'?re (not )?a robot|verify you are (not )?a robot|human verification|confirm you are (not )?a robot/.test(body)) {
    return ["botcheck", "google is verifying the browser"];
  }
  // Blocked is checked before the lobby: the host-gated page ("You can't
  // join this video call — no one can join a meeting unless invited or
  // admitted by the host", live probe 2026-12-03) is a waitable block with
  // its own re-entry cadence, and it must never be read as a knock lobby —
  // no knock was ever sent, so no admission can arrive.
  if (/meeting is full|you can.t join this (video )?call|this meeting has ended|the call has ended|invalid meeting|check your meeting code|no one can join|ask the host|needs permission/.test(body)) {
    return ["blocked", excerpt];
  }
  // The lobby regex deliberately does NOT match "you'll be able to join":
  // botcheck pages carry that phrase too, and a botcheck variant whose
  // verification wording is not in the list above would otherwise land
  // here as a phantom lobby. What is left is the genuine knock lobby:
  // the bot already asked, and the host must let it in. The guard below
  // is belt-and-braces for the same confusion — any verification wording
  // at all keeps the page out of the lobby.
  if (!/not a bot|robot|human verification|verifying your browser|checking your browser|browser verification/.test(body) &&
      /waiting for (the )?host|you.ll join when someone lets you in|someone will let you in|waiting to be admitted|asking to join|asking to be let in/.test(body)) {
    return ["lobby", "in the lobby, host must admit"];
  }
  if (/sign in|use a personal account|join with a google account/.test(body)) {
    return ["login", snippet(/sign in|use a personal account|join with a google account/)];
  }
  return ["unknown", excerpt.slice(0, 80)];
}`

// meetStageJS returns the one-shot classifier for rod's Eval.
func meetStageJS() string {
	return meetClassifyFn
}

// awaitMeetStageJS wraps the classifier in an in-page waiter: the classifier
// runs on a timer INSIDE the page and the promise resolves as soon as any
// decisive stage appears (rod's Eval awaits promises), so a slow SPA
// transition is noticed within one tick without paying a CDP round trip per
// poll. The numbers are baked in rather than passed as Eval args so the shape
// stays a plain zero-argument function.
func awaitMeetStageJS(maxWait, tick time.Duration) string {
	return fmt.Sprintf(`() => new Promise((resolve) => {
  const classify = %s;
  let timer = null;
  let done = false;
  const finish = (r) => {
    if (done) return;
    done = true;
    if (timer) clearInterval(timer);
    resolve(r);
  };
  timer = setInterval(() => {
    if (done) return;
    let r;
    try { r = classify(); } catch (e) { return; }
    if (r && r[0] && r[0] !== "unknown") finish(r);
  }, %d);
  setTimeout(() => finish(["unknown", ""]), %d);
})`, meetClassifyFn, tick.Milliseconds(), maxWait.Milliseconds())
}

// verifyInMeetingJS is the participant-grade self-check behind the "meeting"
// verdict: an ADMITTED participant has the call toolbar (leave/present/people
// controls only exist inside the call) and the publisher's media transport
// (a connected RTCPeerConnection carrying live tracks). Neither bare
// RTCPeerConnections — Meet's prejoin screen creates capability-check ones —
// nor any single DOM probe count as proof on their own.
const verifyInMeetingJS = `() => {
  const vis = sel => {
    try {
      const els = document.querySelectorAll(sel);
      for (const el of els) {
        const r = el.getBoundingClientRect();
        if (r.width >= 2 && r.height >= 2) {
          const cs = getComputedStyle(el);
          if (cs.visibility !== "hidden" && cs.display !== "none") return true;
        }
      }
      return false;
    } catch (e) { return false; }
  };
  const toolbar = vis('[aria-label*="Leave call" i]') ||
                  vis('[aria-label*="Leave meeting" i]') ||
                  vis('[data-tooltip*="Leave call" i]') ||
                  vis('[aria-label*="Present" i]') ||
                  vis('[data-tooltip*="Present" i]') ||
                  vis('[aria-label*="People" i]') ||
                  vis('[aria-label*="Meeting details" i]');
  let transport = false;
  try {
    const pcs = window.__tmPCs || [];
    for (const pc of pcs) {
      try {
        if (pc.connectionState !== "connected") continue;
        const senders = (pc.getSenders ? pc.getSenders() : []) || [];
        if (senders.some(s => s.track && s.track.readyState === "live")) { transport = true; break; }
      } catch (e) {}
    }
  } catch (e) {}
  return JSON.stringify({toolbar: !!toolbar, transport: transport});
}`

// verifyInMeeting confirms — independently of the stage classifier — that the
// bot is REALLY inside the call. The join flow learned the hard way (live
// probe against a real meeting, 2026-11-10): Meet's prejoin screen creates
// capability-check RTCPeerConnections, so "connections exist" once made the
// bot claim "Admitted to meeting" while it was still on the prejoin screen
// and no participant ever saw it. This probe is the self-check: the verdict
// names which participant-grade signal(s) agreed, and "no participant-grade
// signal" means the claim is not confirmed.
func (s *Session) verifyInMeeting() (bool, string) {
	return s.verifyInMeetingOn(s.meetTab())
}

// verifyInMeetingOn is verifyInMeeting against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) verifyInMeetingOn(meet *rod.Page) (bool, string) {
	if meet == nil {
		return false, "no meet tab"
	}
	res, err := meet.Timeout(5 * time.Second).Eval(verifyInMeetingJS)
	if err != nil {
		return false, err.Error()
	}
	body := strings.TrimSpace(res.Value.Str())
	if !strings.HasPrefix(body, "{") {
		return false, "unexpected probe result"
	}
	var st struct {
		Toolbar   bool `json:"toolbar"`
		Transport bool `json:"transport"`
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		return false, err.Error()
	}
	switch {
	case st.Toolbar && st.Transport:
		return true, "toolbar and media transport both confirmed"
	case st.Toolbar:
		return true, "call toolbar confirmed"
	case st.Transport:
		return true, "media transport confirmed"
	default:
		return false, "no participant-grade signal"
	}
}

// blockedFatalPhrase reports the terminal-rejection phrase hidden in a
// "blocked" stage detail, or "" when the block is host-gated and worth waiting
// out: Google withholds host-restricted meetings ("no one can join a meeting
// unless invited or admitted by the host") until the first host joins — after
// that the same link goes to the normal prejoin/lobby flow.
func blockedFatalPhrase(detail string) string {
	d := strings.ToLower(detail)
	for _, phrase := range []string{
		"meeting is full",
		"this meeting has ended",
		"the call has ended",
		"invalid meeting",
		"check your meeting code",
	} {
		if strings.Contains(d, phrase) {
			return phrase
		}
	}
	return ""
}

// blockedEntryKind tells a "blocked" excerpt's three apart — the join loop
// must not report them as one undifferentiated "host gate":
//   - "host-not-started": Google's own wording says the meeting hasn't
//     started / the host hasn't joined. Only this kind may be reported as
//     "waiting for the host to start it".
//   - "guest-refused": Google demands a sign-in or a permission the guest
//     flow cannot supply. Waiting for the host cannot clear this; the join
//     fails fast with the honest reason.
//   - "host-gated": the classic "no one can join a meeting unless invited
//     or admitted by the host" page. It clears once the host is in the call
//     (session s-1013c696 waited it out), so the loop waits — but the card
//     quotes Google's refusal instead of asserting the meeting "is not open
//     yet", which Google never said.
func blockedEntryKind(detail string) string {
	d := strings.ToLower(detail)
	for _, phrase := range []string{
		"hasn't started",
		"has not started",
		"not started yet",
		"meeting hasn't started",
		"waiting for the host to start",
		"host hasn't joined",
		"host has not joined",
		"waiting for the host to join",
	} {
		if strings.Contains(d, phrase) {
			return "host-not-started"
		}
	}
	for _, phrase := range []string{
		"sign in",
		"signed in",
		"sign-in",
		"permission",
		"not invited",
		"you're not invited",
		"you are not invited",
		"need an invitation",
		"needs an invitation",
	} {
		if strings.Contains(d, phrase) {
			return "guest-refused"
		}
	}
	return "host-gated"
}

// meetSignInGate reports whether the Meet tab is showing a sign-in demand
// on the meeting itself: the tab was redirected to Google's sign-in, or it
// is still on a meeting page (any non-root path — a meeting-code URL or a
// lookup URL, both entry points of the meeting). A bounce to Meet's home
// screen (root path, "/") is NOT a gate — Meet bounces an unstarted meeting
// back home after ~60s, and the home screen says "Sign in", but the meeting
// may start minutes later, so the guest flow must re-enter instead of
// failing. The check is deliberately path-based, not code-shaped: a lookup
// URL's id can itself look like a meeting code, so matching the code shape
// would misread the bounce as a gate. When the tab cannot be read, the
// answer is "not a gate": when in doubt the bot keeps trying as a guest
// rather than declaring a Google account required.
func (s *Session) meetSignInGate() bool {
	return s.meetSignInGateOn(s.meetTab())
}

// meetSignInGateOn is meetSignInGate against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) meetSignInGateOn(meet *rod.Page) bool {
	if meet == nil {
		return false
	}
	res, err := meet.Timeout(5 * time.Second).Eval(`() => location.href`)
	if err != nil {
		return false
	}
	u, err := url.Parse(strings.ToLower(res.Value.Str()))
	if err != nil {
		return false
	}
	if strings.Contains(u.Host, "accounts.google.com") {
		return true
	}
	return strings.Trim(u.Path, "/") != ""
}

// meetStage inspects the Meet page and classifies where the bot is.
// Stages: meeting, lobby, prejoin, blocked, login, unknown.
func (s *Session) meetStage() (string, string) {
	return s.meetStageOn(s.meetTab())
}

// meetStageOn is meetStage against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) meetStageOn(meet *rod.Page) (string, string) {
	if meet == nil {
		return "unknown", "no page"
	}
	res, err := meet.Timeout(5 * time.Second).Eval(meetStageJS())
	if err != nil {
		return "unknown", err.Error()
	}
	arr := res.Value.Arr()
	if len(arr) < 2 {
		return "unknown", ""
	}
	return strings.ToLower(arr[0].Str()), strings.TrimSpace(arr[1].Str())
}

// meetStageWait is meetStage's event-driven twin: the classifier runs on a
// timer inside the page and the call resolves as soon as any decisive stage
// appears, or after maxWait with ("unknown", "") — so a slow SPA transition is
// noticed within one in-page tick (joinPollTick) instead of paying a CDP round
// trip per poll. A probe error degrades to ("unknown", ...) exactly like
// meetStage: a destroyed execution context (Meet navigating mid-wait) is just
// an observation that the page moved on.
func (s *Session) meetStageWait(maxWait time.Duration) (string, string) {
	return s.meetStageWaitOn(s.meetTab(), maxWait)
}

// meetStageWaitOn is meetStageWait against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) meetStageWaitOn(meet *rod.Page, maxWait time.Duration) (string, string) {
	if meet == nil {
		return "unknown", "no page"
	}
	res, err := meet.Timeout(maxWait + 5*time.Second).Eval(awaitMeetStageJS(maxWait, joinPollTick))
	if err != nil {
		return "unknown", err.Error()
	}
	arr := res.Value.Arr()
	if len(arr) < 2 {
		return "unknown", ""
	}
	return strings.ToLower(arr[0].Str()), strings.TrimSpace(arr[1].Str())
}

// fillGuestName types the configured guest name into the prejoin name field.
// It returns true only when the name field holds the name afterwards
// (read-back verified). See fillGuestNameDetailed for the field-presence
// distinction the join loop needs: a page with no name field at all is not
// a fill failure, and must not block the Join click.
func (s *Session) fillGuestName() bool {
	filled, _ := s.fillGuestNameDetailed()
	return filled
}

// fillGuestNameDetailed is fillGuestName with the presence bit: (filled,
// nameFieldPresent). The name field is matched ONLY by a "name" marker —
// placeholder, aria-label, or an associated <label> — never by "any empty
// input": the old matcher filled the first empty input it found, so a
// code/link box placed before the name field swallowed the name, the real
// name field stayed empty, and the Join button stayed disabled while the
// loop spun in prejoin forever. A fill that does not read back as the name
// is a failure, not a "filled" — Meet only enables Join once the field
// actually holds a name.
func (s *Session) fillGuestNameDetailed() (filled bool, nameFieldPresent bool) {
	return s.fillGuestNameDetailedOn(s.meetTab())
}

// fillGuestNameDetailedOn is fillGuestNameDetailed against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) fillGuestNameDetailedOn(meet *rod.Page) (filled bool, nameFieldPresent bool) {
	if meet == nil {
		s.log.Debugf("[PIPELINE:meet] session %s: fillGuestName skipped: meetTab is nil", s.ID)
		return false, false
	}
	nameToUse := s.mgr.meetCfg.GuestName
	if s.guestNameOverride != "" {
		nameToUse = s.guestNameOverride
	}
	name, _ := json.Marshal(nameToUse)
	js := fmt.Sprintf(`() => {
  const NAME = %s;
  if (!NAME) return "no_name";
  const labelText = (el) => {
    let t = "";
    try {
      const labs = el.labels ? Array.from(el.labels) : [];
      for (const lb of labs) t += " " + ((lb.innerText || lb.textContent) || "");
      const id = el.getAttribute('id');
      if (id) {
        const lb = document.querySelector('label[for="' + CSS.escape(id) + '"]');
        if (lb) t += " " + ((lb.innerText || lb.textContent) || "");
      }
    } catch (e) {}
    return t.toLowerCase();
  };
  for (const el of document.querySelectorAll('input')) {
    const r = el.getBoundingClientRect();
    if (r.width < 5 || r.height < 5) continue;
    const ph = ((el.getAttribute('placeholder') || "") + " " + (el.getAttribute('aria-label') || "")).toLowerCase();
    if (!(ph.includes("name") || labelText(el).includes("name"))) continue;
    if (el.value === NAME) return "already_set";
    el.focus();
    const setter = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, 'value')?.set;
    if (setter) {
      setter.call(el, NAME);
    } else {
      el.value = NAME;
    }
    el.dispatchEvent(new Event('input', {bubbles: true}));
    el.dispatchEvent(new Event('change', {bubbles: true}));
    el.blur();
    if (el.value === NAME) return "filled";
    return "readback_mismatch";
  }
  return "not_found";
}`, name)
	res, err := meet.Timeout(4 * time.Second).Eval(js)
	if err != nil {
		s.log.Warnf("[PIPELINE:meet] session %s: fillGuestName eval error: %v", s.ID, err)
		return false, false
	}
	status := res.Value.Str()
	switch status {
	case "filled", "already_set":
		s.log.Infof("[PIPELINE:meet] session %s: fillGuestName status=%s name=%q", s.ID, status, nameToUse)
		return true, true
	case "readback_mismatch":
		s.log.Warnf("[PIPELINE:meet] session %s: fillGuestName status=readback_mismatch name=%q — the name field did not keep the name, not clicking Join", s.ID, nameToUse)
		return false, true
	case "not_found":
		s.log.Debugf("[PIPELINE:meet] session %s: fillGuestName status=not_found name=%q", s.ID, nameToUse)
		return false, false
	default:
		s.log.Debugf("[PIPELINE:meet] session %s: fillGuestName status=%s name=%q", s.ID, status, nameToUse)
		return false, false
	}
}

// clickJoin clicks "Join now" / "Ask to join" on the prejoin screen.
func (s *Session) clickJoin() (bool, string) {
	return s.clickJoinOn(s.meetTab())
}

// clickJoinOn is clickJoin against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) clickJoinOn(meet *rod.Page) (bool, string) {
	if meet == nil {
		s.log.Debugf("[PIPELINE:meet] session %s: clickJoin skipped: meetTab is nil", s.ID)
		return false, ""
	}
	res, err := meet.Timeout(4 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim().toLowerCase();
  const els = Array.from(document.querySelectorAll('button, [role=button], div[role=button]'));
  let best = null, bestScore = 0;
  for (const el of els) {
    if (el.disabled || el.getAttribute('aria-disabled') === 'true') continue;
    const t = norm((el.getAttribute('aria-label') || "") + " " + (el.innerText || el.textContent || ""));
    let score = 0;
    if (t === "join now" || t === "ask to join") score = 3;
    else if (t.startsWith("join now")) score = 2;
    else if (t.includes("ask to join")) score = 2;
    if (score > bestScore) { best = el; bestScore = score; }
  }
  if (!best) return "";
  const r = best.getBoundingClientRect();
  if (r.width < 2 || r.height < 2) return "";
  try { best.scrollIntoView({block: 'center'}); } catch (e) {}
  best.click();
  return norm((best.innerText || best.textContent || "")).slice(0, 40);
}`)
	if err != nil {
		s.log.Warnf("[PIPELINE:meet] session %s: clickJoin eval error: %v", s.ID, err)
		return false, ""
	}
	label := strings.TrimSpace(res.Value.Str())
	if label != "" {
		s.log.Infof("[PIPELINE:meet] session %s: clickJoin clicked %q", s.ID, label)
	} else {
		s.log.Debugf("[PIPELINE:meet] session %s: clickJoin found no active join button", s.ID)
	}
	return label != "", label
}

// clickGotIt dismisses the sign-in nudge on Google's bot-verification
// interstitial ("Got it"). It returns false when no such button is visible
// — the nudge is already gone — so calling it on every botcheck observation
// is harmless.
func (s *Session) clickGotIt() bool {
	return s.clickGotItOn(s.meetTab())
}

// clickGotItOn is clickGotIt against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) clickGotItOn(meet *rod.Page) bool {
	if meet == nil {
		return false
	}
	// Google ignores dialog clicks made on a backgrounded tab (proven
	// live 2026-12-23, session s-0f7b8964: the media tab was foreground
	// and every "Continue as guest" click was swallowed). Bring the Meet
	// tab to the front before clicking, like the prejoin entry does.
	s.activateMeetTabOn(meet)
	res, err := meet.Timeout(4 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim().toLowerCase();
  const els = Array.from(document.querySelectorAll('button, [role=button], div[role=button]'));
  for (const el of els) {
    if (el.disabled || el.getAttribute('aria-disabled') === 'true') continue;
    const label = norm(el.getAttribute('aria-label') || "");
    const text = norm(el.innerText || el.textContent || "");
    if (label !== "got it" && text !== "got it") continue;
    const r = el.getBoundingClientRect();
    if (r.width < 2 || r.height < 2) continue;
    try { el.scrollIntoView({block: 'center'}); } catch (e) {}
    el.click();
    return "got it";
  }
  return "";
}`)
	if err != nil {
		s.log.Warnf("[PIPELINE:meet] session %s: clickGotIt eval error: %v", s.ID, err)
		return false
	}
	if clicked := strings.TrimSpace(res.Value.Str()) != ""; clicked {
		s.log.Infof("[PIPELINE:meet] session %s: clickGotIt clicked \"Got it\"", s.ID)
		return true
	}
	return false
}

// clickContinueAsGuest clicks "Continue as guest" on Google's sign-in
// dialog (see the signin-dialog stage in meetClassifyFn). It returns false
// when no such button is visible — the dialog may still be rendering, or
// the classifier matched its body text while the button lives where
// querySelectorAll cannot see it — so the caller retries on a bounded
// budget and then fails fast instead of clicking Join behind the dialog.
// Never fill the guest name or click Join while the dialog is present:
// Google ignores a Join click made before guest identity is established.
func (s *Session) clickContinueAsGuest() bool {
	return s.clickContinueAsGuestOn(s.meetTab())
}

// clickContinueAsGuestOn is clickContinueAsGuest against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) clickContinueAsGuestOn(meet *rod.Page) bool {
	if meet == nil {
		return false
	}
	// Google ignores dialog clicks made on a backgrounded tab (proven
	// live 2026-12-23, session s-0f7b8964: the media tab was foreground,
	// the Meet tab backgrounded, and all 3 "Continue as guest" clicks
	// had no effect; the same click dismissed the dialog the moment the
	// Meet tab was brought to the front). Activate before clicking,
	// like the prejoin and botcheck entries already do.
	s.activateMeetTabOn(meet)
	res, err := meet.Timeout(4 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim().toLowerCase();
  const els = Array.from(document.querySelectorAll('button, [role=button], div[role=button]'));
  for (const el of els) {
    if (el.disabled || el.getAttribute('aria-disabled') === 'true') continue;
    const label = norm(el.getAttribute('aria-label') || "");
    const text = norm(el.innerText || el.textContent || "");
    if (label !== "continue as guest" && text !== "continue as guest" &&
        !label.startsWith("continue as guest") && !text.startsWith("continue as guest")) continue;
    const r = el.getBoundingClientRect();
    if (r.width < 2 || r.height < 2) continue;
    try { el.scrollIntoView({block: 'center'}); } catch (e) {}
    el.click();
    return "continue as guest";
  }
  return "";
}`)
	if err != nil {
		s.log.Warnf("[PIPELINE:meet] session %s: clickContinueAsGuest eval error: %v", s.ID, err)
		return false
	}
	if clicked := strings.TrimSpace(res.Value.Str()) != ""; clicked {
		s.log.Infof("[PIPELINE:meet] session %s: clickContinueAsGuest clicked \"Continue as guest\"", s.ID)
		return true
	}
	return false
}

// joinNowEnabled reports whether the prejoin screen currently offers a
// clickable Join button: (present, enabled). A Join button that exists but
// stays disabled after the name fill means Google has not enabled entry —
// clicking it is impossible (clickJoin skips disabled buttons) and the loop
// must say so instead of spinning silently.
func (s *Session) joinNowEnabled() (present bool, enabled bool) {
	return s.joinNowEnabledOn(s.meetTab())
}

// joinNowEnabledOn is joinNowEnabled against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) joinNowEnabledOn(meet *rod.Page) (present bool, enabled bool) {
	if meet == nil {
		return false, false
	}
	res, err := meet.Timeout(4 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim().toLowerCase();
  const els = Array.from(document.querySelectorAll('button, [role=button], div[role=button]'));
  for (const el of els) {
    const t = norm((el.getAttribute('aria-label') || "") + " " + (el.innerText || el.textContent || ""));
    if (t !== "join now" && t !== "ask to join" && !t.startsWith("join now") && !t.includes("ask to join")) continue;
    const r = el.getBoundingClientRect();
    if (r.width < 2 || r.height < 2) continue;
    const dis = el.disabled || el.getAttribute('aria-disabled') === 'true';
    return JSON.stringify({present: true, enabled: !dis});
  }
  return JSON.stringify({present: false, enabled: false});
}`)
	if err != nil {
		return false, false
	}
	var st struct {
		Present bool `json:"present"`
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Value.Str())), &st); err != nil {
		return false, false
	}
	return st.Present, st.Enabled
}

// mutePrejoinDevices turns off camera and microphone on the prejoin screen,
// ensuring the bot does not join Google Meet with an active green fake-camera.
func (s *Session) mutePrejoinDevices() {
	s.mutePrejoinDevicesOn(s.meetTab())
}

// mutePrejoinDevicesOn is mutePrejoinDevices against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) mutePrejoinDevicesOn(meet *rod.Page) {
	if meet == nil {
		return
	}
	res, err := meet.Timeout(4 * time.Second).Eval(`() => {
  const norm = x => (x || "").toLowerCase().trim();
  const btns = Array.from(document.querySelectorAll('button, [role=button], div[role=button]'));
  let camOff = false;
  let micOff = false;
  for (const b of btns) {
    const label = norm((b.getAttribute('aria-label') || "") + " " + (b.getAttribute('data-tooltip') || ""));
    if (!camOff && (label.includes("turn off camera") || label.includes("turn off video"))) {
      try { b.click(); camOff = true; } catch (e) {}
    }
    if (!micOff && (label.includes("turn off microphone") || label.includes("turn off mic"))) {
      try { b.click(); micOff = true; } catch (e) {}
    }
  }
  // Keyboard shortcut fallback: Ctrl+E (camera), Ctrl+D (mic)
  if (!camOff) {
    window.dispatchEvent(new KeyboardEvent('keydown', {key: 'e', code: 'KeyE', keyCode: 69, which: 69, ctrlKey: true, bubbles: true}));
    window.dispatchEvent(new KeyboardEvent('keyup', {key: 'e', code: 'KeyE', keyCode: 69, which: 69, ctrlKey: true, bubbles: true}));
  }
  return JSON.stringify({cam: camOff, mic: micOff});
}`)
	if err != nil {
		s.log.Debugf("session %s: mute prejoin devices: %v", s.ID, err)
	} else {
		s.log.Infof("session %s: muted prejoin devices: %s", s.ID, res.Value.Str())
	}
}

// turnOffMeetingCamera turns off the camera inside the meeting call.
func (s *Session) turnOffMeetingCamera() {
	s.turnOffMeetingCameraOn(s.meetTab())
}

// turnOffMeetingCameraOn is turnOffMeetingCamera against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) turnOffMeetingCameraOn(meet *rod.Page) {
	if meet == nil {
		return
	}
	_, _ = meet.Timeout(3 * time.Second).Eval(`() => {
  const norm = x => (x || "").toLowerCase().trim();
  const btns = Array.from(document.querySelectorAll('button, [role=button]'));
  for (const b of btns) {
    const label = norm((b.getAttribute('aria-label') || "") + " " + (b.getAttribute('data-tooltip') || ""));
    if (label.includes("turn off camera") || label.includes("turn off video")) {
      try { b.click(); return true; } catch (e) {}
    }
  }
  return false;
}`)
}

// clickPresentButton opens Meet's "Present now" menu.
func (s *Session) clickPresentButton() (bool, string) {
	meet := s.meetTab()
	if meet == nil {
		return false, ""
	}
	res, err := meet.Timeout(8 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim().toLowerCase();

  // Dismiss any modal dialog or popup that may be blocking the toolbar,
  // including Meet's transcription/Gemini consent ("Join now"/"Leave").
  try {
    const dialogClose = document.querySelector('[role="dialog"] button[aria-label*="close" i], [role="dialog"] button[aria-label*="cancel" i], div[aria-modal="true"] button[aria-label*="close" i]');
    if (dialogClose) dialogClose.click();
    const dialogJoin = Array.from(document.querySelectorAll('[role="dialog"] button, div[aria-modal="true"] button')).find(b => /join now/i.test((b.innerText||b.textContent||'').trim()) && !/leave/i.test((b.innerText||b.textContent||'').trim()));
    if (dialogJoin && dialogJoin.getBoundingClientRect().width >= 1 && dialogJoin.getBoundingClientRect().height >= 1) dialogJoin.click();
  } catch (e) {}

  // Wake up auto-hiding toolbar by moving pointer to the bottom toolbar area
  try {
    const evt = new MouseEvent('mousemove', {
      view: window,
      bubbles: true,
      cancelable: true,
      clientX: window.innerWidth / 2,
      clientY: window.innerHeight - 30
    });
    document.dispatchEvent(evt);
  } catch (e) {}

  // 1. Check if a popup menu is already open and contains a visible present/share menu item:
  const menuItems = Array.from(document.querySelectorAll('[role="menuitem"], [role="menu"] [role="button"], [role="menu"] li, [role="listbox"] [role="option"], [role="menu"] li > div, [role="menu"] span'));
  for (const item of menuItems) {
    const r = item.getBoundingClientRect();
    if (r.width < 1 || r.height < 1) continue;

    const itemAria = norm(item.getAttribute('aria-label') || "");
    const itemTooltip = norm(item.getAttribute('data-tooltip') || "");
    const itemText = norm(item.innerText || item.textContent || "");
    if (itemAria.includes("stop") || itemTooltip.includes("stop") || itemText.includes("stop")) continue;
    // A live presentation indicator ("x is presenting") is a label, not a
    // share control: clicking it never starts our own share.
    if (itemAria.includes("is presenting") || itemText.includes("is presenting") || itemTooltip.includes("is presenting") ||
        itemAria.includes("is sharing") || itemText.includes("is sharing") ||
        itemAria.includes("is starting") || itemText.includes("is starting")) continue;
    if (itemAria.includes("present") || itemAria.includes("share screen") || itemAria.includes("share your screen") ||
        itemTooltip.includes("present") || itemTooltip.includes("share screen") ||
        itemText.includes("present") || itemText.includes("share screen") || itemText.includes("share your screen") ||
        itemText === "share" || itemAria === "share") {
      try { item.scrollIntoView({block: 'center'}); } catch (e) {}
      item.click();
      return (itemAria || itemText || "present menuitem").slice(0, 40);
    }
  }

  // 1b. Material-Web popup surfaces: Google Meet builds its menus in a
  // [md-menu] / [popover=auto] overlay whose items may not carry role=menuitem.
  const popItems = Array.from(document.querySelectorAll('[popover][open], md-menu[surface-open], [data-open="true"], [class*="popup"], [class*="popupBackground"], [class*="menuSurface"], [class*="overlay-menu"]'));
  for (const pop of popItems) {
    const pr = pop.getBoundingClientRect();
    if (pr.width < 10 || pr.height < 10) continue;
    const cand = pop.matches('button, [role=button], li, div[tabindex], span[role]') ? [pop] : Array.from(pop.querySelectorAll('button, [role=button], li, div[tabindex], span[role]'));
    for (const item of cand) {
      const ir = item.getBoundingClientRect();
      if (ir.width < 1 || ir.height < 1) continue;
      const itemAria = norm(item.getAttribute('aria-label') || "");
      const itemTooltip = norm(item.getAttribute('data-tooltip') || "");
      const itemText = norm(item.innerText || item.textContent || "");
      if (itemAria.includes("stop") || itemTooltip.includes("stop") || itemText.includes("stop")) continue;
      if (itemText.includes("present") || itemText.includes("share screen") ||
          itemAria.includes("present") || itemAria.includes("share screen")) {
        try { item.scrollIntoView({block: 'center'}); } catch (e) {}
        item.click();
        return (itemAria || itemText || "present popup item").slice(0, 40);
      }
    }
  }

  // 2. Target leaf button elements only; never match large toolbar containers.
  const els = Array.from(document.querySelectorAll('button, [role=button]'));
  let best = null;
  let bestScore = 0;
  for (const el of els) {
    if (el.querySelector('button, [role=button]')) continue;

    const aria = norm(el.getAttribute('aria-label') || "");
    const tooltip = norm(el.getAttribute('data-tooltip') || "");
    const text = norm(el.innerText || el.textContent || "");

    // Exclude unrelated controls explicitly
    const isCamera = aria.includes("camera") || tooltip.includes("camera") ||
                     aria.includes("turn off video") || aria.includes("turn on video");
    const isMic = aria.includes("microphone") || aria.includes("audio settings") ||
                  tooltip.includes("microphone");
    const isLeave = aria.includes("leave call") || aria.includes("leave meeting") ||
                    tooltip.includes("leave");
    if (isCamera || isMic || isLeave) {
      continue;
    }
    if (aria.includes("stop presenting") || aria.includes("stop sharing") || tooltip.includes("stop") ||
        aria.includes("is starting") || text.includes("is starting") || tooltip.includes("is starting")) {
      continue;
    }
    // Someone else's presentation indicator ("narges yazdanpanah is presenting",
    // "x is presenting compute") is a label, not a control. The generic
    // 'present' match below scores it 80 and the bot ends up clicking the
    // indicator instead of "Present now" — getDisplayMedia is never invoked
    // and the share flow times out waiting for a stream that cannot start.
    if (aria.includes("is presenting") || text.includes("is presenting") || tooltip.includes("is presenting") ||
        aria.includes("is sharing") || text.includes("is sharing") || tooltip.includes("is sharing") ||
        aria.includes("you are presenting") || text.includes("you are presenting")) {
      continue;
    }

    let score = 0;
    if (aria.includes("present now") || tooltip.includes("present now")) score = 100;
    else if (aria.includes("share screen") || tooltip.includes("share screen")) score = 95;
    else if (aria.includes("share your screen") || tooltip.includes("share your screen")) score = 95;
    else if (aria.includes("share content") || tooltip.includes("share content")) score = 90;
    else if (aria.includes("present") || tooltip.includes("present")) score = 80;
    else if (text === "present now" || text === "share screen" || text === "present") score = 75;
    else if (text.includes("present now") || text.includes("share screen")) score = 70;
    else if (text.includes("present") && text.length < 30) score = 60;
    else if (el.querySelector('i, span')?.textContent?.includes("present_to_all") ||
             el.querySelector('i, span')?.textContent?.includes("screen_share")) score = 85;

    if (score <= 0) continue;

    const r = el.getBoundingClientRect();
    if (r.width < 1 || r.height < 1) continue;

    if (score > bestScore) {
      bestScore = score;
      best = el;
    }
  }

  if (best) {
    const label = norm((best.getAttribute('aria-label') || "") + " " + (best.innerText || ""));
    try { best.scrollIntoView({block: 'center'}); } catch (e) {}
    best.click();
    return (label || "present").slice(0, 40);
  }

  // 3. Fallback: no present button on the toolbar — it is nested inside the
  // "More options" popup. Click the toggle only; the caller then uses
  // clickMoreOptionsShareItem to pick the share item. Repeated calls to this
  // function must not re-click the toggle (it would close the menu).
  const moreBtn = els.find(el => {
    if (el.querySelector('button, [role=button]')) return false;
    const aria = norm(el.getAttribute('aria-label') || "");
    const tooltip = norm(el.getAttribute('data-tooltip') || "");
    const r = el.getBoundingClientRect();
    if (r.width < 1 || r.height < 1) return false;
    // Don't match participant menus ("More options for <name>")
    if (aria.includes("for ") || tooltip.includes("for ")) return false;
    return aria === "more options" || tooltip === "more options" ||
           (aria.includes("more options") && !aria.includes("for")) ||
           (tooltip.includes("more options") && !tooltip.includes("for"));
  });
  if (!moreBtn) return "";
  try { moreBtn.scrollIntoView({block: 'center'}); } catch (e) {}
  moreBtn.click();
  return "opened more options";
}`)
	if err != nil {
		return false, ""
	}
	label := strings.TrimSpace(res.Value.Str())
	return label != "", label
}

// clickMoreOptionsShareItem picks "Share screen" / "Present now" from the
// open "More options" popup (including Material Web md-menu surfaces whose
// items render in light DOM without role=menuitem).
func (s *Session) clickMoreOptionsShareItem() (bool, string) {
	meet := s.meetTab()
	if meet == nil {
		return false, ""
	}
	res, err := meet.Timeout(4 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim().toLowerCase();
  const vis = el => { const r = el.getBoundingClientRect(); return r.width >= 1 && r.height >= 1; };
  const els = document.querySelectorAll('[role="menuitem"], [role="menu"] li, [role="menu"] [role="button"], md-menu [role="menuitem"], md-list-item, [popover][open] li, [popover][open] [role="menuitem"], [class*="popupBackground"] li, [class*="popupBackground"] [role="menuitem"], [class*="popupBackground"] button, [class*="popupBackground"] div[tabindex]');
  for (const item of els) {
    if (!vis(item)) continue;
    const t = norm((item.getAttribute('aria-label') || "") + " " + (item.innerText || item.textContent || ""));
    if (t.includes("stop") || t.includes("starting")) continue;
    if (t.includes("present") || t.includes("share screen") || t.includes("share your screen")) {
      item.click();
      return (t || "present menu item").slice(0, 40);
    }
  }
  return "";
}`)
	if err != nil {
		return false, ""
	}
	label := strings.TrimSpace(res.Value.Str())
	return label != "", label
}

// dumpBotcheckDiagnostic returns a compact snapshot of the
// bot-verification page: visible buttons plus an excerpt of the page text.
// It exists because a stuck botcheck is otherwise undiagnosable from logs —
// the stage name alone does not say which interstitial variant Google
// served, or whether a "Got it" nudge or a join button was present at all.
func (s *Session) dumpBotcheckDiagnostic() string {
	return s.dumpBotcheckDiagnosticOn(s.meetTab())
}

// dumpBotcheckDiagnosticOn is dumpBotcheckDiagnostic against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) dumpBotcheckDiagnosticOn(meet *rod.Page) string {
	if meet == nil {
		return "no meet tab"
	}
	res, err := meet.Timeout(3 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim();
  const text = norm((document.body || {}).innerText || "").slice(0, 400);
  const btns = [];
  for (const el of document.querySelectorAll('button, [role=button]')) {
    const r = el.getBoundingClientRect();
    if (r.width < 2 || r.height < 2) continue;
    const aria = norm(el.getAttribute('aria-label') || "");
    const txt = norm(el.innerText || el.textContent || "").slice(0, 40);
    if (aria || txt) btns.push((aria || txt) + (el.disabled ? " [disabled]" : ""));
  }
  return "buttons=[" + btns.slice(0, 12).join(" | ") + "] text=" + JSON.stringify(text);
}`)
	if err != nil {
		return err.Error()
	}
	return res.Value.Str()
}

// activateMeetTab brings the Meet tab to the front. A backgrounded tab's
// page work stalls in headless Chrome, and the media leg's activation leaves
// this tab backgrounded — so the join loop activates it on open and on
// every prejoin entry, and the botcheck case activates it on every
// observation. It is a no-op when the tab is already frontmost.
func (s *Session) activateMeetTab() {
	s.activateMeetTabOn(s.meetTab())
}

// activateMeetTabOn is activateMeetTab against an explicit Meet page — the join
// race drives one page per candidate browser, so the join loop
// cannot go through s.meetPage (that is only the winner, and
// only after admission).
func (s *Session) activateMeetTabOn(meet *rod.Page) {
	if meet == nil {
		return
	}
	if _, err := meet.Activate(); err != nil {
		s.log.Warnf("[PIPELINE:meet] session %s: could not bring the Meet tab to the front: %v", s.ID, err)
	}
}

// dumpToolbarButtons returns a compact summary of buttons currently in the DOM.
func (s *Session) dumpToolbarButtons() string {
	meet := s.meetTab()
	if meet == nil {
		return "no meet tab"
	}
	res, err := meet.Timeout(3 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim();
  const els = Array.from(document.querySelectorAll('button, [role=button]'));
  const out = [];
  for (const el of els) {
    const aria = norm(el.getAttribute('aria-label') || "");
    const tooltip = norm(el.getAttribute('data-tooltip') || "");
    const txt = norm(el.innerText || "");
    const r = el.getBoundingClientRect();
    if (aria || tooltip || txt) {
      out.push(el.tagName + "[" + (el.getAttribute('role') || "") + "]: aria=" + JSON.stringify(aria) + " tip=" + JSON.stringify(tooltip) + " txt=" + JSON.stringify(txt.slice(0, 30)) + " vis=" + (r.width > 0 && r.height > 0));
    }
  }
  return out.slice(0, 25).join("; ");
}`)
	if err != nil {
		return err.Error()
	}
	return res.Value.Str()
}

// clickPresentSource picks "A tab" (default) or "Entire screen" in the menu.
func (s *Session) clickPresentSource() (bool, string) {
	meet := s.meetTab()
	if meet == nil {
		return false, ""
	}
	pats := []string{"a tab", "a chrome tab", "chrome tab", "tab"}
	if s.mgr.meetCfg.PresentMode == "screen" {
		pats = []string{"entire screen", "your entire screen", "a screen"}
	}
	jsPats, _ := json.Marshal(pats)
	js := fmt.Sprintf(`() => {
  const pats = %s;
  const norm = x => (x || "").replace(/\s+/g, " ").trim().toLowerCase();
  const els = Array.from(document.querySelectorAll('[role=menuitem], [role=button], button, li, div[aria-label]'));
  let best = null;
  let bestText = "";
  for (const el of els) {
    if (el.querySelector('[role=menuitem]')) continue;
    const t = norm((el.getAttribute('aria-label') || "") + " " + (el.innerText || el.textContent || ""));
    if (!pats.some(p => t === p || t.startsWith(p) || t.includes(p))) continue;
    // "presentation is starting..." status text must not be clicked.
    if (t.includes("is starting") || t.includes("starting")) continue;
    const r = el.getBoundingClientRect();
    if (r.width < 2 || r.height < 2) continue;
    // Prefer real menu items over generic divs.
    const role = (el.getAttribute('role') || '').toLowerCase();
    const isItem = role === 'menuitem' || el.tagName === 'BUTTON' || el.tagName === 'LI';
    if (!best || (isItem && !(best.getAttribute('role') || '').toLowerCase() === 'menuitem')) {
      best = el;
      bestText = t;
    }
  }
  if (!best) return "";
  try { best.scrollIntoView({block: 'center'}); } catch (e) {}
  best.click();
  return bestText.slice(0, 40);
}`, jsPats)
	res, err := meet.Timeout(4 * time.Second).Eval(js)
	if err != nil {
		return false, ""
	}
	label := strings.TrimSpace(res.Value.Str())
	return label != "", label
}

// presenting reports whether Meet shows an active presentation.
func (s *Session) presenting() (bool, error) {
	meet := s.meetTab()
	if meet == nil {
		return false, nil
	}
	res, err := meet.Timeout(4 * time.Second).Eval(`() => {
  try {
    if (document.querySelector('[aria-label*="Stop presenting" i], [data-tooltip*="Stop presenting" i], [aria-label*="Stop sharing" i], [data-tooltip*="Stop sharing" i]')) return true;
    const t = ((document.body || {}).innerText || "").toLowerCase();
    return /you are presenting|you're presenting|stop presenting|you are sharing|you're sharing|stop sharing/.test(t);
  } catch (e) { return false; }
}`)
	if err != nil {
		return false, err
	}
	return res.Value.Bool(), nil
}

// captureTabTitles lists the page titles Chromium currently knows about. This is
// the browser-side (WebContents) title, which is what
// --auto-select-tab-capture-source-by-title matches against.
func (s *Session) captureTabTitles() []string {
	if s.browser == nil {
		return nil
	}
	infos, err := proto.TargetGetTargets{}.Call(s.browser)
	if err != nil {
		return nil
	}
	var titles []string
	for _, ti := range infos.TargetInfos {
		if ti.Type != proto.TargetTargetInfoTypePage {
			continue
		}
		titles = append(titles, ti.Title)
	}
	return titles
}

// ensureCaptureTitle makes sure Chromium sees a tab named `title` — the
// precondition for the auto-select capture matcher to answer getDisplayMedia
// without a picker. It re-applies the title lock on the media tab until the
// browser-side title shows up (or the attempt budget runs out).
func (s *Session) ensureCaptureTitle(title string) error {
	media := s.mediaTab()
	if media == nil {
		return errors.New("media tab is gone")
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		titles := s.captureTabTitles()
		for _, t := range titles {
			if t == title {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("chromium has no tab titled %q (open tabs: %v)", title, titles)
		}
		if _, err := media.Eval(titleLockJS(title)); err != nil {
			s.log.Debugf("session %s: re-lock capture title: %v", s.ID, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// presentControlState returns the visible present/share control's label. Some
// Meet builds open a source menu ("A tab" / "A window" / "Entire screen"),
// others call getDisplayMedia straight from the toolbar button and show
// "Presentation is starting..." until the capture stream is live — the label
// tells those two apart.
func (s *Session) presentControlState() string {
	meet := s.meetTab()
	if meet == nil {
		return ""
	}
	res, err := meet.Timeout(4 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim().toLowerCase();
  for (const el of document.querySelectorAll("button, [role=button]")) {
    if (el.querySelector("button, [role=button]")) continue;
    const aria = norm(el.getAttribute("aria-label") || "");
    const tip = norm(el.getAttribute("data-tooltip") || "");
    const label = aria + " " + tip;
    if (!label.includes("present") && !label.includes("share")) continue;
    const r = el.getBoundingClientRect();
    if (r.width < 2 || r.height < 2) continue;
    const cs = getComputedStyle(el);
    if (cs.visibility === "hidden" || cs.display === "none") continue;
    return norm(label).slice(0, 80);
  }
  return "";
}`)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(res.Value.Str())
}

// dumpPresentMenu logs the visible present-menu DOM so the exact labels of
// Meet's picker (which vary between Meet versions) can be diagnosed from logs.
func (s *Session) dumpPresentMenu() {
	meet := s.meetTab()
	if meet == nil {
		return
	}
	res, err := meet.Timeout(4 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim();
  const out = [];
  const seen = new Set();
  const sel = '[role=menuitem], [role=menuitemradio], [role=button], button, li, [aria-label], md-list-item, [popover] *, [class*="popupBackground"] *';
  for (const el of document.querySelectorAll(sel)) {
    const r = el.getBoundingClientRect();
    if (r.width < 2 || r.height < 2) continue;
    const aria = norm(el.getAttribute('aria-label') || "");
    const t = norm(el.innerText || el.textContent || "");
    if (!aria && !t) continue;
    if (t.length > 80) continue;
    const key = el.tagName + "[" + (el.getAttribute('role') || "") + "] " + aria + " " + t;
    if (seen.has(key)) continue;
    seen.add(key);
    out.push((el.tagName + "[" + (el.getAttribute('role') || "") + "]") +
      " aria=" + JSON.stringify(aria) + " text=" + JSON.stringify(t));
  }
  // Also dump light-DOM children of custom elements (md-menu, md-list-item)
  // whose items live in shadow roots and are invisible to text queries.
  for (const host of document.querySelectorAll('md-menu, md-list-item, [class*="popupBackground"]')) {
    const kids = host.textContent || "";
    if (kids.trim()) out.push("LIGHTDOM " + host.tagName + " text=" + JSON.stringify(norm(kids).slice(0, 200)));
  }
  return out.slice(0, 60).join("\n");
}`)
	if err != nil {
		s.log.Warnf("[PIPELINE:present] session %s: menu dump failed: %v", s.ID, err)
		return
	}
	s.log.Warnf("[PIPELINE:present] session %s: visible present-menu elements:\n%s", s.ID, res.Value.Str())
}

// clickShareConfirm confirms the "Share" button some Meet versions show after a
// capture source has been picked. It is a no-op when the share starts directly.
func (s *Session) clickShareConfirm() (bool, string) {
	meet := s.meetTab()
	if meet == nil {
		return false, ""
	}
	res, err := meet.Timeout(4 * time.Second).Eval(`() => {
  const norm = x => (x || "").replace(/\s+/g, " ").trim().toLowerCase();
  const visible = el => { const r = el.getBoundingClientRect(); return r.width > 2 && r.height > 2; };
  const pick = sel => Array.from(document.querySelectorAll(sel));
  const candidates = [
    ...pick('[role=dialog] button, [role=dialog] [role=button]'),
    ...pick('dialog button'),
    ...pick('button[aria-label="Share"], button[aria-label="share"]'),
  ];
  for (const el of candidates) {
    if (!visible(el)) continue;
    const t = norm((el.getAttribute("aria-label") || "").trim() || (el.innerText || el.textContent || ""));
    if (!(t === "share" || t === "share now" || t === "start sharing")) continue;
    try { el.scrollIntoView({block: 'center'}); } catch (e) {}
    el.click();
    return t.slice(0, 40);
  }
  return "";
}`)
	if err != nil {
		return false, ""
	}
	label := strings.TrimSpace(res.Value.Str())
	return label != "", label
}
