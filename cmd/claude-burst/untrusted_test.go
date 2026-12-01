package main

import (
	"strings"
	"testing"
)

func TestParseLsofCwd(t *testing.T) {
	got := parseLsofCwd("p2304\nfcwd\nn/Users/x/github/wordpress-backup\np2316\nfcwd\nn/Users/x/github/photo-sentinel\n")
	if got["2304"] != "wordpress-backup" || got["2316"] != "photo-sentinel" || len(got) != 2 {
		t.Fatalf("got %v", got)
	}
}

// The alert names each session and says how to fix it.
func TestUntrustedAlert(t *testing.T) {
	title, detail := untrustedAlert([]string{"colima-ui", "photo-sentinel"})
	if title != "2 Claude Code sessions do not trust Burst" {
		t.Errorf("title %q", title)
	}
	for _, want := range []string{"colima-ui, photo-sentinel", "UNABLE_TO_VERIFY_LEAF_SIGNATURE", "claude --continue"} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail lacks %q: %s", want, detail)
		}
	}
	if title, _ := untrustedAlert([]string{"x"}); title != "1 Claude Code session does not trust Burst" {
		t.Errorf("one: %q", title)
	}
}
