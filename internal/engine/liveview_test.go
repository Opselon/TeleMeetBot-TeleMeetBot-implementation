package engine

import (
	"strings"
	"testing"
	"time"
)

// Live-view input validation runs without a browser: bad input fails
// before the (absent) Meet tab is ever resolved.

func TestMeetClickValidation(t *testing.T) {
	s := &Session{}
	if err := s.MeetClick(-1, 10); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("negative x: err = %v", err)
	}
	if err := s.MeetClick(10, 10001); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("y over bound: err = %v", err)
	}
	if err := s.MeetClick(100, 200); err == nil || !strings.Contains(err.Error(), "no Meet tab") {
		t.Fatalf("valid coords, no tab: err = %v", err)
	}
}

func TestMeetTypeValidation(t *testing.T) {
	s := &Session{}
	if err := s.MeetType(""); err == nil || !strings.Contains(err.Error(), "nothing to type") {
		t.Fatalf("empty text: err = %v", err)
	}
	long := strings.Repeat("x", liveMaxTypeLen+1)
	if err := s.MeetType(long); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("oversize text: err = %v", err)
	}
	if err := s.MeetType("hello"); err == nil || !strings.Contains(err.Error(), "no Meet tab") {
		t.Fatalf("valid text, no tab: err = %v", err)
	}
}

func TestMeetPressKeyValidation(t *testing.T) {
	s := &Session{}
	if err := s.MeetPressKey("F13"); err == nil || !strings.Contains(err.Error(), "unsupported key") {
		t.Fatalf("unknown key: err = %v", err)
	}
	for _, k := range []string{"Enter", "Tab", "Backspace", "Escape", "ArrowDown"} {
		if err := s.MeetPressKey(k); err == nil || !strings.Contains(err.Error(), "no Meet tab") {
			t.Fatalf("key %s, no tab: err = %v", k, err)
		}
	}
}

func TestMeetScreenshotAndReadWithoutTab(t *testing.T) {
	s := &Session{}
	if _, err := s.MeetScreenshot(); err == nil || !strings.Contains(err.Error(), "no Meet tab") {
		t.Fatalf("screenshot, no tab: err = %v", err)
	}
	if r := s.MeetRead(); r.OK {
		t.Fatalf("read, no tab: OK = true (%+v)", r)
	}
}

func TestActiveForOwner(t *testing.T) {
	m := &Manager{sessions: map[SessionID]*Session{}}
	other := &Session{ID: "s-other", state: StateJoining, owner: "999", created: time.Now().Add(-time.Minute)}
	mineOld := &Session{ID: "s-old", state: StateJoining, owner: "123", created: time.Now().Add(-2 * time.Minute)}
	mineNew := &Session{ID: "s-new", state: StateJoining, owner: "123", created: time.Now()}
	ended := &Session{ID: "s-ended", state: StateEnded, owner: "123", created: time.Now().Add(time.Minute)}
	m.sessions[other.ID] = other
	m.sessions[mineOld.ID] = mineOld
	m.sessions[mineNew.ID] = mineNew
	m.sessions[ended.ID] = ended

	if got := m.ActiveForOwner("123"); got == nil || got.ID != "s-new" {
		t.Fatalf("ActiveForOwner(123) = %v, want s-new", got)
	}
	if got := m.ActiveForOwner("999"); got == nil || got.ID != "s-other" {
		t.Fatalf("ActiveForOwner(999) = %v, want s-other", got)
	}
	if got := m.ActiveForOwner("555"); got != nil {
		t.Fatalf("ActiveForOwner(555) = %v, want nil", got)
	}
	if got := m.ActiveForOwner(""); got != nil {
		t.Fatalf("ActiveForOwner(\"\") = %v, want nil", got)
	}
}

func TestSessionOwner(t *testing.T) {
	s := &Session{owner: "5094837833"}
	if s.Owner() != "5094837833" {
		t.Fatalf("Owner() = %q", s.Owner())
	}
	if (&Session{}).Owner() != "" {
		t.Fatalf("Owner() of ownerless session = %q", (&Session{}).Owner())
	}
}
