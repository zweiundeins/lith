package sse

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestHeadOpensNoStream: HEAD gets a stream's headers and ends.
func TestHeadOpensNoStream(t *testing.T) {
	w := httptest.NewRecorder()
	s, err := Open(w, httptest.NewRequest("HEAD", "/", nil), Options{Budget: NewBudget(BudgetOptions{Limit: 1, Refuse: true})})
	if s != nil || !errors.Is(err, ErrHead) {
		t.Fatalf("Open: %v, %v", s, err)
	}
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/event-stream" || w.Body.Len() != 0 {
		t.Errorf("status %d, headers %v, %d bytes", w.Code, w.Header(), w.Body.Len())
	}
}

// TestReadSignalsLimitOfAQuery: the limit holds for the query parameter as
// for a body.
func TestReadSignalsLimitOfAQuery(t *testing.T) {
	for _, method := range []string{"GET", "HEAD", "DELETE"} {
		read := func(signals string) error {
			var v struct{ A string }
			return ReadSignalsLimit(httptest.NewRecorder(), httptest.NewRequest(method, "/?datastar="+url.QueryEscape(signals), nil), &v, 100)
		}
		if err := read(`{"a":"` + strings.Repeat("x", 92) + `"}`); err != nil {
			t.Errorf("%s with 100 bytes: %v", method, err)
		}
		var tooBig *http.MaxBytesError
		if err := read(`{"a":"` + strings.Repeat("x", 93) + `"}`); !errors.As(err, &tooBig) || tooBig.Limit != 100 {
			t.Errorf("%s with 101 bytes: %v", method, err)
		}
	}
}
