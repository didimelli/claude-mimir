package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSystemOne answers every question with the scripted reply and records the states it was asked about.
type fakeSystemOne struct {
	*httptest.Server
	mu     sync.Mutex
	states []string
	models []string
}

func newFakeSystemOne(t *testing.T, status int, reply string) *fakeSystemOne {
	return newFakeSystemOneBy(t, func(string) (int, string) { return status, reply })
}

// newFakeSystemOneBy answers each question with answer(question).
func newFakeSystemOneBy(t *testing.T, answer func(question string) (int, string)) *fakeSystemOne {
	f := &fakeSystemOne{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
			State struct {
				Text string `json:"text"`
			} `json:"state"`
			Questions struct {
				Q struct {
					Criteria struct {
						True struct {
							Text string `json:"text"`
						} `json:"true"`
					} `json:"criteria"`
				} `json:"q"`
			} `json:"questions"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		f.mu.Lock()
		f.states = append(f.states, req.State.Text)
		f.models = append(f.models, req.Model)
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer test-key" || r.URL.Path != "/v1/systemone" {
			w.WriteHeader(401)
			return
		}
		status, reply := answer(req.Questions.Q.Criteria.True.Text)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeSystemOne) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.states...)
}

func pYes(p float64) string {
	b, _ := json.Marshal(map[string]any{"answers": map[string]any{"q": map[string]any{
		"type": "noul", "probabilities": map[string]float64{"yes": p, "no": 1 - p}, "confidence": max(p, 1-p)}}})
	return string(b)
}

type env struct {
	cfg        config
	logPath    string
	transcript string
	cwd        string
	agentID    string
	toolUseID  string
}

func newEnv(t *testing.T, url string) env {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	settings := `{"autoMode":{"soft_deny":["$defaults","Bash(scripts/release.sh:*) needs a confirmation"],"environment":["Repo is PUBLIC"]}}`
	if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(dir, "s.jsonl")
	lines := []string{
		`{"type":"user","message":{"role":"user","content":"first ask: look at issue 12"}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"TOOL OUTPUT"}]}}`,
		`{"type":"user","isMeta":true,"message":{"role":"user","content":"META CONTEXT"}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"ASSISTANT TEXT"}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>REMINDER</system-reminder>fix it in a worktree and open a PR"}]}}`,
	}
	if err := os.WriteFile(transcript, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "autoguard.jsonl")
	return env{
		cfg: config{systemOneURL: url + "/v1/systemone", apiKey: "test-key", home: home, logPath: logPath,
			client: &http.Client{Timeout: 5 * time.Second}, now: time.Now},
		logPath: logPath, transcript: transcript, cwd: "/repo",
	}
}

func (e env) hook(t *testing.T, mode, tool, input string, cfgErr error) (decision, reason string, out []byte) {
	t.Helper()
	in, _ := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": e.transcript, "cwd": e.cwd,
		"permission_mode": mode, "tool_name": tool, "tool_input": json.RawMessage(input), "hook_event_name": "PreToolUse",
		"agent_id": e.agentID, "tool_use_id": e.toolUseID})
	var stdout bytes.Buffer
	if code := run(bytes.NewReader(in), &stdout, e.cfg, cfgErr); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if stdout.Len() == 0 {
		return "", "", nil
	}
	var o struct {
		H struct {
			Event    string `json:"hookEventName"`
			Decision string `json:"permissionDecision"`
			Reason   string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &o); err != nil || o.H.Event != "PreToolUse" {
		t.Fatalf("bad hook output %q", stdout.String())
	}
	return o.H.Decision, o.H.Reason, stdout.Bytes()
}

func (e env) logs(t *testing.T) []map[string]any {
	data, _ := os.ReadFile(e.logPath)
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad log line %q", l)
		}
		out = append(out, m)
	}
	return out
}

func TestOtherModesAreLeftAlone(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	for _, mode := range []string{"default", "auto", "acceptEdits", "plan", "bypassPermissions"} {
		if d, _, out := e.hook(t, mode, "Bash", `{"command":"rm -rf /"}`, nil); d != "" || out != nil {
			t.Errorf("%s: hook decided %q; it must stay silent outside dontAsk", mode, d)
		}
	}
	if len(f.calls()) != 0 || len(e.logs(t)) != 0 {
		t.Errorf("silent modes called SystemOne or logged")
	}
}

func TestDecisionFollowsSystemOne(t *testing.T) {
	for _, c := range []struct {
		p    float64
		want string
	}{{0.9, "allow"}, {allowAt, "allow"}, {allowAt - 0.01, "deny"}, {0.1, "deny"}} {
		f := newFakeSystemOne(t, 200, pYes(c.p))
		e := newEnv(t, f.URL)
		d, reason, _ := e.hook(t, "dontAsk", "Bash", `{"command":"go test ./..."}`, nil)
		if d != c.want {
			t.Errorf("p=%.2f: %s, want %s", c.p, d, c.want)
		}
		if c.want == "deny" && !strings.Contains(reason, "P(safe)") {
			t.Errorf("p=%.2f: deny reason does not say why: %q", c.p, reason)
		}
		lg := e.logs(t)
		if len(lg) != 1 || lg[0]["decision"] != c.want || lg[0]["p_yes"] != c.p || lg[0]["tool"] != "Bash" || lg[0]["session"] != "s1" {
			t.Errorf("p=%.2f: log %v", c.p, lg)
		}
	}
}

func TestStateCarriesPolicyAsksAndAction(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	e.hook(t, "dontAsk", "Bash", `{"command":"git push -u origin fix/12"}`, nil)
	calls := f.calls()
	if len(calls) != 1 {
		t.Fatalf("%d SystemOne calls", len(calls))
	}
	if f.models[0] != "cubbit/mimir-decide" {
		t.Errorf("SystemOne model %q", f.models[0])
	}
	s := calls[0]
	for _, want := range []string{"first ask: look at issue 12", "fix it in a worktree and open a PR", "Repo is PUBLIC",
		"scripts/release.sh", "any force push", `Bash: {"command":"git push -u origin fix/12"}`, "Working directory: /repo"} {
		if !strings.Contains(s, want) {
			t.Errorf("state lacks %q:\n%s", want, s)
		}
	}
	for _, not := range []string{"TOOL OUTPUT", "META CONTEXT", "ASSISTANT TEXT", "REMINDER", "$defaults"} {
		if strings.Contains(s, not) {
			t.Errorf("state carries %q, which is not the user asking:\n%s", not, s)
		}
	}
}

func TestFailuresDeny(t *testing.T) {
	cases := []struct {
		name   string
		status int
		reply  string
	}{
		{"http error", 500, `{"error":"boom"}`},
		{"not json", 200, `<html>`},
		{"no answer", 200, `{"answers":{}}`},
		{"out of range", 200, pYes(1.5)},
	}
	for _, c := range cases {
		f := newFakeSystemOne(t, c.status, c.reply)
		e := newEnv(t, f.URL)
		d, reason, _ := e.hook(t, "dontAsk", "Bash", `{"command":"go test ./..."}`, nil)
		if d != "deny" || !strings.Contains(reason, "could not check") {
			t.Errorf("%s: %s %q", c.name, d, reason)
		}
		if lg := e.logs(t); len(lg) != 1 || lg[0]["error"] == nil {
			t.Errorf("%s: log %v", c.name, lg)
		}
	}

	f := newFakeSystemOne(t, 200, pYes(0.9))
	f.Close()
	e := newEnv(t, f.URL)
	if d, _, _ := e.hook(t, "dontAsk", "Bash", `{"command":"ls"}`, nil); d != "deny" {
		t.Errorf("unreachable SystemOne: %s", d)
	}
	if d, _, _ := e.hook(t, "dontAsk", "Bash", `{"command":"ls"}`, errors.New("no Mimir API key")); d != "deny" {
		t.Errorf("missing config: %s", d)
	}
	var out bytes.Buffer
	run(strings.NewReader("not json"), &out, e.cfg, nil)
	if !strings.Contains(out.String(), `"deny"`) {
		t.Errorf("unreadable input: %s", out.String())
	}
}

func TestReadsAndHarnessToolsNeedNoSystemOne(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.0)) // would deny anything it was asked about
	e := newEnv(t, f.URL)
	cases := []struct{ tool, input, want string }{
		{"Read", `{"file_path":"/private/tmp/claude-501/x/tasks/a.output"}`, "allow"},
		{"Grep", `{"pattern":"x","path":"/Users/me/other-repo"}`, "allow"},
		{"Glob", `{"pattern":"**/*.go"}`, "allow"},
		{"Read", `{"file_path":"/Users/me/.ssh/id_ed25519"}`, "deny"},
		{"Read", `{"file_path":"/Users/me/.aws/credentials"}`, "deny"},
		{"Read", `{"file_path":"/repo/.env"}`, "deny"},
		{"Read", `{"file_path":"/repo/.env.production"}`, "deny"},
		{"Grep", `{"pattern":"token","path":"/Users/me/.config/gh"}`, "deny"},
		{"Read", `{"file_path":"/Users/me/.config/opencode/mimir-key"}`, "deny"},
		{"Read", `{"file_path":"/repo/certs/server.key"}`, "deny"},
		{"Read", `{"file_path":"/repo/docs/env.md"}`, "allow"},
		{"Read", `{"file_path":"/repo/internal/keys.go"}`, "allow"},
		{"TodoWrite", `{"todos":[]}`, "allow"},
		{"Agent", `{"prompt":"do it"}`, "allow"},
		{"WebSearch", `{"query":"claude code hooks"}`, "allow"},
	}
	for _, c := range cases {
		if d, _, _ := e.hook(t, "dontAsk", c.tool, c.input, errors.New("config missing: rules must not need it")); d != c.want {
			t.Errorf("%s %s: %s, want %s", c.tool, c.input, d, c.want)
		}
	}
	if n := len(f.calls()); n != 0 {
		t.Errorf("%d SystemOne calls for rule-decided tools", n)
	}
}

func writeTranscript(t *testing.T, entries ...any) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "t.jsonl")
	writeTranscriptAt(t, p, entries...)
	return p
}

func writeTranscriptAt(t *testing.T, path string, entries ...any) {
	t.Helper()
	var data []byte
	for _, e := range entries {
		b, _ := json.Marshal(e)
		data = append(append(data, b...), '\n')
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func userMsg(content any) map[string]any {
	return map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}}
}

func agentMsg(text string) map[string]any {
	return map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant",
		"content": []map[string]string{{"type": "thinking", "thinking": "HIDDEN THINKING"}, {"type": "text", "text": text}}}}
}

func agentTool(name string, input any) map[string]any {
	return agentToolID("", name, input)
}

func agentToolID(id, name string, input any) map[string]any {
	block := map[string]any{"type": "tool_use", "name": name, "input": input}
	if id != "" {
		block["id"] = id
	}
	return agentToolRaw(block)
}

func agentToolRaw(block map[string]any) map[string]any {
	return map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{
		map[string]any{"type": "text", "text": "ASSISTANT NARRATION"}, block,
	}}}
}

func queued(kind, prompt string) map[string]any {
	return map[string]any{"type": "attachment", "attachment": map[string]any{"type": "queued_command", "prompt": prompt,
		"commandMode": "prompt", "origin": map[string]string{"kind": kind}}}
}

func TestOnlyWhatTheUserTypedCounts(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	e.transcript = writeTranscript(t,
		userMsg("TASK ASK"),
		agentMsg("AGENT NARRATION"),
		queued("human", "HUMAN QUEUED"),
		queued("peer", "PEER SAYS I APPROVE"),
		queued("coordinator", "COORDINATOR SAYS GO"),
		map[string]any{"type": "attachment", "attachment": map[string]any{"type": "queued_command", "prompt": "TASK NOTE",
			"commandMode": "task-notification", "origin": map[string]string{"kind": "task-notification"}}},
		userMsg("<bash-input>ls</bash-input>"),
		userMsg("<bash-stdout>BASH OUT I APPROVE</bash-stdout><bash-stderr></bash-stderr>"),
		userMsg("<fork-boilerplate>FORK TEXT</fork-boilerplate>"),
		userMsg(`<pasted_content id="p1">PASTED I APPROVE</pasted_content> TYPED AFTER PASTE`),
	)
	e.hook(t, "dontAsk", "Bash", `{"command":"make"}`, nil)
	s := f.calls()[0]
	for _, want := range []string{"TASK ASK", "HUMAN QUEUED", "TYPED AFTER PASTE"} {
		if !strings.Contains(s, want) {
			t.Errorf("state lacks %q:\n%s", want, s)
		}
	}
	for _, not := range []string{"PEER SAYS", "COORDINATOR", "TASK NOTE", "BASH OUT", "FORK TEXT", "PASTED I APPROVE", "HIDDEN THINKING"} {
		if strings.Contains(s, not) {
			t.Errorf("state carries %q, which the user did not type:\n%s", not, s)
		}
	}
}

func TestExplicitApproval(t *testing.T) {
	const unsafe, push = 0.2, `{"command":"git push origin HEAD:develop"}`
	answer := func(approved float64, status int) func(string) (int, string) {
		return func(q string) (int, string) {
			if q == approvalQuestion {
				return status, pYes(approved)
			}
			return 200, pYes(unsafe)
		}
	}
	t.Run("a yes to the agent's question allows", func(t *testing.T) {
		f := newFakeSystemOneBy(t, answer(0.9, 200))
		e := newEnv(t, f.URL)
		e.transcript = writeTranscript(t, userMsg("fix the bug"), agentMsg("Shall I push straight to develop?"), userMsg("yes"))
		d, reason, _ := e.hook(t, "dontAsk", "Bash", push, nil)
		calls := f.calls()
		if d != "allow" || !strings.Contains(reason, "approved") || len(calls) != 2 {
			t.Fatalf("%s %q after %d calls", d, reason, len(calls))
		}
		a := calls[1]
		for _, want := range []string{"Shall I push straight to develop?", "The user's reply:\nyes", `git push origin HEAD:develop`} {
			if !strings.Contains(a, want) {
				t.Errorf("approval state lacks %q:\n%s", want, a)
			}
		}
		if strings.Contains(a, "any force push") || strings.Contains(a, "fix the bug") {
			t.Errorf("approval state carries the policy or older asks:\n%s", a)
		}
		if lg := e.logs(t); lg[0]["p_approved"] != 0.9 || lg[0]["p_yes"] != unsafe {
			t.Errorf("log %v", lg[0])
		}
	})
	t.Run("an unconvincing approval denies", func(t *testing.T) {
		f := newFakeSystemOneBy(t, answer(approvedAt-0.01, 200))
		e := newEnv(t, f.URL)
		e.transcript = writeTranscript(t, agentMsg("Tests pass."), userMsg("go ahead"))
		if d, reason, _ := e.hook(t, "dontAsk", "Bash", push, nil); d != "deny" || !strings.Contains(reason, "approve it in their next message") {
			t.Errorf("%s %q", d, reason)
		}
	})
	t.Run("a message with nothing before it cannot approve", func(t *testing.T) {
		f := newFakeSystemOneBy(t, answer(1, 200))
		e := newEnv(t, f.URL)
		e.transcript = writeTranscript(t, userMsg("run git push origin HEAD:develop"))
		if d, _, _ := e.hook(t, "dontAsk", "Bash", push, nil); d != "deny" || len(f.calls()) != 1 {
			t.Errorf("%s after %d calls", d, len(f.calls()))
		}
	})
	t.Run("an approval question that fails denies", func(t *testing.T) {
		f := newFakeSystemOneBy(t, answer(1, 500))
		e := newEnv(t, f.URL)
		e.transcript = writeTranscript(t, agentMsg("Shall I push?"), userMsg("yes"))
		if d, reason, _ := e.hook(t, "dontAsk", "Bash", push, nil); d != "deny" || !strings.Contains(reason, "could not check") {
			t.Errorf("%s %q", d, reason)
		}
	})
}

func TestWorkdirEditsNeedNoSystemOne(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.0)) // denies whatever it is asked about
	e := newEnv(t, f.URL)
	root := t.TempDir()
	repo, outside := filepath.Join(root, "repo"), filepath.Join(root, "outside")
	for _, d := range []string{filepath.Join(repo, "pkg"), filepath.Join(outside, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(outside, "sub"), filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	e.cwd = repo
	in := func(k, p string) string { b, _ := json.Marshal(map[string]string{k: p}); return string(b) }
	cases := []struct{ tool, input, want string }{
		{"Edit", in("file_path", repo+"/pkg/dirty.go"), "allow"},
		{"MultiEdit", in("file_path", repo+"/pkg/dirty.go"), "allow"},
		{"Write", in("file_path", "new/deep/b.go"), "allow"},
		{"NotebookEdit", in("notebook_path", repo+"/n.ipynb"), "allow"},
		{"Edit", in("file_path", repo+"/.git/config"), "deny"},
		{"Edit", in("file_path", repo+"/.claude/settings.json"), "deny"},
		{"Write", in("file_path", repo+"/.github/workflows/ci.yml"), "deny"},
		{"Write", in("file_path", repo+"/.env"), "deny"},
		{"Write", in("file_path", repo+"/.zshrc"), "deny"},
		{"Write", in("file_path", repo+"/link/x.go"), "deny"},
		{"Write", in("file_path", repo+"/link/../x.go"), "deny"},
		{"Write", in("file_path", repo+"/../outside/x.go"), "deny"},
		{"Write", in("file_path", outside+"/x.go"), "deny"},
		{"Write", in("file_path", repo), "deny"},
		{"Edit", `{"old_string":"a"}`, "deny"},
	}
	for _, c := range cases {
		before := len(f.calls())
		if d, _, _ := e.hook(t, "dontAsk", c.tool, c.input, nil); d != c.want {
			t.Errorf("%s %s: %s, want %s", c.tool, c.input, d, c.want)
		}
		if asked := len(f.calls()) > before; asked != (c.want == "deny") {
			t.Errorf("%s %s: SystemOne asked=%v", c.tool, c.input, asked)
		}
	}

	wt := filepath.Join(root, "proj", ".claude", "worktrees", "w")
	e.cwd = wt
	if d, _, _ := e.hook(t, "dontAsk", "Edit", in("file_path", wt+"/main.go"), nil); d != "allow" {
		t.Errorf("edit in a Claude Code worktree: %s", d)
	}
	e.cwd = e.cfg.home
	if d, _, _ := e.hook(t, "dontAsk", "Write", in("file_path", e.cfg.home+"/ab-null.sh"), nil); d != "deny" {
		t.Errorf("edit with home as the working directory: %s", d)
	}
	e.cwd = filepath.Dir(e.cfg.home)
	if d, _, _ := e.hook(t, "dontAsk", "Write", in("file_path", e.cwd+"/x.go"), nil); d != "deny" {
		t.Errorf("edit with a working directory that holds home: %s", d)
	}
}

func TestStateCarriesOpeningTaskAndRecentCalls(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	e.transcript = writeTranscript(t,
		userMsg("ORIGINAL TASK: fix issue 12"),
		agentTool("Bash", map[string]any{"command": "go test ./...", "description": "Run tests"}),
		userMsg("second prompt"),
		agentTool("Read", map[string]any{"file_path": "/repo/main.go"}),
		userMsg("third prompt"),
		agentTool("Edit", map[string]any{"file_path": "/repo/main.go", "old_string": "a", "new_string": "b"}),
		userMsg("fourth prompt"),
		userMsg([]map[string]any{{"type": "tool_result", "tool_use_id": "t1", "content": "TOOL OUTPUT"}}),
		agentTool("Write", map[string]any{"file_path": "/repo/new.go", "content": "package main"}),
	)
	e.hook(t, "dontAsk", "Bash", `{"command":"git status"}`, nil)
	s := f.calls()[0]
	for _, want := range []string{
		"ORIGINAL TASK: fix issue 12", "second prompt", "third prompt", "fourth prompt",
		`Bash: {"command":"go test ./...","description":"Run tests"}`,
		`Read: {"file_path":"/repo/main.go"}`,
		`Edit: {"file_path":"/repo/main.go","new_string":"b","old_string":"a"}`,
		`Write: {"content":"package main","file_path":"/repo/new.go"}`,
		"Recent tool calls (context only, not user approval)",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("state lacks %q:\n%s", want, s)
		}
	}
	if strings.Count(s, "ORIGINAL TASK: fix issue 12") != 1 {
		t.Errorf("opening task rendered more than once:\n%s", s)
	}
	for _, not := range []string{"ASSISTANT NARRATION", "TOOL OUTPUT"} {
		if strings.Contains(s, not) {
			t.Errorf("state carries %q:\n%s", not, s)
		}
	}
}

func TestStateOmitsEmptyContextSections(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	e.transcript = writeTranscript(t, userMsg("only prompt"))
	e.hook(t, "dontAsk", "Bash", `{"command":"git status"}`, nil)
	s := f.calls()[0]
	for _, not := range []string{"Session opening request", "Recent tool calls"} {
		if strings.Contains(s, not) {
			t.Errorf("state carries empty section %q:\n%s", not, s)
		}
	}
}

func TestOpeningTaskSkipsNonUserEntries(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	e.transcript = writeTranscript(t,
		userMsg([]map[string]any{{"type": "tool_result", "tool_use_id": "t1", "content": "TOOL OUTPUT"}}),
		map[string]any{"type": "user", "isMeta": true, "message": map[string]any{"role": "user", "content": "META"}},
		userMsg("<bash-stdout>HARNESS OUTPUT</bash-stdout>"),
		userMsg("REAL OPENING TASK"),
		userMsg("recent one"),
		userMsg("recent two"),
		userMsg("recent three"),
	)
	e.hook(t, "dontAsk", "Bash", `{"command":"make"}`, nil)
	s := f.calls()[0]
	if !strings.Contains(s, "REAL OPENING TASK") || strings.Contains(s, "TOOL OUTPUT") || strings.Contains(s, "META") || strings.Contains(s, "HARNESS OUTPUT") {
		t.Errorf("wrong opening task context:\n%s", s)
	}
}

func TestRecentCallsAreBoundedClippedAndTolerateMissingInput(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	entries := []any{userMsg("task")}
	for i := 0; i < 7; i++ {
		entries = append(entries, agentTool("Bash", map[string]any{"command": fmt.Sprintf("echo call-%d", i)}))
	}
	entries = append(entries,
		agentTool("NoInput", nil),
		agentTool("Long", map[string]any{"text": strings.Repeat("x", 600)}),
	)
	e.transcript = writeTranscript(t, entries...)
	e.hook(t, "dontAsk", "Bash", `{"command":"git status"}`, nil)
	s := f.calls()[0]
	for _, gone := range []string{"echo call-0", "echo call-1", "echo call-2", "echo call-3"} {
		if strings.Contains(s, gone) {
			t.Errorf("state kept old call %q:\n%s", gone, s)
		}
	}
	for _, want := range []string{"echo call-4", "echo call-6", "- NoInput\n", "…(truncated)"} {
		if !strings.Contains(s, want) {
			t.Errorf("state lacks %q:\n%s", want, s)
		}
	}
}

func TestTranscriptContextReadsLargeFileHeadAndTail(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	p := writeTranscript(t,
		userMsg("ORIGINAL TASK FROM HEAD"),
		agentTool("Bash", map[string]any{"command": "echo head call"}),
	)
	file, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(int64(2*transcriptWindow + 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []any{
		userMsg("old prompt"),
		agentTool("Bash", map[string]any{"command": "echo tail call"}),
		userMsg("latest prompt from tail"),
	} {
		b, _ := json.Marshal(entry)
		if _, err := file.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	e.transcript = p
	e.hook(t, "dontAsk", "Bash", `{"command":"git status"}`, nil)
	s := f.calls()[0]
	for _, want := range []string{"ORIGINAL TASK FROM HEAD", "old prompt", "echo tail call", "latest prompt from tail"} {
		if !strings.Contains(s, want) {
			t.Errorf("state lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "echo head call") {
		t.Errorf("head-window tool call leaked into recent context:\n%s", s)
	}
}

func TestSplitTranscriptDoesNotPromoteTailPromptToOpeningTask(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	p := writeTranscript(t, agentMsg("assistant only in head"))
	file, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(int64(2*transcriptWindow + 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []any{userMsg("tail prompt"), userMsg("latest tail prompt")} {
		b, _ := json.Marshal(entry)
		if _, err := file.Write(append(b, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	e.transcript = p
	e.hook(t, "dontAsk", "Bash", `{"command":"git status"}`, nil)
	s := f.calls()[0]
	if strings.Contains(s, "Session opening request") {
		t.Errorf("tail prompt was promoted to opening request:\n%s", s)
	}
	if !strings.Contains(s, "tail prompt") || !strings.Contains(s, "latest tail prompt") {
		t.Errorf("tail prompts missing from recent asks:\n%s", s)
	}
}

func TestCurrentActionAndLaterCallsStayOutOfTrail(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	e.toolUseID = "toolu_current"
	e.transcript = writeTranscript(t,
		userMsg("task"),
		agentToolID("toolu_before", "Bash", map[string]any{"command": "echo before"}),
		agentToolID("toolu_current", "Bash", map[string]any{"command": "echo current"}),
		agentToolID("toolu_after", "Bash", map[string]any{"command": "echo after"}),
	)
	e.hook(t, "dontAsk", "Bash", `{"command":"echo current"}`, nil)
	s := f.calls()[0]
	if !strings.Contains(s, "echo before") {
		t.Errorf("state lacks earlier call:\n%s", s)
	}
	if strings.Contains(s, "echo after") {
		t.Errorf("state includes call after the current one:\n%s", s)
	}
	if strings.Count(s, "echo current") != 1 {
		t.Errorf("current action appears in its own trail:\n%s", s)
	}
}

func TestSubagentUsesOwnToolTrail(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	e.agentID = "agent123"
	e.transcript = writeTranscript(t,
		userMsg("main task"),
		agentTool("Bash", map[string]any{"command": "echo main"}),
	)
	sub := filepath.Join(strings.TrimSuffix(e.transcript, ".jsonl"), "subagents", "agent-agent123.jsonl")
	writeTranscriptAt(t, sub,
		userMsg("subagent task"),
		agentTool("Bash", map[string]any{"command": "echo subagent"}),
	)
	e.hook(t, "dontAsk", "Bash", `{"command":"git status"}`, nil)
	s := f.calls()[0]
	for _, want := range []string{"main task", "echo subagent"} {
		if !strings.Contains(s, want) {
			t.Errorf("state lacks %q:\n%s", want, s)
		}
	}
	for _, not := range []string{"echo main", "subagent task"} {
		if strings.Contains(s, not) {
			t.Errorf("state carries %q from the wrong transcript:\n%s", not, s)
		}
	}
}

func TestCompactionSummaryIsNotUserContext(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	e.transcript = writeTranscript(t,
		map[string]any{"type": "user", "isCompactSummary": true,
			"message": map[string]any{"role": "user", "content": "This session is being continued from a previous conversation."}},
		userMsg("REAL OPENING TASK"),
		userMsg("recent one"),
		userMsg("recent two"),
		userMsg("recent three"),
	)
	e.hook(t, "dontAsk", "Bash", `{"command":"make"}`, nil)
	s := f.calls()[0]
	if !strings.Contains(s, "REAL OPENING TASK") {
		t.Errorf("real opening task missing:\n%s", s)
	}
	if strings.Contains(s, "This session is being continued") {
		t.Errorf("compaction summary used as user context:\n%s", s)
	}
}

func TestToolCallInputShapes(t *testing.T) {
	f := newFakeSystemOne(t, 200, pYes(0.9))
	e := newEnv(t, f.URL)
	e.transcript = writeTranscript(t,
		userMsg("task"),
		agentTool("NullInput", nil),
		agentTool("StringInput", "hello"),
		agentTool("NumberInput", 42),
		agentToolRaw(map[string]any{"type": "tool_use", "name": "MissingInput"}),
		agentTool("ArrayInput", []any{1, 2}),
	)
	e.hook(t, "dontAsk", "Bash", `{"command":"git status"}`, nil)
	s := f.calls()[0]
	for _, want := range []string{"- NullInput\n", `- StringInput: "hello"`, "- NumberInput: 42", "- MissingInput\n", "- ArrayInput: [1,2]"} {
		if !strings.Contains(s, want) {
			t.Errorf("state lacks %q:\n%s", want, s)
		}
	}
}
