package router

import (
	"testing"
	"time"
)

// A conversation that has gone quiet lets go of its first message, which
// only feeds a log line; one still talking keeps it.
func TestQuietConversationsLetGoOfTheirFirstMessage(t *testing.T) {
	now := time.Now()
	c := &compactor{sessions: map[string]*compactState{
		"quiet":  {seen: now.Add(-firstRawKeep - time.Minute), firstRaw: []byte(`{"role":"user"}`)},
		"active": {seen: now.Add(-time.Minute), firstRaw: []byte(`{"role":"user"}`)},
	}}
	c.dropFirstRaw(now)
	if c.sessions["quiet"].firstRaw != nil || c.sessions["active"].firstRaw == nil {
		t.Fatalf("quiet %q active %q: want only the quiet one let go", c.sessions["quiet"].firstRaw, c.sessions["active"].firstRaw)
	}
	// At most once a minute.
	c.sessions["quiet"].firstRaw = []byte(`{}`)
	c.dropFirstRaw(now.Add(30 * time.Second))
	if c.sessions["quiet"].firstRaw == nil {
		t.Fatal("swept again within the minute")
	}
}
