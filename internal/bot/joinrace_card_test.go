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
