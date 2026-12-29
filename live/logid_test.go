package live

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func TestLogID(t *testing.T) {
	const sid = "q3J0c2VjcmV0LXNlc3Npb24taWQtMDEyMzQ1Njc4OTA" // 256 bits in base64url
	for in, want := range map[string]string{
		"":                             "",
		"entries":                      "entries",
		"board:42":                     "board:42",
		"incident-board-comments-list": "incident-board-comments-list",
	} {
		if got := logID(in); got != want {
			t.Errorf("logID(%q) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"sid:" + sid, sid + ".tab1", "tab:" + sid + ".tab1", sid} {
		got := logID(in)
		if strings.Contains(got, sid) || got != strings.Replace(in, sid, logID(sid), 1) {
			t.Errorf("logID(%q) = %q", in, got)
		}
	}
}

// A render's error names the view without the session id in its key.
func TestRenderErrorHidesTheSession(t *testing.T) {
	const sid = "q3J0c2VjcmV0LXNlc3Npb24taWQtMDEyMzQ1Njc4OTA"
	l := &logs{}
	h := start(t, Options{Log: l.logger()})
	serve(h, Spec{ID: sid + ".tab1", Views: []View{{Key: "sid:" + sid, Render: func(context.Context, *sql.Tx) (any, error) {
		return nil, errors.New("broken")
	}}}}, "")
	waitFor(t, "the render's error", func() bool { return strings.Contains(l.String(), "broken") })
	if s := l.String(); strings.Contains(s, sid) || !strings.Contains(s, "view=sid:"+logID(sid)) {
		t.Fatalf("logged %s", s)
	}
}
