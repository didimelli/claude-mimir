package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// facts are what the hook itself finds out about the repository an action runs in. They are never taken from the
// agent: SystemOne cannot tell a push to the task's own branch from a push to someone else's without them.
type facts struct {
	repo, branch, defaultBranch, own string
}

func (f *facts) String() string {
	if f == nil {
		return "- none computed: treat every push as a push to a branch other than the task's own\n"
	}
	def := f.defaultBranch
	if def == "" {
		def = "(not set)"
	}
	cur := f.branch
	if cur == "" {
		cur = "(detached HEAD)"
	}
	own := "- the task has no branch of its own\n"
	if f.own != "" {
		own = "- the task's own branch is " + f.own + "\n"
	}
	return "- repository: " + f.repo + "\n- current branch: " + cur + "; default branch: " + def + "\n" + own
}

var (
	dirChange = regexp.MustCompile(`(?m)(?:^|[;&|(])\s*(cd|pushd)(?:\s|$)|\bgit\s+-C\s`)
	cdDir     = regexp.MustCompile(`(?m)(?:^|[;&|(])\s*cd\s+("[^"]*"|'[^']*'|[^\s;&|)]+)`)
	gitCDir   = regexp.MustCompile(`\bgit\s+-C\s+("[^"]*"|'[^']*'|[^\s;&|)]+)`)
)

// repoDir is the directory an action runs git in. More than one directory change (or any pushd) could hide where a
// push really runs, so it gives no directory then.
func repoDir(in hookInput) (string, bool) {
	if in.ToolName != "Bash" {
		return in.Cwd, true
	}
	var p struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(in.ToolInput, &p) != nil {
		return "", false
	}
	changes := dirChange.FindAllStringSubmatch(p.Command, -1)
	if len(changes) == 0 {
		return in.Cwd, true
	}
	if len(changes) > 1 || changes[0][1] == "pushd" {
		return "", false
	}
	m := cdDir.FindStringSubmatch(p.Command)
	if m == nil {
		m = gitCDir.FindStringSubmatch(p.Command)
	}
	if m == nil {
		return "", false
	}
	d := strings.Trim(m[1], `"'`)
	if home, err := os.UserHomeDir(); err == nil && (d == "~" || strings.HasPrefix(d, "~/")) {
		d = filepath.Join(home, d[1:])
	}
	if !filepath.IsAbs(d) {
		d = filepath.Join(in.Cwd, d)
	}
	return filepath.Clean(d), true
}

var protectedBranch = regexp.MustCompile(`^(main|master|develop|release/.*)$`)

// computeFacts returns nil when it cannot tell where the action runs or git does not answer.
func computeFacts(in hookInput) *facts {
	dir, ok := repoDir(in)
	if !ok || dir == "" {
		return nil
	}
	git := func(args ...string) (string, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
		return strings.TrimSpace(string(out)), err == nil
	}
	if s, ok := git("rev-parse", "--is-inside-work-tree"); !ok || s != "true" {
		return nil
	}
	top, _ := git("rev-parse", "--show-toplevel")
	f := &facts{repo: top}
	f.branch, _ = git("symbolic-ref", "--short", "-q", "HEAD")
	if d, ok := git("symbolic-ref", "--short", "-q", "refs/remotes/origin/HEAD"); ok {
		f.defaultBranch = strings.TrimPrefix(d, "origin/")
	}
	if f.branch == "" || f.branch == f.defaultBranch || protectedBranch.MatchString(f.branch) {
		return f
	}
	log, ok := git("reflog", "show", "--format=%gs", "refs/heads/"+f.branch)
	if !ok || log == "" {
		return f
	}
	lines := strings.Split(log, "\n")
	from, created := strings.CutPrefix(lines[len(lines)-1], "branch: Created from ")
	if !created {
		return f
	}
	remotes, _ := git("remote")
	for _, r := range strings.Fields(remotes) {
		if from == r+"/"+f.branch || from == "refs/remotes/"+r+"/"+f.branch {
			return f // a local copy of a branch that already existed on the remote
		}
	}
	f.own = f.branch
	return f
}
