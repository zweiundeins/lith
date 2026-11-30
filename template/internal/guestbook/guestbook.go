// Package guestbook is the example feature: everyone signs one shared
// guestbook, and every tab sees what became of its own last signature.
// Commands (commands.go) are the only writes; queries (queries.go) read in
// the transaction they are given.
package guestbook

import "time"

const (
	MaxName    = 40             // characters
	MaxMessage = 280            // characters
	Shown      = 20             // entries on the page
	Kept       = 1000           // entries the sweep keeps
	TabTTL     = 24 * time.Hour // how long a tab's state outlives its last signature
)

// Topic is touched by every change to the entries.
const Topic = "guestbook"

// TabTopic is touched by every change to the state of the tab.
func TabTopic(tab string) string { return "tab:" + tab }

// Entry is one signature.
type Entry struct {
	ID      int64
	Name    string
	Message string
	At      time.Time
}

// TabState is the state of one tab, a row in tab_state: the op id of its
// last signature, and what became of it. A refused op says why (Refusal),
// and names the field the reason is about when it is one (Field: "name",
// "message"); an op that went through says what it did (Said). The tab's
// view renders them with the op's ack, and the next op replaces them.
type TabState struct {
	Op      string `json:"op,omitempty"`
	Refusal string `json:"refusal,omitempty"`
	Field   string `json:"field,omitempty"`
	Said    string `json:"said,omitempty"`
}

// Accepted reports whether the tab's last signature added an entry.
func (s TabState) Accepted() bool { return s.Op != "" && s.Refusal == "" }

// Refuse records why the op changed nothing, in words the person reads:
// the page shows the reason in the form's outcome slot.
func (s *TabState) Refuse(reason string) { s.RefuseField("", reason) }

// RefuseField is Refuse for a reason about one input, which field names
// ("name", "message"): the page shows the reason under it and moves the
// focus there. An empty field is Refuse.
func (s *TabState) RefuseField(field, reason string) {
	s.Refusal, s.Field, s.Said = reason, field, ""
}

// Say records what the op did, in words the person reads, for an op whose
// change does not show where the person acted on its own (a form that
// stays open): the page shows it in the form's outcome slot once the op's
// ack arrives.
func (s *TabState) Say(text string) { s.Said = text }
