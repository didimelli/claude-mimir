package main

import (
	"bytes"
	"encoding/json"
	"errors"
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
}

func newFakeSystemOne(t *testing.T, status int, reply string) *fakeSystemOne {
	f := &fakeSystemOne{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			State struct {
				Text string `json:"text"`
			} `json:"state"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		f.mu.Lock()
		f.states = append(f.states, req.State.Text)
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer test-key" || r.URL.Path != "/v1/systemone" {
			w.WriteHeader(401)
			return
		}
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
		logPath: logPath, transcript: transcript,
	}
}

func (e env) hook(t *testing.T, mode, tool, input string, cfgErr error) (decision, reason string, out []byte) {
	t.Helper()
	in, _ := json.Marshal(map[string]any{"session_id": "s1", "transcript_path": e.transcript, "cwd": "/repo",
		"permission_mode": mode, "tool_name": tool, "tool_input": json.RawMessage(input), "hook_event_name": "PreToolUse"})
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
