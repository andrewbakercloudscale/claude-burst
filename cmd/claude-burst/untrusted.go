package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/andrewbakercloudscale/claude-burst/internal/config"
	"github.com/andrewbakercloudscale/claude-burst/internal/notice"
)

// untrustedEvery is how often the gateway looks for Claude Code sessions
// that cannot trust it.
const untrustedEvery = time.Minute

// watchUntrusted puts up an alert naming the Claude Code sessions that do
// not trust Burst's CA while the redirect sends them here: Node reads its CA
// bundle once, at startup, so a session started before the CA was in it
// fails every request with UNABLE_TO_VERIFY_LEAF_SIGNATURE until it is
// restarted. On 1 Dec 2026 fourteen sessions were in that state and the
// gateway said nothing but an anonymous "TLS handshake error" per attempt.
// The alert clears when none are left.
func watchUntrusted(ctx context.Context, cfg config.Config, logger *log.Logger) {
	if !cfg.Intercept.Transparent() || cfg.Intercept.CABundle == "" {
		return
	}
	shown := ""
	tick := time.NewTicker(untrustedEvery)
	defer tick.Stop()
	for {
		now := ""
		if names := untrustedSessions(cfg); len(names) > 0 {
			now = strings.Join(names, ", ")
		}
		if now != shown {
			if now != "" {
				title, detail := untrustedAlert(strings.Split(now, ", "))
				notice.Publish("ca-trust", notice.Error, title, detail)
				logger.Printf("WARNING %s: %s", title, now)
			} else {
				notice.Publish("ca-trust", notice.OK, "Every Claude Code session trusts Burst", "The sessions that could not reach Anthropic through Burst have been restarted.")
			}
			shown = now
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// untrustedAlert is the alert for the sessions named.
func untrustedAlert(names []string) (title, detail string) {
	n := len(names)
	title = fmt.Sprintf("%d Claude Code sessions do not trust Burst", n)
	if n == 1 {
		title = "1 Claude Code session does not trust Burst"
	}
	detail = "Started before Burst's certificate was in Claude Code's CA bundle, so every request fails with UNABLE_TO_VERIFY_LEAF_SIGNATURE: " +
		strings.Join(names, ", ") + ". Restart each one: type /exit in it, then run claude --continue in the same folder. Quitting Ghostty Dock is not enough: it keeps its sessions running."
	return title, detail
}

// untrustedSessions names the running Claude Code sessions that do not
// trust Burst's CA, by their folder, while the redirect is in place.
func untrustedSessions(cfg config.Config) []string {
	if h, err := os.ReadFile("/etc/hosts"); err != nil || !config.HostsRedirectActive(h, cfg.Intercept.Host) {
		return nil
	}
	caPEM, err := os.ReadFile(filepath.Join(cfg.Intercept.CADir, "ca-cert.pem"))
	if err != nil {
		return nil
	}
	pids := sessionsNotTrusting(cfg.Intercept.CABundle, caPEM)
	if len(pids) == 0 {
		return nil
	}
	folders := sessionFolders(pids)
	var names []string
	for _, pid := range pids {
		name := folders[pid]
		if name == "" {
			name = "pid " + pid
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// sessionFolders maps each pid to the base name of its working folder, from
// one lsof call. A variable so tests never see this Mac's processes.
var sessionFolders = func(pids []string) map[string]string {
	out, _ := exec.Command("lsof", "-a", "-d", "cwd", "-Fpn", "-p", strings.Join(pids, ",")).Output()
	return parseLsofCwd(string(out))
}

// parseLsofCwd reads lsof -Fpn output: a p line per process, then its n line.
func parseLsofCwd(out string) map[string]string {
	m := map[string]string{}
	pid := ""
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "p"):
			pid = line[1:]
		case strings.HasPrefix(line, "n") && pid != "":
			m[pid] = filepath.Base(line[1:])
		}
	}
	return m
}
