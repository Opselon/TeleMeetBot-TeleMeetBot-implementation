package bot

import (
	"strings"
	"testing"

	"github.com/Opselon/TeleMeetBot/internal/engine"
)

func TestJoinRaceCardLine(t *testing.T) {
	st := engine.Status{
		ID: "s-race", State: engine.StateWaitingForAdmission,
		Detail: "[4/6] Join race: FR blocked · DE trying · NL queued",
		JoinRace: []engine.JoinCandidateStatus{
			{Name: "FR", State: "blocked", Attempts: 4},
			{Name: "DE", State: "trying"},
			{Name: "NL", State: "queued"},
		},
	}
	card := sessionCardText(st)
	for _, want := range []string{"Join race:", "FR blocked", "DE trying", "NL queued"} {
		if !strings.Contains(card, want) {
			t.Fatalf("card missing %q:\n%s", want, card)
		}
	}
	// Winner rendering.
	st.JoinRace[1].State = "joined"
	st.JoinWinner = "DE"
	if card := sessionCardText(st); !strings.Contains(card, "✅ DE joined") {
		t.Fatalf("winner card:\n%s", card)
	}
	// No race configured: no line at all (legacy card unchanged).
	if line := joinRaceLine(engine.Status{}); line != "" {
		t.Fatalf("legacy joinRaceLine = %q", line)
	}
}

func TestJoinRaceCardRotationLine(t *testing.T) {
	st := engine.Status{
		ID: "s-race", State: engine.StateWaitingForAdmission,
		JoinRace: []engine.JoinCandidateStatus{
			{Name: "FR", State: "blocked (retry later)", Attempts: 3},
			{Name: "DE", State: "blocked"},
			{Name: "NL", State: "trying"},
			{Name: "GB", State: "queued"},
		},
	}
	card := sessionCardText(st)
	for _, want := range []string{"⛔ FR blocked (retry later)", "NL trying", "GB queued"} {
		if !strings.Contains(card, want) {
			t.Fatalf("card missing %q:\n%s", want, card)
		}
	}
}

func TestJoinRaceCardLargePoolCompacts(t *testing.T) {
	names := []string{"CH", "NL", "FR", "BE", "DE", "PL", "AT", "SE", "GB", "DK", "CZ", "FI", "IE", "ES", "CA", "NO"}
	st := engine.Status{ID: "s-pool", State: engine.StateWaitingForAdmission}
	for i, n := range names {
		state := "queued"
		switch {
		case i < 7:
			state = "blocked (retry later)"
		case i < 9:
			state = "trying"
		}
		st.JoinRace = append(st.JoinRace, engine.JoinCandidateStatus{Name: n, State: state})
	}
	line := joinRaceLine(st)
	for _, want := range []string{"tried 9/16", "SE trying", "GB trying", "⛔ 7 blocked", "▫️ 7 queued"} {
		if !strings.Contains(line, want) {
			t.Fatalf("compact line missing %q: %s", want, line)
		}
	}
	if strings.Contains(line, "NO queued") || strings.Count(line, "·") > 5 {
		t.Fatalf("line not compact: %s", line)
	}
}
