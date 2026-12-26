package views

import (
	"regexp"
	"strings"
	"testing"
)

// TestFieldsKeepEarlyInput: the page's signals name none that a field binds,
// or what was typed before Datastar ran would be overwritten.
func TestFieldsKeepEarlyInput(t *testing.T) {
	var b strings.Builder
	if err := Guestbook(Page{}).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	fields := regexp.MustCompile(`data-bind="(\w+)"`).FindAllStringSubmatch(b.String(), -1)
	if len(fields) == 0 {
		t.Fatal("no field binds a signal")
	}
	for _, f := range fields {
		if strings.Contains(signals(Page{}), f[1]+":") {
			t.Errorf("signals sets %s", f[1])
		}
	}
}
