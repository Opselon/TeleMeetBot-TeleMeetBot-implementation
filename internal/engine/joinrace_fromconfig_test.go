package engine

import (
	"testing"

	"github.com/Opselon/TeleMeetBot/internal/config"
)

func meetOptionsFromConfigForTest(t *testing.T) MeetOptions {
	t.Helper()
	c := config.Default()
	c.Meet.JoinEgresses = []config.JoinEgressConfig{
		{Name: "FR", Proxy: "socks5://172.17.0.1:40001"},
		{Name: "DE", Proxy: "socks5://172.17.0.1:40002"},
	}
	c.Meet.JoinParallel = 3
	_, _, meet := FromConfig(c)
	// Explicit zero stagger must survive as zero, not the default.
	zero := 0
	c.Meet.JoinStaggerSeconds = &zero
	_, _, meetZero := FromConfig(c)
	if meetZero.JoinStagger != 0 {
		t.Fatalf("explicit stagger 0 mapped to %v", meetZero.JoinStagger)
	}
	return meet
}
