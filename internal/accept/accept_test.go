package accept

import (
	"strings"
	"testing"
	"time"
)

func TestNegotiate(t *testing.T) {
	all := []string{"zstd", "br", "gzip"}
	for in, want := range map[string]string{
		"gzip, deflate, br, zstd":              "zstd",
		"gzip;q=1, br;q=0.5":                   "gzip",
		"br;q=0.999, gzip;q=1.000":             "gzip",
		"zstd;q=0, *":                          "br",
		"*;q=0, x-gzip":                        "gzip",
		"br;q=0, br":                           "",
		"br;q=1.001":                           "",
		"br;q=2":                               "",
		"br;q=-1":                              "",
		"br;q=1e0":                             "",
		"br;q=0.0001":                          "",
		"br;q=":                                "",
		"br;q=.5":                              "",
		"BR ; Q=0.5":                           "br",
		"identity":                             "",
		strings.Repeat("x,", 509) + "gzip":     "gzip",
		strings.Repeat("x,", 1<<19) + "gzip":   "",
		"br;q=0." + strings.Repeat("1", 1<<20): "",
	} {
		if got := Negotiate(in, all); got != want {
			t.Errorf("%.40q: %q, want %q", in, got, want)
		}
	}
}

// A header as large as a server lets in takes no time to speak of.
func TestNegotiateLargeHeader(t *testing.T) {
	h := strings.Repeat("a;q=0.1234567890123456789,", 40_000)
	start := time.Now()
	for range 1000 {
		Negotiate(h, []string{"zstd", "br", "gzip"})
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("1000 headers of %d bytes took %v", len(h), took)
	}
}
