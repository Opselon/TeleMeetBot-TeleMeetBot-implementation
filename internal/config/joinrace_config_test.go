package config

import (
	"fmt"
	"strings"
	"testing"
)

func TestJoinEgressesValidation(t *testing.T) {
	base := func() *Config {
		c := Default()
		c.Telegram.Token = "123:abc"
		c.Telegram.Admins = []int64{1}
		return c
	}
	// Absent egresses: legacy single-browser join, valid.
	if err := base().Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
	// A well-formed race list validates.
	c := base()
	c.Meet.JoinEgresses = []JoinEgressConfig{
		{Name: "FR", Proxy: "socks5://172.17.0.1:40001"},
		{Name: "DE", Proxy: "socks5://172.17.0.1:40002"},
		{Name: "NL", Proxy: "socks5://172.17.0.1:40003"},
		{Name: "GB", Proxy: "socks5://172.17.0.1:40004"},
	}
	c.Meet.JoinParallel = 3
	if err := c.Validate(); err != nil {
		t.Fatalf("race config invalid: %v", err)
	}
	// Duplicate proxy = racing one exit IP against itself: rejected.
	c.Meet.JoinEgresses[1].Proxy = c.Meet.JoinEgresses[0].Proxy
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "duplicates") {
		t.Fatalf("duplicate proxy err = %v", err)
	}
	// Bad scheme, empty name, out-of-range knobs.
	c = base()
	c.Meet.JoinEgresses = []JoinEgressConfig{{Name: "", Proxy: "ftp://127.0.0.1:21"}}
	c.Meet.JoinParallel = 9
	stagger := 99
	c.Meet.JoinStaggerSeconds = &stagger
	err := c.Validate()
	if err == nil {
		t.Fatal("invalid race config validated")
	}
	for _, want := range []string{"name is empty", "scheme", "join_parallel", "join_stagger_seconds"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("validation missing %q: %v", want, err)
		}
	}
	// Regression (2026-12-31 failed deploy): the prod pool lists 16
	// exits; the old cap of 6 rejected it at startup. 16 must pass,
	// 33 must still be refused.
	c = base()
	for i := 0; i < 16; i++ {
		c.Meet.JoinEgresses = append(c.Meet.JoinEgresses, JoinEgressConfig{
			Name:  fmt.Sprintf("E%02d", i),
			Proxy: fmt.Sprintf("socks5://172.17.0.1:%d", 40001+i),
		})
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("16-egress pool invalid: %v", err)
	}
	for i := 16; i < 33; i++ {
		c.Meet.JoinEgresses = append(c.Meet.JoinEgresses, JoinEgressConfig{
			Name:  fmt.Sprintf("E%02d", i),
			Proxy: fmt.Sprintf("socks5://172.17.0.1:%d", 40001+i),
		})
	}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "at most 32") {
		t.Fatalf("33-egress pool err = %v", err)
	}
	// Explicit stagger 0 is valid (launch all at once).
	c = base()
	zero := 0
	c.Meet.JoinStaggerSeconds = &zero
	if err := c.Validate(); err != nil {
		t.Fatalf("stagger 0 invalid: %v", err)
	}
}
