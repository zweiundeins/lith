package clientkey

import (
	"fmt"
	"testing"
)

func TestKeys(t *testing.T) {
	for in, want := range map[string][Widths]string{
		"203.0.113.7":               {"203.0.113.7"},
		"local":                     {"local"},
		"account:7/64":              {"account:7/64"},
		"2001:db8:1:2345::/64":      {"2001:db8:1:2345::/64", "2001:db8:1:2300::/56", "2001:db8:1::/48"},
		"2001:db8:1:2345::1/64 tab": {"2001:db8:1:2345::1/64 tab"},
	} {
		if got := Keys(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

// TestCountsOfOneSubscriber: the holder of a /48 who takes a new /64 each
// time gets 8 clients' worth, the one of a /56 4, and giving all back
// leaves nothing.
func TestCountsOfOneSubscriber(t *testing.T) {
	c := Counts{}
	var held []string
	take := func(format string) (n int) {
		for i := range 256 {
			key := fmt.Sprintf(format, i)
			if c.Take(key, 16) {
				held = append(held, key)
				n++
			}
		}
		return n
	}
	if n := take("2001:db8:1:1%02x::/64"); n != 64 {
		t.Errorf("a /56 took %d, want 64", n)
	}
	if n := take("2001:db8:1:%02x00::/64"); n != 64 {
		t.Errorf("the rest of its /48 took %d, want 64", n)
	}
	if !c.Take("2001:db8:2:1::/64", 16) || !c.Take("203.0.113.7", 16) {
		t.Error("another client was refused")
	}
	c.Release("2001:db8:2:1::/64")
	c.Release("203.0.113.7")
	for _, key := range held {
		c.Release(key)
	}
	if len(c) != 0 {
		t.Errorf("%d keys left", len(c))
	}
}
