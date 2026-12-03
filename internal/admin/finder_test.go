package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// finderRig gives each test a temporary HOME and stubs everything that
// ignores HOME: pbs refreshes the real Services menu whatever HOME says.
type finderRig struct {
	home      string
	refreshes int
}

func newFinderRig(t *testing.T, ghostty bool) *finderRig {
	t.Helper()
	r := &finderRig{home: t.TempDir()}
	t.Setenv("HOME", r.home)
	oldR, oldG, oldT := refreshServices, ghosttyInstalled, toolOnPath
	refreshServices = func() error { r.refreshes++; return nil }
	ghosttyInstalled = func() bool { return ghostty }
	toolOnPath = func(tool string) bool { return tool == "claude" }
	t.Cleanup(func() { refreshServices, ghosttyInstalled, toolOnPath = oldR, oldG, oldT })
	return r
}

func (r *finderRig) workflow(name string) string {
	return filepath.Join(r.home, "Library", "Services", name+".workflow", "Contents", "document.wflow")
}

func (r *finderRig) launcher(name string) string {
	return filepath.Join(r.home, ".local", "bin", name)
}

func TestFinderInstallWritesBothShortcutsAndTheirLaunchers(t *testing.T) {
	r := newFinderRig(t, true)
	done, err := installFinderShortcuts(false)
	if err != nil {
		t.Fatal(err)
	}
	if r.refreshes != 1 {
		t.Fatalf("Services menu refreshed %d times, want 1 (stub not called means the real pbs was)", r.refreshes)
	}
	for _, f := range finderShortcuts {
		doc, err := os.ReadFile(r.workflow(f.Name))
		if err != nil {
			t.Fatalf("%s: %v (done: %q)", f.Name, err, done)
		}
		if !strings.Contains(string(doc), `-e "`+r.launcher(f.launcher)+`" "$folder" &amp;`) {
			t.Errorf("%s does not run its launcher, XML-escaped:\n%s", f.Name, doc)
		}
		// Ghostty Dock's opener, when installed, puts the session in a tab of
		// the shared Ghostty instead of starting another Ghostty app.
		if !strings.Contains(string(doc), `"$HOME/.local/bin/ghostty-dock-open" "`+r.launcher(f.launcher)+`" "$folder" &amp;`) {
			t.Errorf("%s does not prefer the Ghostty Dock opener:\n%s", f.Name, doc)
		}
		info, _ := os.ReadFile(filepath.Join(filepath.Dir(r.workflow(f.Name)), "Info.plist"))
		if !strings.Contains(string(info), "<string>"+f.Name+"</string>") || !strings.Contains(string(info), "public.folder") {
			t.Errorf("%s Info.plist lacks its menu item or folder type:\n%s", f.Name, info)
		}
		st, err := os.Stat(r.launcher(f.launcher))
		if err != nil || st.Mode()&0o111 == 0 {
			t.Errorf("%s launcher missing or not executable: %v", f.Name, err)
		}
		if runtime.GOOS == "darwin" {
			for _, p := range []string{r.workflow(f.Name), filepath.Join(filepath.Dir(r.workflow(f.Name)), "Info.plist")} {
				if out, err := exec.Command("plutil", "-lint", p).CombinedOutput(); err != nil {
					t.Errorf("plutil rejects %s: %s", p, out)
				}
			}
		}
	}
	if joined := strings.Join(done, "\n"); !strings.Contains(joined, "opencode is not installed") {
		t.Errorf("a missing tool must be mentioned: %q", done)
	}
	v := readFinder()
	for _, s := range v.Shortcuts {
		if !s.Installed || !s.Ours || !s.Launcher {
			t.Errorf("status after install: %+v", s)
		}
	}
}

// The check the user asked for: a second Install finds both there and
// changes nothing, not even the Services menu.
func TestFinderInstallIsANoOpWhenAlreadyThere(t *testing.T) {
	r := newFinderRig(t, true)
	if _, err := installFinderShortcuts(false); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(r.workflow(finderShortcuts[0].Name))
	r.refreshes = 0
	done, err := installFinderShortcuts(false)
	if err != nil {
		t.Fatal(err)
	}
	if r.refreshes != 0 {
		t.Error("nothing changed, so the Services menu must not be refreshed")
	}
	after, _ := os.ReadFile(r.workflow(finderShortcuts[0].Name))
	if !bytes.Equal(before, after) {
		t.Error("an installed shortcut was rewritten")
	}
	for _, d := range done {
		if !strings.Contains(d, "already installed") {
			t.Errorf("want every line to say already installed, got %q", done)
		}
	}
}

// The usage panel patches the Claude launcher in place. Installing must
// keep an existing launcher byte for byte, or it silently undoes that.
func TestFinderInstallKeepsAnExistingLauncher(t *testing.T) {
	r := newFinderRig(t, true)
	patched := []byte("#!/bin/bash\n# patched by claude-panel-setup.sh\ncaffeinate -i \"$CLAUDE\" --session-id \"$PIN_SID\"\n")
	os.MkdirAll(filepath.Dir(r.launcher("ghostty-claude-launcher")), 0o755)
	if err := os.WriteFile(r.launcher("ghostty-claude-launcher"), patched, 0o755); err != nil {
		t.Fatal(err)
	}
	done, err := installFinderShortcuts(true)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(r.launcher("ghostty-claude-launcher"))
	if !bytes.Equal(got, patched) {
		t.Fatalf("existing launcher overwritten:\n%s", got)
	}
	if !strings.Contains(done[0], "kept the existing launcher") {
		t.Errorf("done = %q", done)
	}
}

// A freshly written Claude launcher has no panel patch; with the panel
// installed, say how to add it.
func TestFinderInstallSaysToReinstallThePanelForANewLauncher(t *testing.T) {
	newFinderRig(t, true)
	done, err := installFinderShortcuts(true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(done[0], "Reinstall / update on the usage panel") {
		t.Errorf("done = %q", done)
	}
}

// The embedded Claude launcher must keep the shape the panel's patch
// expects: a final line running "$CLAUDE", with its comment above it.
func TestEmbeddedClaudeLauncherMatchesThePanelPatch(t *testing.T) {
	lines := strings.Split(strings.TrimRight(string(claudeLauncher), "\n"), "\n")
	last := lines[len(lines)-1]
	if !strings.Contains(last, `"$CLAUDE"`) {
		t.Fatalf("last line %q does not run \"$CLAUDE\"; claude-panel-setup.sh could not pin --session-id", last)
	}
	for _, b := range [][]byte{claudeLauncher, opencodeLauncher, plainLauncher("codex", "codex", "Codex", "", "--x")} {
		if !bytes.HasPrefix(b, []byte("#!/bin/bash\n")) {
			t.Error("launcher must start with #!/bin/bash")
		}
	}
	if runtime.GOOS == "darwin" {
		for name, b := range map[string][]byte{"claude": claudeLauncher, "opencode": opencodeLauncher} {
			cmd := exec.Command("bash", "-n")
			cmd.Stdin = bytes.NewReader(b)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s launcher does not parse: %s", name, out)
			}
		}
	}
}

func TestFinderInstallRefusesWithoutGhostty(t *testing.T) {
	r := newFinderRig(t, false)
	if _, err := installFinderShortcuts(false); err == nil || !strings.Contains(err.Error(), "Ghostty") {
		t.Fatalf("err = %v, want a Ghostty error", err)
	}
	if _, err := os.Stat(filepath.Join(r.home, "Library", "Services")); err == nil {
		t.Fatal("nothing may be written without Ghostty")
	}
}

// Remove deletes our shortcuts, leaves the launchers, and never touches a
// shortcut of the same name that runs something else.
func TestFinderRemove(t *testing.T) {
	r := newFinderRig(t, true)
	// Someone else's "Launch OpenCode in Ghostty".
	foreign := r.workflow("Launch OpenCode in Ghostty")
	os.MkdirAll(filepath.Dir(foreign), 0o755)
	os.WriteFile(foreign, []byte("<plist>runs /somewhere/else</plist>"), 0o644)

	if _, err := installFinderShortcuts(false); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(foreign); string(got) != "<plist>runs /somewhere/else</plist>" {
		t.Fatal("install overwrote a shortcut it did not make")
	}
	r.refreshes = 0
	done, err := removeFinderShortcuts()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(filepath.Dir(r.workflow("Launch Claude Code in Ghostty")))); !os.IsNotExist(err) {
		t.Error("our Claude shortcut was not removed")
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Error("a shortcut not made here was removed")
	}
	if _, err := os.Stat(r.launcher("ghostty-claude-launcher")); err != nil {
		t.Error("the launcher must stay")
	}
	if r.refreshes != 1 {
		t.Errorf("refreshes = %d, want 1", r.refreshes)
	}
	if j := strings.Join(done, "\n"); !strings.Contains(j, "removed") || !strings.Contains(j, "left in place") {
		t.Errorf("done = %q", done)
	}
	v := readFinder()
	for _, st := range v.Shortcuts {
		if foreign := st.Key == "opencode"; st.Installed != foreign || st.Ours {
			t.Errorf("status after remove: %s installed=%v ours=%v", st.Key, st.Installed, st.Ours)
		}
	}
}

func TestFinderEndpoints(t *testing.T) {
	newFinderRig(t, true)
	s := newTestServer(t)
	// newTestServer sets its own HOME; point it back at the rig's stubs'
	// view by reading whatever HOME is now.
	h := s.Handler()
	do := func(method, path, body string, hdr bool) *httptest.ResponseRecorder {
		req := localRequest(method, "http://x"+path, strings.NewReader(body))
		req.Host = "127.0.0.1:7788"
		if hdr {
			req.Header.Set("X-Claude-Burst-Admin", "1")
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	if rr := do("POST", "/api/finder-install", `{"action":"install"}`, false); rr.Code == http.StatusOK {
		t.Fatal("install without the admin header must be refused")
	}
	if rr := do("POST", "/api/finder-install", `{"action":"nuke"}`, true); rr.Code != http.StatusBadRequest {
		t.Fatalf("unknown action: %d", rr.Code)
	}
	rr := do("POST", "/api/finder-install", `{"action":"install"}`, true)
	if rr.Code != http.StatusOK {
		t.Fatalf("install: %d %s", rr.Code, rr.Body.String())
	}
	rr = do("GET", "/api/finder", "", false)
	var v finderView
	if err := json.Unmarshal(rr.Body.Bytes(), &v); err != nil || len(v.Shortcuts) != len(finderShortcuts) || !v.Shortcuts[0].Installed {
		t.Fatalf("GET /api/finder = %s (%v)", rr.Body.String(), err)
	}
}

// The buttons reflect what is there: Install disabled once everything is
// installed, labelled for a partial install, Remove disabled with nothing
// of ours to remove.
func TestFinderButtonsReflectWhatIsInstalled(t *testing.T) {
	type btn struct {
		Disabled bool   `json:"disabled"`
		Text     string `json:"textContent"`
	}
	var got map[string]map[string]btn
	sc := func(inst, ours bool) string {
		return fmt.Sprintf(`{name:"n",tool:"claude",tool_found:true,installed:%v,ours:%v}`, inst, ours)
	}
	runPageJS(t, []string{"renderFinder"}, fmt.Sprintf(`
const els = {}; const $ = id => (els[id] = els[id] || {});
let finderState; const setDot = () => {};
const finderPick = {}; const finderTicked = x => finderPick[x.key] ?? (x.installed || x.tool_found);
const run = st => { for (const k in els) delete els[k]; finderState = st; renderFinder();
  return {install: els.finderInstall, remove: els.finderRemove}; };
out({
  none: run({ghostty: true, shortcuts: [%s, %s]}),
  some: run({ghostty: true, shortcuts: [%s, %s]}),
  all: run({ghostty: true, shortcuts: [%s, %s]}),
  foreign: run({ghostty: true, shortcuts: [%s, %s]}),
  noGhostty: run({ghostty: false, shortcuts: [%s, %s]}),
});`, sc(false, false), sc(false, false), sc(true, true), sc(false, false), sc(true, true), sc(true, true),
		sc(true, false), sc(true, false), sc(false, false), sc(false, false)), &got)

	if b := got["none"]; b["install"].Disabled || !strings.Contains(b["install"].Text, "Install Finder shortcuts") || !b["remove"].Disabled {
		t.Errorf("none installed: %+v", b)
	}
	if b := got["some"]; b["install"].Disabled || !strings.Contains(b["install"].Text, "missing one (1)") || b["remove"].Disabled {
		t.Errorf("one installed: %+v", b)
	}
	// Install is never disabled: running it again only adds what is missing,
	// and without Ghostty the server answers with why it cannot.
	if b := got["all"]; b["install"].Disabled || !strings.Contains(b["install"].Text, "Installed: run again") || b["remove"].Disabled {
		t.Errorf("all installed: %+v", b)
	}
	if b := got["foreign"]; b["install"].Disabled || !b["remove"].Disabled {
		t.Errorf("installed but not ours: install can run again, nothing to remove: %+v", b)
	}
	if b := got["noGhostty"]; b["install"].Disabled {
		t.Errorf("no Ghostty: install still runs and the server says why it cannot: %+v", b)
	}
}

// Only the ticked shortcuts are installed or removed, and each generated
// launcher is a script bash accepts that runs its own tool.
func TestFinderInstallsAndRemovesOnlyTheTickedShortcuts(t *testing.T) {
	r := newFinderRig(t, true)
	if _, err := installFinderShortcuts(false, "omc", "claude-continue"); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"omc": true, "claude-continue": true}
	for _, st := range readFinder().Shortcuts {
		if st.Installed != want[st.Key] {
			t.Errorf("%s installed = %v, want %v", st.Key, st.Installed, want[st.Key])
		}
	}
	for _, name := range []string{"ghostty-omc-launcher", "ghostty-claude-continue-launcher"} {
		if out, err := exec.Command("bash", "-n", r.launcher(name)).CombinedOutput(); err != nil {
			t.Errorf("bash rejects %s: %s", name, out)
		}
	}
	if _, err := removeFinderShortcuts("omc"); err != nil {
		t.Fatal(err)
	}
	for _, st := range readFinder().Shortcuts {
		if st.Installed != (st.Key == "claude-continue") {
			t.Errorf("after removing omc alone, %s installed = %v", st.Key, st.Installed)
		}
	}

	s := newTestServer(t)
	for body, code := range map[string]int{`{"action":"install","keys":["nope"]}`: http.StatusBadRequest, `{"action":"install","keys":[]}`: http.StatusBadRequest} {
		if rr := mutate(t, s, "/api/finder-install", body); rr.Code != code {
			t.Errorf("%s: status=%d, want %d", body, rr.Code, code)
		}
	}
}

// A row starts ticked when it is installed or its tool is here, and the
// buttons count the ticked rows only.
func TestFinderTicksDecideWhatTheButtonsDo(t *testing.T) {
	var got struct {
		HTML    string   `json:"html"`
		Install string   `json:"install"`
		Keys    []string `json:"keys"`
		After   []string `json:"after"`
	}
	runPageJS(t, []string{"renderFinder"}, `
const els = {}; const $ = id => (els[id] = els[id] || {});
const setDot = () => {};
const finderPick = {};
const finderTicked = x => finderPick[x.key] ?? (x.installed || x.tool_found);
const finderKeys = () => finderState.shortcuts.filter(finderTicked).map(x => x.key);
let finderState = {ghostty: true, shortcuts: [
  {key:"claude", name:"A", tool:"claude", tool_found:true, installed:true, ours:true},
  {key:"omc", name:"B", tool:"omc", tool_found:true, installed:false},
  {key:"codex", name:"C", tool:"codex", tool_found:false, installed:false}]};
renderFinder();
const first = {html: els.finderStatus.innerHTML, install: els.finderInstall.textContent, keys: finderKeys()};
finderPick.codex = true; finderPick.claude = false; renderFinder();
out({...first, after: finderKeys()});`, &got)
	if strings.Count(got.HTML, `type="checkbox"`) != 3 || strings.Count(got.HTML, " checked") != 2 {
		t.Errorf("want three ticks, two of them on: %s", got.HTML)
	}
	if !strings.Contains(got.Install, "missing one (1)") || strings.Join(got.Keys, ",") != "claude,omc" {
		t.Errorf("install=%q keys=%v", got.Install, got.Keys)
	}
	if strings.Join(got.After, ",") != "omc,codex" {
		t.Errorf("after ticking codex and unticking claude: %v", got.After)
	}
}

// runLauncher runs a launcher as Ghostty would, with stand-ins for the tool
// and for caffeinate, and returns the command line the tool was started
// with. The real ones would open Claude Code and hold the Mac awake.
func (r *finderRig) runLauncher(t *testing.T, launcher, tool, folder string) string {
	t.Helper()
	bin := filepath.Join(r.home, "fakebin")
	os.MkdirAll(bin, 0o755)
	ran := filepath.Join(r.home, "ran")
	os.Remove(ran)
	os.WriteFile(filepath.Join(bin, "caffeinate"), []byte("#!/bin/bash\nshift\nprintf '%s|%s\\n' \"$PWD\" \"$*\" > \""+ran+"\"\n"), 0o755)
	if tool != "" {
		os.WriteFile(filepath.Join(r.home, ".local", "bin", tool), []byte("#!/bin/bash\n"), 0o755)
	}
	cmd := exec.Command("/bin/bash", r.launcher(launcher), folder)
	cmd.Env = []string{"HOME=" + r.home, "PATH=" + bin + ":/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v: %s", launcher, err, out)
	}
	b, err := os.ReadFile(ran)
	if err != nil {
		t.Fatalf("%s did not start its tool through the stand-in caffeinate: %v", launcher, err)
	}
	return strings.TrimSpace(string(b))
}

// conversationIn gives folder a conversation, where Claude Code keeps one.
func (r *finderRig) conversationIn(t *testing.T, folder string) {
	t.Helper()
	name := regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(folder, "-")
	dir := filepath.Join(r.home, ".claude", "projects", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "0a1b.jsonl"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// "Continue last" in a folder with no conversation starts a new session:
// claude --continue there says there is none and exits, and the window with
// it. The bypass tick still applies, and a folder with one is continued.
func TestFinderContinueStartsANewSessionWhereThereIsNoConversation(t *testing.T) {
	r := newFinderRig(t, true)
	if _, err := installFinderShortcuts(false, "claude-continue"); err != nil {
		t.Fatal(err)
	}
	folder, _ := filepath.EvalSymlinks(t.TempDir())
	tool := filepath.Join(r.home, ".local", "bin")
	if got, want := r.runLauncher(t, "ghostty-claude-continue-launcher", "claude", folder), folder+"|"+tool+"/claude"; got != want {
		t.Fatalf("no conversation: ran %q, want %q", got, want)
	}
	if _, err := setFinderBypass("claude-continue", true); err != nil {
		t.Fatal(err)
	}
	if got, want := r.runLauncher(t, "ghostty-claude-continue-launcher", "claude", folder), folder+"|"+tool+"/claude --dangerously-skip-permissions"; got != want {
		t.Fatalf("no conversation, ticked: ran %q, want %q", got, want)
	}
	// A folder Claude Code has seen and holds no conversation of (its
	// memory only) is still a new session.
	os.MkdirAll(filepath.Join(r.home, ".claude", "projects", regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(folder, "-"), "memory"), 0o755)
	if got := r.runLauncher(t, "ghostty-claude-continue-launcher", "claude", folder); !strings.HasSuffix(got, "/claude --dangerously-skip-permissions") {
		t.Fatalf("memory only: ran %q", got)
	}
	r.conversationIn(t, folder)
	if got, want := r.runLauncher(t, "ghostty-claude-continue-launcher", "claude", folder), folder+"|"+tool+"/claude --continue --dangerously-skip-permissions"; got != want {
		t.Fatalf("with a conversation: ran %q, want %q", got, want)
	}
}

// "Pick a session" in a folder with no conversation offers a new session,
// which Return (or no terminal to ask on) starts: claude --resume there says
// there is none and exits, and the window with it. A folder with one gets
// the picker.
func TestFinderResumeStartsANewSessionWhereThereIsNoConversation(t *testing.T) {
	r := newFinderRig(t, true)
	if _, err := installFinderShortcuts(false, "claude-resume"); err != nil {
		t.Fatal(err)
	}
	folder, _ := filepath.EvalSymlinks(t.TempDir())
	tool := filepath.Join(r.home, ".local", "bin")
	if got, want := r.runLauncher(t, "ghostty-claude-resume-launcher", "claude", folder), folder+"|"+tool+"/claude"; got != want {
		t.Fatalf("no conversation: ran %q, want %q", got, want)
	}
	out, _ := exec.Command("/bin/bash", "-c", "grep -c 'Start a new Claude Code session here instead' "+r.launcher("ghostty-claude-resume-launcher")).Output()
	if strings.TrimSpace(string(out)) != "1" {
		t.Fatalf("the launcher does not ask before starting a new session")
	}
	r.conversationIn(t, folder)
	if got, want := r.runLauncher(t, "ghostty-claude-resume-launcher", "claude", folder), folder+"|"+tool+"/claude --resume"; got != want {
		t.Fatalf("with a conversation: ran %q, want %q", got, want)
	}
}

// Where Claude Code itself finds nothing to continue (transcripts that hold
// no conversation) and exits at once, the launcher asks, and y starts a new
// session; n leaves it. A run that went on for a while is not second-guessed.
func TestFinderContinueOffersANewSessionWhenClaudeFindsNone(t *testing.T) {
	r := newFinderRig(t, true)
	if _, err := installFinderShortcuts(false, "claude-continue"); err != nil {
		t.Fatal(err)
	}
	folder, _ := filepath.EvalSymlinks(t.TempDir())
	r.conversationIn(t, folder)
	bin := filepath.Join(r.home, "fakebin")
	os.MkdirAll(bin, 0o755)
	os.WriteFile(filepath.Join(r.home, ".local", "bin", "claude"), []byte("#!/bin/bash\n"), 0o755)
	ran := filepath.Join(r.home, "ran")
	// Claude Code with --continue says there is nothing and fails.
	os.WriteFile(filepath.Join(bin, "caffeinate"), []byte("#!/bin/bash\nshift\nprintf '%s\\n' \"$*\" >> \""+ran+"\"\ncase \" $* \" in *' --continue '*) exit 1 ;; esac\n"), 0o755)
	run := func(answer string) string {
		os.Remove(ran)
		cmd := exec.Command("/bin/bash", r.launcher("ghostty-claude-continue-launcher"), folder)
		cmd.Env = []string{"HOME=" + r.home, "PATH=" + bin + ":/usr/bin:/bin"}
		cmd.Stdin = strings.NewReader(answer)
		out, _ := cmd.CombinedOutput()
		if !strings.Contains(string(out), "found no session to continue") {
			t.Fatalf("no offer: %s", out)
		}
		b, _ := os.ReadFile(ran)
		return strings.TrimSpace(string(b))
	}
	tool := filepath.Join(r.home, ".local", "bin", "claude")
	if got, want := run("y"), tool+" --continue\n"+tool; got != want {
		t.Fatalf("y: ran %q, want %q", got, want)
	}
	if got, want := run("n"), tool+" --continue"; got != want {
		t.Fatalf("n: ran %q, want %q", got, want)
	}
}

// A launcher 0.20.25 wrote, which always continued, is brought up to date.
func TestFinderContinueLauncherOfAnEarlierVersionIsReplaced(t *testing.T) {
	r := newFinderRig(t, true)
	old := plainLauncher("claude-continue", "claude", "Claude Code", "--continue", claudeBypass)
	os.MkdirAll(filepath.Dir(r.launcher("ghostty-claude-continue-launcher")), 0o755)
	if err := os.WriteFile(r.launcher("ghostty-claude-continue-launcher"), old, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := installFinderShortcuts(false, "claude-continue"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(r.launcher("ghostty-claude-continue-launcher")); !bytes.Equal(b, claudeContinueLauncher) {
		t.Fatalf("the launcher was not brought up to date:\n%s", b)
	}
}

// The bypass tick is read by the launcher when it runs: on adds the tool's
// own flag, off takes it away, with no reinstall, and one row's tick is not
// another's.
func TestFinderBypassTickChangesWhatTheLauncherRuns(t *testing.T) {
	r := newFinderRig(t, true)
	if _, err := installFinderShortcuts(false, "omc", "claude-continue", "claude-resume"); err != nil {
		t.Fatal(err)
	}
	folder, _ := filepath.EvalSymlinks(t.TempDir())
	r.conversationIn(t, folder)
	tool := filepath.Join(r.home, ".local", "bin")
	if got, want := r.runLauncher(t, "ghostty-claude-continue-launcher", "claude", folder), folder+"|"+tool+"/claude --continue"; got != want {
		t.Fatalf("no tick: ran %q, want %q", got, want)
	}
	if got, want := r.runLauncher(t, "ghostty-omc-launcher", "omc", folder), folder+"|"+tool+"/omc"; got != want {
		t.Fatalf("no tick, no arguments: ran %q, want %q", got, want)
	}
	msg, err := setFinderBypass("claude-continue", true)
	if err != nil || !strings.Contains(msg, "--dangerously-skip-permissions") {
		t.Fatalf("%q, %v", msg, err)
	}
	if got, want := r.runLauncher(t, "ghostty-claude-continue-launcher", "claude", folder), folder+"|"+tool+"/claude --continue --dangerously-skip-permissions"; got != want {
		t.Fatalf("ticked: ran %q, want %q", got, want)
	}
	if got := r.runLauncher(t, "ghostty-claude-resume-launcher", "claude", folder); !strings.HasSuffix(got, "/claude --resume") {
		t.Fatalf("another row's tick leaked: %q", got)
	}
	if _, err := setFinderBypass("omc", true); err != nil {
		t.Fatal(err)
	}
	if got := r.runLauncher(t, "ghostty-omc-launcher", "omc", folder); !strings.HasSuffix(got, "/omc --madmax") {
		t.Fatalf("omc ticked: %q", got)
	}
	for _, st := range readFinder().Shortcuts {
		if want := st.Key == "claude-continue" || st.Key == "omc"; st.BypassOn != want {
			t.Errorf("%s bypass_on = %v, want %v", st.Key, st.BypassOn, want)
		}
	}
	if _, err := setFinderBypass("claude-continue", false); err != nil {
		t.Fatal(err)
	}
	if got := r.runLauncher(t, "ghostty-claude-continue-launcher", "claude", folder); !strings.HasSuffix(got, "/claude --continue") {
		t.Fatalf("unticked: %q", got)
	}
	if got := r.runLauncher(t, "ghostty-omc-launcher", "omc", folder); !strings.HasSuffix(got, "/omc --madmax") {
		t.Fatalf("unticking one row cleared another: %q", got)
	}
	// Rows with no such option, and unknown rows, are refused.
	for _, k := range []string{"claude", "opencode", "ghostty", "nope"} {
		if _, err := setFinderBypass(k, true); err == nil {
			t.Errorf("%s: want a refusal", k)
		}
	}
}

// The keep-awake options are read by the launcher when it runs: awake with
// no options file (no usage panel), the screen kept on when that is ticked,
// and no caffeinate at all when keep-awake is turned off.
func TestFinderLaunchersFollowTheKeepAwakeOptions(t *testing.T) {
	r := newFinderRig(t, true)
	if _, err := installFinderShortcuts(false, "codex", "opencode"); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(r.home, "fakebin")
	os.MkdirAll(bin, 0o755)
	ran := filepath.Join(r.home, "ran")
	os.WriteFile(filepath.Join(bin, "caffeinate"), []byte("#!/bin/bash\nprintf 'caffeinate %s\\n' \"$1\" > \""+ran+"\"\n"), 0o755)
	for _, tool := range []string{"codex", "opencode"} {
		os.WriteFile(filepath.Join(r.home, ".local", "bin", tool), []byte("#!/bin/bash\necho direct > \""+ran+"\"\n"), 0o755)
	}
	opts := filepath.Join(r.home, ".config", "claude-panel", "options")
	os.MkdirAll(filepath.Dir(opts), 0o755)
	run := func(launcher string) string {
		t.Helper()
		os.Remove(ran)
		cmd := exec.Command("/bin/bash", r.launcher(launcher), t.TempDir())
		cmd.Env = []string{"HOME=" + r.home, "PATH=" + bin + ":/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", launcher, err, out)
		}
		b, _ := os.ReadFile(ran)
		return strings.TrimSpace(string(b))
	}
	for _, l := range []string{"ghostty-codex-launcher", "ghostty-opencode-launcher"} {
		os.Remove(opts)
		if got := run(l); got != "caffeinate -i" {
			t.Errorf("%s, no options file: %q, want caffeinate -i", l, got)
		}
		os.WriteFile(opts, []byte("CLAUDE_PANEL_CAFFEINATE=true\nCLAUDE_PANEL_KEEP_SCREEN_ON=false\n"), 0o644)
		if got := run(l); got != "caffeinate -i" {
			t.Errorf("%s, awake on: %q, want caffeinate -i", l, got)
		}
		os.WriteFile(opts, []byte("CLAUDE_PANEL_CAFFEINATE=true\nCLAUDE_PANEL_KEEP_SCREEN_ON=true\n"), 0o644)
		if got := run(l); got != "caffeinate -di" {
			t.Errorf("%s, screen on: %q, want caffeinate -di", l, got)
		}
		os.WriteFile(opts, []byte("CLAUDE_PANEL_CAFFEINATE=false\nCLAUDE_PANEL_KEEP_SCREEN_ON=true\n"), 0o644)
		if got := run(l); got != "direct" {
			t.Errorf("%s, awake off: %q, want the tool started as it is", l, got)
		}
	}
}

// A launcher an earlier version wrote always ran caffeinate -i. Untouched,
// it is brought up to date so it reads the options; changed by hand, it is
// left alone.
func TestLaunchersFromBeforeTheKeepAwakeOptionsAreBroughtUpToDate(t *testing.T) {
	r := newFinderRig(t, true)
	os.MkdirAll(filepath.Join(r.home, ".local", "bin"), 0o755)
	os.WriteFile(r.launcher("ghostty-claude-resume-launcher"), plainLauncherV2("claude-resume", "claude", "Claude Code", "--resume", claudeBypass), 0o755)
	os.WriteFile(r.launcher("ghostty-opencode-launcher"), opencodeLauncherV1, 0o755)
	mine := []byte("#!/bin/bash\nexec my-own-codex\n")
	os.WriteFile(r.launcher("ghostty-codex-launcher"), mine, 0o755)
	patched := []byte("#!/bin/bash\n# patched by claude-panel-setup.sh\ncaffeinate -i \"$CLAUDE\" --session-id \"$PIN_SID\"\n")
	os.WriteFile(r.launcher("ghostty-claude-launcher"), patched, 0o755)
	refreshLaunchers()
	for _, l := range []string{"ghostty-claude-resume-launcher", "ghostty-opencode-launcher"} {
		if b, _ := os.ReadFile(r.launcher(l)); !bytes.Contains(b, []byte("CLAUDE_PANEL_KEEP_SCREEN_ON")) {
			t.Errorf("%s was not brought up to date", l)
		}
	}
	if b, _ := os.ReadFile(r.launcher("ghostty-codex-launcher")); !bytes.Equal(b, mine) {
		t.Error("a launcher changed by hand must be left alone")
	}
	if b, _ := os.ReadFile(r.launcher("ghostty-claude-launcher")); !bytes.Equal(b, patched) {
		t.Error("the Claude launcher is the usage panel's to patch")
	}
}

// A launcher 0.19.2 wrote does not read the tick. Untouched, it is brought
// up to date; changed by hand, it is somebody's: left alone, and the tick
// says it cannot work rather than pretending.
func TestFinderBypassAndLaunchersFromBeforeTheTick(t *testing.T) {
	r := newFinderRig(t, true)
	os.MkdirAll(filepath.Join(r.home, ".local", "bin"), 0o755)
	old := plainLauncherV1("omc", "OMC (oh-my-claudecode)", "")
	os.WriteFile(r.launcher("ghostty-omc-launcher"), old, 0o755)
	mine := []byte("#!/bin/bash\nexec my-own-codex\n")
	os.WriteFile(r.launcher("ghostty-codex-launcher"), mine, 0o755)
	for _, st := range readFinder().Shortcuts {
		if st.Key == "omc" && !st.BypassOK {
			t.Error("an untouched 0.19.2 launcher can be brought up to date, so its tick works")
		}
		if st.Key == "codex" && st.BypassOK {
			t.Error("a launcher changed by hand does not read the tick")
		}
	}
	if _, err := setFinderBypass("omc", true); err != nil {
		t.Fatal(err)
	}
	folder, _ := filepath.EvalSymlinks(t.TempDir())
	if got := r.runLauncher(t, "ghostty-omc-launcher", "omc", folder); !strings.HasSuffix(got, "/omc --madmax") {
		t.Fatalf("the old launcher was not brought up to date: %q", got)
	}
	if _, err := setFinderBypass("codex", true); err == nil || !strings.Contains(err.Error(), "changed by hand") {
		t.Fatalf("want a refusal that says why, got %v", err)
	}
	if b, _ := os.ReadFile(r.launcher("ghostty-codex-launcher")); string(b) != string(mine) {
		t.Fatal("a launcher changed by hand was overwritten")
	}
	if readFinderBypass()["codex"] {
		t.Fatal("a refused tick was saved")
	}
}

// "Open Ghostty here" needs no tool and starts the user's shell in the folder.
func TestFinderPlainTerminalShortcut(t *testing.T) {
	r := newFinderRig(t, true)
	done, err := installFinderShortcuts(false, "ghostty")
	if err != nil || strings.Contains(strings.Join(done, "\n"), "not installed") {
		t.Fatalf("%q, %v", done, err)
	}
	folder, _ := filepath.EvalSymlinks(t.TempDir())
	sh := filepath.Join(r.home, "sh")
	os.WriteFile(sh, []byte("#!/bin/bash\nprintf '%s|%s' \"$PWD\" \"$*\" > \"$HOME/ran\"\n"), 0o755)
	cmd := exec.Command("/bin/bash", r.launcher("ghostty-here-launcher"), folder)
	cmd.Env = []string{"HOME=" + r.home, "PATH=/usr/bin:/bin", "SHELL=" + sh}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(r.home, "ran")); string(b) != folder+"|-l" {
		t.Fatalf("ran %q, want a login shell in %s", b, folder)
	}
	// omc interop is no use without Codex, and says which one is missing.
	for _, st := range readFinder().Shortcuts {
		if st.Key == "omc-interop" && (st.ToolFound || st.Missing != "omc") {
			t.Errorf("omc-interop: %+v", st.finderStatusBrief())
		}
		if st.Key == "ghostty" && !st.ToolFound {
			t.Error("a plain terminal needs no tool")
		}
	}
}

func (st finderStatus) finderStatusBrief() string {
	return st.Key + " found=" + map[bool]string{true: "yes", false: "no"}[st.ToolFound] + " missing=" + st.Missing
}

// The dashboard has one row per tool: every shortcut names its row and its
// tick, and no two ticks on a row read the same.
func TestEveryFinderShortcutHasARowAndATick(t *testing.T) {
	seen := map[string]bool{}
	for _, f := range finderShortcuts {
		if f.Group == "" || f.Option == "" {
			t.Errorf("%s: group %q, option %q", f.Key, f.Group, f.Option)
		}
		if seen[f.Group+"|"+f.Option] {
			t.Errorf("%s: a second %q tick on the %q row", f.Key, f.Option, f.Group)
		}
		seen[f.Group+"|"+f.Option] = true
	}
}

// A row's one bypass tick is every shortcut of it that has such a flag: the
// page sends them together, and a launcher that cannot read the tick does
// not stop the others.
func TestFinderBypassTickCoversTheRowsShortcuts(t *testing.T) {
	r := newFinderRig(t, true)
	h := newTestServer(t).Handler()
	t.Setenv("HOME", r.home)
	post := func(body string) *httptest.ResponseRecorder {
		req := localRequest("POST", "http://x/api/finder-install", strings.NewReader(body))
		req.Host = "127.0.0.1:7788"
		req.Header.Set("X-Claude-Burst-Admin", "1")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	on := func() string {
		var keys []string
		for _, st := range readFinder().Shortcuts {
			if st.BypassOn {
				keys = append(keys, st.Key)
			}
		}
		return strings.Join(keys, ",")
	}
	if rr := post(`{"action":"bypass","keys":["claude-continue","claude-resume"],"on":true}`); rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	if got := on(); got != "claude-continue,claude-resume" {
		t.Fatalf("ticked the Claude row: on for %q", got)
	}
	// One of the row's launchers is somebody's own: the other still follows.
	os.MkdirAll(filepath.Join(r.home, ".local", "bin"), 0o755)
	os.WriteFile(r.launcher("ghostty-claude-resume-launcher"), []byte("#!/bin/bash\nexec claude --resume\n"), 0o755)
	if rr := post(`{"action":"bypass","keys":["claude-continue","claude-resume"],"on":false}`); rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	rr := post(`{"action":"bypass","keys":["claude-continue","claude-resume"],"on":true}`)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "changed by hand") {
		t.Fatalf("one launcher cannot read the tick: %d %s", rr.Code, rr.Body.String())
	}
	if got := on(); got != "claude-continue" {
		t.Fatalf("on for %q, want the launcher that reads it alone", got)
	}
	if rr := post(`{"action":"bypass","keys":["claude-resume"],"on":true}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("nothing could be saved: %d %s", rr.Code, rr.Body.String())
	}
	if rr := post(`{"action":"bypass","keys":[],"on":true}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("no shortcuts: %d", rr.Code)
	}
}

// The page draws a row per tool with its shortcuts as ticks on it, and one
// bypass tick for the row that names every shortcut it covers.
func TestFinderRowsAreOnePerTool(t *testing.T) {
	var got struct {
		HTML string `json:"html"`
	}
	runPageJS(t, []string{"renderFinder"}, `
const els = {}; const $ = id => (els[id] = els[id] || {});
const setDot = () => {};
const finderPick = {};
const finderTicked = x => finderPick[x.key] ?? (x.installed || x.tool_found);
let finderState = {ghostty: true, shortcuts: [
  {key:"claude", name:"Launch Claude Code in Ghostty", group:"Launch Claude Code", option:"New session", tool:"claude", tool_found:true, installed:true, ours:true},
  {key:"claude-continue", name:"Continue", group:"Launch Claude Code", option:"Continue last", tool:"claude", tool_found:true, bypass_flag:"--x", bypass_ok:true, bypass_on:true},
  {key:"claude-resume", name:"Resume", group:"Launch Claude Code", option:"Pick a session", tool:"claude", tool_found:true, bypass_flag:"--x", bypass_ok:true},
  {key:"codex", name:"Launch Codex in Ghostty", group:"Launch Codex", option:"New session", tool:"codex", tool_found:false, missing:"codex", bypass_flag:"--y", bypass_ok:true, bypass_on:true},
  {key:"omc", name:"OMC", group:"Launch OMC", option:"New session", tool:"omc", tool_found:true},
  {key:"omc-interop", name:"Interop", group:"Launch OMC", option:"Side by side with Codex", tool:"omc", tool_found:false, missing:"codex"},
  {key:"opencode", name:"Launch OpenCode in Ghostty", group:"Launch OpenCode", option:"New session", tool:"opencode", tool_found:true}]};
renderFinder();
out({html: els.finderStatus.innerHTML});`, &got)
	h := got.HTML
	if n := strings.Count(h, `class="finder-name"`); n != 4 {
		t.Errorf("want four rows, one per tool, got %d: %s", n, h)
	}
	for _, want := range []string{
		"<b>Launch Claude Code</b>", "<b>Launch Codex</b>", "<b>Launch OpenCode</b>",
		`data-finder="claude-resume" checked> Pick a session`,
		// One tick for the two session shortcuts, half on, and saying which.
		`data-finder-bypass="claude-continue,claude-resume" data-mixed> bypass permissions (Continue last, Pick a session)`,
		`data-finder-bypass="codex" checked> bypass permissions</label>`,
		// A tool the whole row lacks is said on the row, one a single
		// shortcut lacks beside that shortcut.
		"<b>Launch Codex</b> <span class=\"hint\"><code>codex</code> is not installed",
		"<b>Launch OMC</b></div>",
		"needs <code>codex</code>",
	} {
		if !strings.Contains(h, want) {
			t.Errorf("missing %q in %s", want, h)
		}
	}
	if n := strings.Count(h, "data-finder-bypass="); n != 2 {
		t.Errorf("want a bypass tick on the Claude and Codex rows only, got %d", n)
	}
}

// Codex and OpenCode have a shortcut for their last session too: Codex's
// takes the row's bypass tick, and OpenCode's is its own launcher, usage
// panel and all, with --continue.
func TestFinderContinuesTheLastCodexAndOpenCodeSession(t *testing.T) {
	r := newFinderRig(t, true)
	if _, err := installFinderShortcuts(false, "codex-continue", "opencode-continue"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Continue last Codex session in Ghostty", "Continue last OpenCode session in Ghostty"} {
		if _, err := os.Stat(r.workflow(name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	folder, _ := filepath.EvalSymlinks(t.TempDir())
	if got := r.runLauncher(t, "ghostty-codex-continue-launcher", "codex", folder); !strings.HasSuffix(got, "/codex resume --last") || !strings.HasPrefix(got, folder+"|") {
		t.Errorf("codex: ran %q", got)
	}
	if _, err := setFinderBypass("codex-continue", true); err != nil {
		t.Fatal(err)
	}
	if got := r.runLauncher(t, "ghostty-codex-continue-launcher", "codex", folder); !strings.HasSuffix(got, "/codex resume --last "+codexBypass) {
		t.Errorf("codex with the bypass tick: ran %q", got)
	}
	if got := r.runLauncher(t, "ghostty-opencode-continue-launcher", "opencode", folder); !strings.HasSuffix(got, "/opencode --continue") || !strings.HasPrefix(got, folder+"|") {
		t.Errorf("opencode: ran %q", got)
	}
	if bytes.Equal(opencodeContinueLauncher, opencodeLauncher) || !bytes.Contains(opencodeContinueLauncher, []byte("opencode-panel-launch.sh")) {
		t.Error("the continue launcher is the OpenCode launcher with --continue, usage panel included")
	}
}
