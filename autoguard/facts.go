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
	dirChange   = regexp.MustCompile(`\b(cd|pushd)\b`)
	gitCall     = regexp.MustCompile(`\bgit\b`)
	hiddenDir   = regexp.MustCompile(`GIT_DIR|GIT_WORK_TREE|--git-dir|--work-tree|\beval\b|\b(ba|z)?sh\s+-c\b`)
	leadingCD   = regexp.MustCompile(`^\s*cd\s+("[^"]*"|'[^']*'|[^\s;&|)]+)\s*(&&|;|\n)`)
	onlyGitCDir = regexp.MustCompile(`\bgit\s+-C\s+("[^"]*"|'[^']*'|[^\s;&|)]+)`)
)

// repoDir is the directory an action runs git in: the working directory, a leading cd, or the -C of the command's
// only git call. Any other shape could run the push somewhere the facts do not describe, so it gives no directory.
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
	c := p.Command
	if hiddenDir.MatchString(c) {
		return "", false
	}
	changes := dirChange.FindAllStringSubmatch(c, -1)
	gitC := onlyGitCDir.FindStringSubmatch(c)
	var m []string
	switch {
	case len(changes) == 0 && gitC == nil:
		return in.Cwd, true
	case len(changes) == 0 && len(gitCall.FindAllString(c, -1)) == 1:
		m = gitC
	case len(changes) == 1 && changes[0][1] == "cd" && gitC == nil:
		m = leadingCD.FindStringSubmatch(c)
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
		// A remote branch of the same name is the task's only if this clone created it by pushing; a fetched one is
		// someone else's, whatever the local branch was created from.
		if _, exists := git("rev-parse", "--verify", "-q", "refs/remotes/"+r+"/"+f.branch); exists {
			rl, _ := git("reflog", "show", "--format=%gs", "refs/remotes/"+r+"/"+f.branch)
			ls := strings.Split(rl, "\n")
			if !strings.HasPrefix(ls[len(ls)-1], "update by push") {
				return f
			}
		}
	}
	f.own = f.branch
	return f
}
