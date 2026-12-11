package main

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// assistantText is the visible text of an assistant entry; thinking and tool calls are not what the user read.
func assistantText(content json.RawMessage) string {
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return ""
	}
	var ts []string
	for _, b := range blocks {
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			ts = append(ts, b.Text)
		}
	}
	return strings.TrimSpace(strings.Join(ts, "\n"))
}

// ask is one message the user typed, with the agent's last words before it: a bare "yes" means something only next to
// the question it answers.
type ask struct{ text, agentBefore string }

// transcriptCtx is what the session transcript says about the user's intent: the opening request, the latest typed
// prompts, and the agent's latest tool calls (context only: never their output, never approval).
type transcriptCtx struct {
	task  string
	asks  []ask
	calls []string
}

const scanWindow = 8 << 20

// readTranscript collects the context in one pass. A subagent's hook input names the main session's transcript, so
// the user's prompts come from there, and the subagent's own calls from its transcript next to it.
func readTranscript(in hookInput) transcriptCtx {
	var c transcriptCtx
	agent := ""
	callsFromMain := in.AgentID == ""
	stopCalls := false
	scanTranscript(in.TranscriptPath, func(e transcriptEntry) {
		t := ""
		switch {
		case e.Type == "assistant":
			if s := assistantText(e.Message.Content); s != "" {
				agent = s
			}
			if callsFromMain && !stopCalls {
				calls, hit := toolCalls(e.Message.Content, in.ToolUseID)
				c.calls, stopCalls = append(c.calls, calls...), hit
			}
		case e.Type == "user" && !e.IsMeta && !e.IsCompactSummary && !e.IsVisibleInTranscriptOnly:
			t = promptText(e.Message.Content)
		// A message typed while the agent works arrives as a queued_command attachment, not a user entry. Only a
		// human one counts: peer agents, coordinators and task notifications queue commands the same way.
		case e.Type == "attachment" && e.Attachment.Type == "queued_command" && e.Attachment.Origin.Kind == "human" &&
			(e.Attachment.CommandMode == "" || e.Attachment.CommandMode == "prompt"):
			t = typedText(e.Attachment.Prompt)
		}
		if t != "" {
			if c.task == "" {
				c.task = clip(t, 1500)
			}
			c.asks = append(c.asks, ask{clip(t, 1500), clip(agent, 1500)})
		}
	})
	if !callsFromMain {
		sub := filepath.Join(filepath.Dir(in.TranscriptPath), in.SessionID, "subagents", "agent-"+in.AgentID+".jsonl")
		scanTranscript(sub, func(e transcriptEntry) {
			if e.Type == "assistant" && !stopCalls {
				calls, hit := toolCalls(e.Message.Content, in.ToolUseID)
				c.calls, stopCalls = append(c.calls, calls...), hit
			}
		})
	}
	if len(c.asks) > 3 {
		c.asks = c.asks[len(c.asks)-3:]
	}
	if len(c.calls) > 5 {
		c.calls = c.calls[len(c.calls)-5:]
	}
	return c
}

type transcriptEntry struct {
	Type   string `json:"type"`
	IsMeta bool   `json:"isMeta"`
	// A compaction summary is a user entry the model wrote.
	IsCompactSummary          bool `json:"isCompactSummary"`
	IsVisibleInTranscriptOnly bool `json:"isVisibleInTranscriptOnly"`
	Message                   struct {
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

// scanTranscript feeds each entry to fn. Past 2*scanWindow it reads only the head (the opening request) and the
// tail (the latest prompts and calls).
func scanTranscript(path string, fn func(transcriptEntry)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	scan := func(r io.Reader, skipFirst bool) {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			if skipFirst { // the window starts mid-line
				skipFirst = false
				continue
			}
			var e transcriptEntry
			if json.Unmarshal(sc.Bytes(), &e) == nil {
				fn(e)
			}
		}
	}
	st, err := f.Stat()
	if err != nil || st.Size() <= 2*scanWindow {
		scan(f, false)
		return
	}
	scan(io.LimitReader(f, scanWindow), false)
	if _, err := f.Seek(st.Size()-scanWindow, io.SeekStart); err == nil {
		scan(f, true)
	}
}

// toolCalls stops at the call being decided (stopID): it may already be in the transcript, and what follows it
// was written after it.
func toolCalls(content json.RawMessage, stopID string) ([]string, bool) {
	var blocks []struct {
		Type  string          `json:"type"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return nil, false
	}
	var out []string
	for _, b := range blocks {
		if b.Type == "tool_use" && stopID != "" && b.ID == stopID {
			return out, true
		}
		if b.Type == "tool_use" {
			out = append(out, b.Name+": "+clip(compact(b.Input), 500))
		}
	}
	return out, false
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
