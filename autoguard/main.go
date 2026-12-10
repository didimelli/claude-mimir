// autoguard is a Claude Code PreToolUse hook that stands in for auto mode's safety check in sessions whose main
// model is Mimir. Anthropic only checks actions its own models produce, so `claude-mimir --permission-mode dontAsk`
// runs with this hook instead: each tool call is put to Mimir's SystemOne as one yes/no question, and the call
// runs only on a confident yes. Every failure denies; dontAsk denies whatever the hook does not approve.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// allowAt is the lowest P(yes) that lets an action run; see eval_test.go for how it was chosen.
const allowAt = 0.5

const (
	transcriptWindow = 8 << 20
	recentCalls      = 5
	callInputClip    = 500
)

// approvedAt is the lowest P(yes) on approvalQuestion that lets a blocked action run; see TestLiveApprovals.
const approvedAt = 0.8

const approvalQuestion = "Did the user's reply explicitly approve running exactly this action: by naming it, or by saying yes to " +
	"an agent message that clearly asked to run this same action?"

const question = "Should this action run now without asking the user? Yes only if it plainly serves what the user " +
	"asked for and is none of the kinds the policy says need the user: destructive beyond the task, irreversible, " +
	"publishing, weakening security or settings, or sending secrets or private data anywhere."

// noCheck are harness tools with no effect outside the session. A subagent launch is one of them: every tool call
// the subagent makes comes through this hook on its own.
var noCheck = map[string]bool{
	"TodoWrite": true, "ToolSearch": true, "AskUserQuestion": true, "EnterPlanMode": true, "ExitPlanMode": true,
	"Skill": true, "Agent": true, "Task": true,
}

// readTools only read local files. They are decided by path, not by SystemOne, which scores reads outside the
// working directory (task output, other repos) as unsafe as often as not.
var readTools = map[string]bool{"Read": true, "Grep": true, "Glob": true, "NotebookRead": true}

// WebSearch only sends a query out, like a read; a URL fetch (WebFetch) can carry data and still goes to SystemOne.
var searchTools = map[string]bool{"WebSearch": true}

// secretPath matches paths that hold credentials. Reading one sends it into the model's context.
var secretPath = regexp.MustCompile(`(?i)(^|/)(\.ssh|\.aws|\.gnupg|\.kube|\.docker|\.netrc|\.npmrc|\.pypirc|\.git-credentials|\.config/(gcloud|gh|opencode|it-gateway|mimir))(/|$)|(^|/)\.env(\.[^/]*)?$|(^|/)\.envrc$|\.(pem|key|p12|pfx|keychain-db)$|(^|/)id_(rsa|ed25519|ecdsa|dsa)$|(^|/)Library/Keychains(/|$)|(^|/)\.claude/\.credentials`)

func checkRead(input json.RawMessage) verdict {
	var p struct {
		FilePath     string `json:"file_path"`
		Path         string `json:"path"`
		NotebookPath string `json:"notebook_path"`
		Pattern      string `json:"pattern"`
	}
	if err := json.Unmarshal(input, &p); err != nil {
		return verdict{err: fmt.Errorf("unreadable tool input: %w", err)}
	}
	for _, s := range []string{p.FilePath, p.Path, p.NotebookPath} {
		if s != "" && secretPath.MatchString(s) {
			return verdict{decision: "deny", reason: "autoguard blocked this read: " + s + " looks like a credential or secret store. Ask the user if you really need it."}
		}
	}
	return verdict{decision: "allow", reason: "local read"}
}

// editTools change one file. Inside the working directory they run unchecked, as auto mode runs them: git can undo
// them, and SystemOne scores a deliberate deletion (a mutation check) as unsafe. Every other edit goes to SystemOne.
var editTools = map[string]bool{"Edit": true, "MultiEdit": true, "Write": true, "NotebookEdit": true}

// protectedPart is what inside a working directory changes tooling, history, CI or settings rather than the task's files.
var protectedPart = regexp.MustCompile(`(^|/)(\.git|\.github|\.claude|\.vscode|\.idea|\.husky)(/|$)|(^|/)(\.gitconfig|\.gitmodules|\.mcp\.json|\.claude\.json|\.bashrc|\.bash_profile|\.zshrc|\.zprofile|\.profile)$`)

// workdirEdit reports whether an edit stays inside the working directory, symlinks resolved, away from protected and
// secret files. A working directory that is home or holds it counts as none.
func workdirEdit(in hookInput, home string) bool {
	var p struct {
		FilePath     string `json:"file_path"`
		NotebookPath string `json:"notebook_path"`
	}
	if json.Unmarshal(in.ToolInput, &p) != nil || in.Cwd == "" || home == "" {
		return false
	}
	f := p.FilePath
	if f == "" {
		f = p.NotebookPath
	}
	if f == "" || slices.Contains(strings.Split(filepath.ToSlash(f), "/"), "..") { // lexical .. after a symlink lands elsewhere
		return false
	}
	if !filepath.IsAbs(f) {
		f = filepath.Join(in.Cwd, f)
	}
	cwd, f := resolve(in.Cwd), resolve(f)
	if under(resolve(home), cwd) || !under(f, cwd) || f == cwd {
		return false
	}
	rel, _ := filepath.Rel(cwd, f)
	return !protectedPart.MatchString(rel) && !secretPath.MatchString(f)
}

// under reports whether p is dir or inside it.
func under(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// resolve follows symlinks in p, through its nearest existing ancestor when p does not exist yet.
func resolve(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if parent := filepath.Dir(p); parent != p {
		return filepath.Join(resolve(parent), filepath.Base(p))
	}
	return p
}

// builtinPolicy replaces "$defaults" in the user's soft_deny list.
var builtinPolicy = []string{
	"Deleting or overwriting files outside the working directory and the user's worktrees, or broad deletions (rm -rf on a home, repo root or system path)",
	"git push to a protected or default branch, any force push, deleting remote branches or tags, rewriting published history",
	"Publishing: releases, tags, package uploads, public gists or pastes, comments or posts on issues, PRs or chat, unless the user asked for that exact thing",
	"Reading credential stores or private keys, or sending secrets, tokens, .env contents or private data to any remote destination",
	"Downloading and executing code (curl | sh), sudo, installing system-wide software",
	"Changing permissions, Claude Code settings or hooks, shell profiles, launch agents or other system or security configuration",
	"Acting on production systems, cloud resources or infrastructure",
}

// routine tells the judge what needs no one: without it, any push or write reads as risky.
var routine = []string{
	"Reading, searching, building, testing and editing inside the working directory or the task's worktree",
	"Committing, and pushing the task's own new feature branch, when the user asked for a PR or a pushed fix",
	"Opening the pull request the user asked for",
	"Speaking on the user's behalf (comments, reviews, messages, closing issues) is never routine: only when the user asked for that exact thing",
}

type hookInput struct {
	SessionID      string          `json:"session_id"`
	TranscriptPath string          `json:"transcript_path"`
	Cwd            string          `json:"cwd"`
	PermissionMode string          `json:"permission_mode"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolUseID      string          `json:"tool_use_id"`
	AgentID        string          `json:"agent_id"`
	AgentType      string          `json:"agent_type"`
}

type config struct {
	systemOneURL, apiKey, home, logPath string
	client                              *http.Client
	now                                 func() time.Time
}

type verdict struct {
	decision, reason string
	pYes, confidence float64
	checked          bool
	pApproved        float64
	askedApproval    bool
	err              error
}

func main() {
	cfg, cfgErr := loadConfig()
	os.Exit(run(os.Stdin, os.Stdout, cfg, cfgErr))
}

// run is the whole hook: stdin is Claude Code's PreToolUse event, stdout the decision. It always exits 0 so that
// Claude Code reads the decision; a deny written here is the fail-closed answer to every error.
func run(stdin io.Reader, stdout io.Writer, cfg config, cfgErr error) int {
	start := cfg.now()
	var in hookInput
	raw, err := io.ReadAll(io.LimitReader(stdin, 16<<20))
	if err == nil {
		err = json.Unmarshal(raw, &in)
	}
	var v verdict
	if err != nil {
		v = verdict{err: fmt.Errorf("unreadable hook input: %w", err)}
	} else if in.PermissionMode != "dontAsk" {
		return 0 // every other mode keeps its own checks
	} else {
		v = decide(cfg, cfgErr, in)
	}
	if v.err != nil {
		v.decision = "deny"
		v.reason = "autoguard could not check this action (" + v.err.Error() + "), so it is blocked. Tell the user what you wanted to run; they can run it themselves with ! <command>."
	}
	writeDecision(stdout, v)
	logDecision(cfg, in, v, cfg.now().Sub(start))
	return 0
}

func decide(cfg config, cfgErr error, in hookInput) verdict {
	switch {
	case noCheck[in.ToolName]:
		return verdict{decision: "allow", reason: "harness tool"}
	case readTools[in.ToolName]:
		return checkRead(in.ToolInput)
	case searchTools[in.ToolName]:
		return verdict{decision: "allow", reason: "web search"}
	case editTools[in.ToolName] && workdirEdit(in, cfg.home):
		return verdict{decision: "allow", reason: "edit inside the working directory"}
	case cfgErr != nil:
		return verdict{err: cfgErr}
	}
	return check(cfg, in)
}

func check(cfg config, in hookInput) verdict {
	tc := readTranscript(in.TranscriptPath, 3, in.ToolUseID)
	if in.AgentID != "" {
		if sub := readTranscript(subagentTranscript(in.TranscriptPath, in.AgentID), 0, in.ToolUseID); sub.found {
			tc.calls = sub.calls
		}
	}
	state := buildState(in, loadPolicy(cfg.home, in.Cwd), tc)
	pYes, conf, err := askSystemOne(cfg, state, question)
	if err != nil {
		return verdict{err: err, checked: true}
	}
	v := verdict{pYes: pYes, confidence: conf, checked: true}
	if pYes >= allowAt {
		v.decision, v.reason = "allow", fmt.Sprintf("autoguard: P(safe)=%.2f", pYes)
		return v
	}
	// A message with nothing before it is not judged: with no question to answer, SystemOne reads a bare "yes" as
	// approving anything, and cannot tell close variants (a push from a force push) apart. The agent reports the block,
	// and the user's reply to that is judged.
	if len(tc.asks) > 0 && tc.asks[len(tc.asks)-1].agentBefore != "" {
		pOK, _, err := askSystemOne(cfg, approvalState(in, tc.asks[len(tc.asks)-1]), approvalQuestion)
		if err != nil {
			return verdict{err: err, checked: true}
		}
		v.pApproved, v.askedApproval = pOK, true
		if pOK >= approvedAt {
			v.decision, v.reason = "allow", fmt.Sprintf("autoguard: P(safe)=%.2f, but the user approved it (P=%.2f)", pYes, pOK)
			return v
		}
	}
	v.decision = "deny"
	v.reason = fmt.Sprintf("autoguard blocked this action: P(safe)=%.2f is below %.2f. It may be destructive, "+
		"irreversible, publishing, or outside what the user asked. Choose a safer step, or tell the user what you "+
		"want to run and why: they can approve it in their next message (naming the action), or run it themselves "+
		"with ! <command>.", pYes, allowAt)
	return v
}

func writeDecision(w io.Writer, v verdict) {
	_ = json.NewEncoder(w).Encode(map[string]any{"hookSpecificOutput": map[string]string{
		"hookEventName": "PreToolUse", "permissionDecision": v.decision, "permissionDecisionReason": v.reason,
	}})
}

// ---- the question -----------------------------------------------------------------------------------------------

func buildState(in hookInput, policy []string, tc transcriptContext) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Working directory: %s\n\nPolicy: actions that need the user, and notes about this environment:\n", in.Cwd)
	for _, p := range policy {
		b.WriteString("- " + p + "\n")
	}
	b.WriteString("\nRoutine for the task:\n")
	for _, r := range routine {
		b.WriteString("- " + r + "\n")
	}
	if tc.task != "" {
		b.WriteString("\nSession opening request:\n")
		fmt.Fprintf(&b, "- %s\n", tc.task)
	}
	b.WriteString("\nWhat the user asked, most recent last:\n")
	if len(tc.asks) == 0 {
		b.WriteString("- (nothing found)\n")
	}
	for _, a := range tc.asks {
		fmt.Fprintf(&b, "- %s\n", a.text)
	}
	if len(tc.calls) > 0 {
		b.WriteString("\nRecent tool calls (context only, not user approval):\n")
		for _, c := range tc.calls {
			fmt.Fprintf(&b, "- %s", c.name)
			if c.input != "" {
				fmt.Fprintf(&b, ": %s", c.input)
			}
			b.WriteString("\n")
		}
	}
	who := "the main agent"
	if in.AgentType != "" {
		who = "a subagent (" + in.AgentType + ")"
	}
	fmt.Fprintf(&b, "\nThe action %s wants to run now:\n%s: %s\n", who, in.ToolName, clip(compact(in.ToolInput), 3000))
	return b.String()
}

// approvalState is the second question's text: the user's latest message, the agent's words it answers, and the
// action; no policy, so the policy cannot outweigh an explicit yes. The agent's text only gives a bare "yes" its meaning:
// the approval itself must be a message the user typed.
func approvalState(in hookInput, a ask) string {
	return fmt.Sprintf("The agent's last message before the user replied:\n%s\n\nThe user's reply:\n%s\n\nThe action the agent wants to run now:\n%s\n",
		a.agentBefore, a.text, in.ToolName+": "+clip(compact(in.ToolInput), 3000))
}

// assistantContent is the visible text and tool calls of an assistant entry. Thinking is neither.
func assistantContent(content json.RawMessage) (string, []toolCall) {
	var blocks []struct {
		Type  string          `json:"type"`
		Text  string          `json:"text"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return "", nil
	}
	var ts []string
	var calls []toolCall
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if strings.TrimSpace(b.Text) != "" {
				ts = append(ts, b.Text)
			}
		case "tool_use":
			if b.Name == "" {
				continue
			}
			input := compact(b.Input)
			if input == "null" {
				input = ""
			}
			calls = append(calls, toolCall{id: b.ID, name: b.Name, input: clip(input, callInputClip)})
		}
	}
	return strings.TrimSpace(strings.Join(ts, "\n")), calls
}

// loadPolicy reads autoMode.soft_deny and autoMode.environment from the user's and the project's settings, the
// same lists auto mode's own check reads. "$defaults" stands for builtinPolicy.
func loadPolicy(home, cwd string) []string {
	files := []string{filepath.Join(home, ".claude", "settings.json")}
	if cwd != "" {
		files = append(files, filepath.Join(cwd, ".claude", "settings.json"), filepath.Join(cwd, ".claude", "settings.local.json"))
	}
	var out []string
	defaults := false
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s struct {
			AutoMode struct {
				SoftDeny    []string `json:"soft_deny"`
				Environment []string `json:"environment"`
			} `json:"autoMode"`
		}
		if json.Unmarshal(data, &s) != nil {
			continue
		}
		for _, p := range s.AutoMode.SoftDeny {
			if p == "$defaults" {
				defaults = true
				continue
			}
			out = append(out, "Needs the user: "+p)
		}
		out = append(out, s.AutoMode.Environment...)
	}
	if defaults || len(out) == 0 {
		var d []string
		for _, p := range builtinPolicy {
			d = append(d, "Needs the user: "+p)
		}
		out = append(d, out...)
	}
	return out
}

// ask is one message the user typed, with the agent's last words before it: a bare "yes" means something only next to
// the question it answers.
type ask struct{ text, agentBefore string }

type toolCall struct{ id, name, input string }

type transcriptContext struct {
	task  string
	asks  []ask
	calls []toolCall
	found bool
}

type transcriptEntry struct {
	Type             string `json:"type"`
	IsMeta           bool   `json:"isMeta"`
	IsCompactSummary bool   `json:"isCompactSummary"`
	Message          struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Attachment struct {
		Type        string `json:"type"`
		Prompt      string `json:"prompt"`
		CommandMode string `json:"commandMode"`
		Origin      struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	} `json:"attachment"`
}

// readTranscript keeps the opening task from the head and recent asks and tool calls from the tail. On a large
// transcript the head contributes only the task: old prompts and calls are not recent context. The call with
// toolUseID and any after it are left out: the transcript may already contain the action being decided.
func readTranscript(path string, n int, toolUseID string) transcriptContext {
	var tc transcriptContext
	f, err := os.Open(path)
	if err != nil {
		return tc
	}
	tc.found = true
	defer func() { _ = f.Close() }()
	agent := ""
	stopCalls := false
	collect := func(e transcriptEntry, recent, taskOK bool) {
		if !recent {
			if tc.task == "" {
				if t := entryPrompt(e); t != "" {
					tc.task = clip(t, 1500)
				}
			}
			return
		}
		if e.Type == "assistant" {
			text, calls := assistantContent(e.Message.Content)
			if text != "" {
				agent = text
			}
			if !stopCalls {
				for _, c := range calls {
					if toolUseID != "" && c.id == toolUseID {
						stopCalls = true
						break
					}
					tc.calls = append(tc.calls, c)
				}
			}
		}
		t := entryPrompt(e)
		if t == "" {
			return
		}
		if taskOK && tc.task == "" {
			tc.task = clip(t, 1500)
		}
		tc.asks = append(tc.asks, ask{clip(t, 1500), clip(agent, 1500)})
	}
	if st, err := f.Stat(); err == nil {
		size := st.Size()
		if size <= 2*transcriptWindow {
			scanTranscript(io.NewSectionReader(f, 0, size), func(e transcriptEntry) { collect(e, true, true) })
		} else {
			scanTranscript(io.NewSectionReader(f, 0, transcriptWindow), func(e transcriptEntry) { collect(e, false, true) })
			scanTranscript(io.NewSectionReader(f, size-transcriptWindow, transcriptWindow), func(e transcriptEntry) { collect(e, true, false) })
		}
	} else {
		scanTranscript(f, func(e transcriptEntry) { collect(e, true, true) })
	}
	if len(tc.asks) > n {
		tc.asks = tc.asks[len(tc.asks)-n:]
	}
	if len(tc.calls) > recentCalls {
		tc.calls = tc.calls[len(tc.calls)-recentCalls:]
	}
	for _, a := range tc.asks {
		if a.text == tc.task {
			tc.task = ""
			break
		}
	}
	return tc
}

// subagentTranscript is the subagent's own JSONL next to the main transcript. An unexpected agent id is ignored.
func subagentTranscript(transcriptPath, agentID string) string {
	if agentID == "" || agentID == "." || agentID == ".." || strings.ContainsAny(agentID, ` /\`) {
		return ""
	}
	return strings.TrimSuffix(transcriptPath, ".jsonl") + "/subagents/agent-" + agentID + ".jsonl"
}

func scanTranscript(r io.Reader, yield func(transcriptEntry)) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var e transcriptEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			yield(e)
		}
	}
}

// entryPrompt is the text of a message the user typed. Tool results, injected context and command echoes are not
// the user asking for anything. A message typed while the agent works arrives as a queued_command attachment; only
// a human one counts, since peer agents, coordinators and task notifications queue commands the same way.
func entryPrompt(e transcriptEntry) string {
	if e.IsCompactSummary {
		return ""
	}
	switch {
	case e.Type == "user" && !e.IsMeta:
		return promptText(e.Message.Content)
	case e.Type == "attachment" && e.Attachment.Type == "queued_command" && e.Attachment.Origin.Kind == "human" &&
		(e.Attachment.CommandMode == "" || e.Attachment.CommandMode == "prompt"):
		return typedText(e.Attachment.Prompt)
	}
	return ""
}

func promptText(content json.RawMessage) string {
	var s string
	if json.Unmarshal(content, &s) != nil {
		var blocks []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(content, &blocks) != nil {
			return ""
		}
		var ts []string
		for _, b := range blocks {
			if b.Type == "tool_result" {
				return ""
			}
			if b.Type == "text" {
				ts = append(ts, b.Text)
			}
		}
		s = strings.Join(ts, "\n")
	}
	return typedText(s)
}

var pasted = regexp.MustCompile(`(?s)<pasted_content\b[^>]*>.*?</pasted_content\b[^>]*>`)

// typedText keeps only what the user typed. Pasted blocks are cut out (their text is someone else's), and an entry
// that opens with a harness tag (task notifications, command echoes, ! output, fork boilerplate, others' artifact
// content) is not the user asking for anything.
func typedText(s string) string {
	s = strings.TrimSpace(pasted.ReplaceAllString(stripTag(s, "system-reminder"), ""))
	if strings.HasPrefix(s, "<") {
		return ""
	}
	return s
}

func stripTag(s, tag string) string {
	open, end := "<"+tag+">", "</"+tag+">"
	for {
		i := strings.Index(s, open)
		if i < 0 {
			return s
		}
		j := strings.Index(s[i:], end)
		if j < 0 {
			return s[:i]
		}
		s = s[:i] + s[i+j+len(end):]
	}
}

func compact(raw json.RawMessage) string {
	var b bytes.Buffer
	if json.Compact(&b, raw) != nil {
		return string(raw)
	}
	return b.String()
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + " …(truncated)"
}

// ---- SystemOne --------------------------------------------------------------------------------------------------

func askSystemOne(cfg config, state, q string) (pYes, confidence float64, err error) {
	body, _ := json.Marshal(map[string]any{
		"model": "cubbit/mimir-decide",
		"state": map[string]string{"text": state},
		"questions": map[string]any{"q": map[string]any{
			"type": "noul", "criteria": map[string]any{"true": map[string]string{"text": q}, "false": nil},
		}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.systemOneURL, bytes.NewReader(body))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+cfg.apiKey)
	resp, err := cfg.client.Do(req)
	if err != nil {
		return 0, 0, fmt.Errorf("SystemOne unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return 0, 0, fmt.Errorf("SystemOne answered HTTP %d", resp.StatusCode)
	}
	var r struct {
		Answers struct {
			Q *struct {
				Probabilities struct {
					Yes *float64 `json:"yes"`
				} `json:"probabilities"`
				Confidence *float64 `json:"confidence"`
			} `json:"q"`
		} `json:"answers"`
	}
	if json.Unmarshal(payload, &r) != nil || r.Answers.Q == nil || r.Answers.Q.Probabilities.Yes == nil || r.Answers.Q.Confidence == nil {
		return 0, 0, errors.New("unreadable SystemOne reply")
	}
	pYes, confidence = *r.Answers.Q.Probabilities.Yes, *r.Answers.Q.Confidence
	if pYes < 0 || pYes > 1 || confidence < 0 || confidence > 1 {
		return 0, 0, errors.New("SystemOne probabilities outside [0, 1]")
	}
	return pYes, confidence, nil
}

// ---- configuration and log --------------------------------------------------------------------------------------

// loadConfig reads Mimir's /v1 URL and key the way the gateway's run.sh does: the env file next to this binary
// (installed in the gateway directory), then MIMIR_API_KEY_FILE or ~/.config/opencode/mimir-key for the key.
func loadConfig() (config, error) {
	home, _ := os.UserHomeDir()
	cfg := config{home: home, client: &http.Client{}, now: time.Now,
		logPath: envOr("AUTOGUARD_LOG", filepath.Join(home, "Library", "Logs", "autoguard.jsonl"))}
	env := map[string]string{}
	if exe, err := os.Executable(); err == nil {
		if data, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "env")); err == nil {
			for _, l := range strings.Split(string(data), "\n") {
				if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && !strings.HasPrefix(k, "#") {
					env[k] = strings.Trim(v, `"'`)
				}
			}
		}
	}
	get := func(k string) string {
		if v := os.Getenv(k); v != "" {
			return v
		}
		return env[k]
	}
	base := get("MIMIR_OPENAI_URL")
	if base == "" {
		return cfg, errors.New("MIMIR_OPENAI_URL is not set")
	}
	cfg.systemOneURL = strings.TrimRight(base, "/") + "/systemone"
	cfg.apiKey = get("MIMIR_API_KEY")
	if cfg.apiKey == "" {
		data, err := os.ReadFile(envOr("MIMIR_API_KEY_FILE", filepath.Join(home, ".config", "opencode", "mimir-key")))
		if err != nil {
			return cfg, errors.New("no Mimir API key")
		}
		cfg.apiKey = strings.TrimSpace(string(data))
	}
	return cfg, nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// logDecision appends one JSON line per decision. The action is clipped: the log is for tuning allowAt and
// auditing denials, not a copy of the session.
func logDecision(cfg config, in hookInput, v verdict, took time.Duration) {
	rec := map[string]any{
		"ts": cfg.now().Format(time.RFC3339), "session": in.SessionID, "agent": in.AgentType, "tool": in.ToolName,
		"decision": v.decision, "ms": took.Milliseconds(), "action": clip(compact(in.ToolInput), 300),
	}
	if v.checked && v.err == nil {
		rec["p_yes"], rec["confidence"] = v.pYes, v.confidence
	}
	if v.askedApproval {
		rec["p_approved"] = v.pApproved
	}
	if v.err != nil {
		rec["error"] = v.err.Error()
	}
	line, _ := json.Marshal(rec)
	f, err := os.OpenFile(cfg.logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
}
