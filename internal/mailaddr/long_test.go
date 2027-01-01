package mailaddr

import (
	"strings"
	"testing"
	"time"
)

func TestCleanRefusesLongAddresses(t *testing.T) {
	start := time.Now()
	for name, a := range map[string]string{
		"a huge label":                    "a@" + strings.Repeat("ü", 500_000) + ".ch",
		"255 bytes":                       strings.Repeat("a", 64) + "@" + strings.Repeat("b.", 94) + "ch",
		"a label of 64 letters":           "a@" + strings.Repeat("ü", 64) + ".ch",
		"254 bytes that are more in xn--": "a@" + strings.Repeat("äöü.", 36) + "ch",
	} {
		if got, err := Clean(a); err == nil {
			t.Errorf("%s: accepted as %d bytes", name, len(got))
		} else if len(err.Error()) > 300 {
			t.Errorf("%s: an error of %d bytes", name, len(err.Error()))
		}
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %v", took)
	}
	if _, err := Clean(strings.Repeat("a", 64) + "@" + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + ".ch"); err != nil {
		t.Errorf("a long address that is allowed: %v", err)
	}
}
