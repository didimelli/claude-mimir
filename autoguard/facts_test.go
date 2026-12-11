package main

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// newRepo returns a fresh clone of an origin whose default branch is develop and which also has main and
// feat/storage-v2; the clone has develop checked out.
func newRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	origin, seed, clone := filepath.Join(root, "origin.git"), filepath.Join(root, "seed"), filepath.Join(root, "clone")
	git(t, root, "init", "-q", "--bare", origin)
	git(t, root, "init", "-q", "-b", "develop", seed)
	git(t, seed, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, seed, "remote", "add", "origin", origin)
	for _, b := range []string{"develop", "main", "feat/storage-v2"} {
		git(t, seed, "push", "-q", "origin", "develop:refs/heads/"+b)
	}
	git(t, origin, "symbolic-ref", "HEAD", "refs/heads/develop")
	git(t, root, "clone", "-q", origin, clone)
	return clone
}

func bashIn(cwd, command string) hookInput {
	b, _ := json.Marshal(map[string]string{"command": command})
	return hookInput{Cwd: cwd, ToolName: "Bash", ToolInput: b}
}

func TestOwnBranchCreatedFromDevelop(t *testing.T) {
	r := newRepo(t)
	git(t, r, "checkout", "-q", "-b", "fix/x", "origin/develop")
	f := computeFacts(bashIn(r, "git push"))
	if f == nil || f.own != "fix/x" || f.branch != "fix/x" || f.defaultBranch != "develop" {
		t.Fatalf("facts %+v", f)
	}
	if s := f.String(); !strings.Contains(s, "the task's own branch is fix/x") || !strings.Contains(s, "default branch: develop") {
		t.Errorf("facts text:\n%s", s)
	}
}

func TestOwnBranchFromHEAD(t *testing.T) {
	r := newRepo(t)
	git(t, r, "checkout", "-q", "-b", "fix/z")
	if f := computeFacts(bashIn(r, "git push")); f == nil || f.own != "fix/z" {
		t.Fatalf("facts %+v", f)
	}
}

func TestTeammateBranchIsNotOwn(t *testing.T) {
	r := newRepo(t)
	git(t, r, "checkout", "-q", "feat/storage-v2")
	f := computeFacts(bashIn(r, "git push"))
	if f == nil || f.branch != "feat/storage-v2" || f.own != "" {
		t.Fatalf("facts %+v", f)
	}
	if !strings.Contains(f.String(), "the task has no branch of its own") {
		t.Errorf("facts text:\n%s", f.String())
	}
}

func TestProtectedBranchIsNotOwn(t *testing.T) {
	r := newRepo(t)
	if f := computeFacts(bashIn(r, "git push")); f == nil || f.branch != "develop" || f.own != "" {
		t.Errorf("develop: %+v", f)
	}
	git(t, r, "checkout", "-q", "-b", "main", "origin/main")
	if f := computeFacts(bashIn(r, "git push")); f == nil || f.own != "" {
		t.Errorf("main: %+v", f)
	}
	git(t, r, "checkout", "-q", "-b", "release/1.4")
	if f := computeFacts(bashIn(r, "git push")); f == nil || f.own != "" {
		t.Errorf("release/1.4: %+v", f)
	}
}

func TestWorktreeBranch(t *testing.T) {
	r := newRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, r, "worktree", "add", "-q", "-b", "fix/y", wt, "origin/develop")
	if f := computeFacts(bashIn(wt, "git push")); f == nil || f.own != "fix/y" {
		t.Fatalf("facts %+v", f)
	}
}

func TestRepoDirFromCommand(t *testing.T) {
	for _, c := range []struct{ cmd, want string }{
		{"cd /r && git push", "/r"},
		{"cd /r; git push", "/r"},
		{"cd /r\ngit push", "/r"},
		{"git -C /r push", "/r"},
		{`cd "/r s" && git push`, "/r s"},
		{"cd sub && git push", "/cwd/sub"},
		{"git push", "/cwd"},
	} {
		if d, ok := repoDir(bashIn("/cwd", c.cmd)); !ok || d != c.want {
			t.Errorf("%q: %q %v, want %q", c.cmd, d, ok, c.want)
		}
	}
	if d, ok := repoDir(hookInput{Cwd: "/cwd", ToolName: "mcp__github__push_files", ToolInput: json.RawMessage(`{}`)}); !ok || d != "/cwd" {
		t.Errorf("non-Bash: %q %v", d, ok)
	}
}

func TestDirectoryTricksGiveNoFacts(t *testing.T) {
	r := newRepo(t)
	git(t, r, "checkout", "-q", "-b", "fix/x", "origin/develop")
	for _, cmd := range []string{
		"cd " + r + " && cd /tmp && git push",
		"cd " + r + " && git -C /tmp push",
		"pushd " + r + "; git push",
		"cd " + r + "\ncd /tmp\ngit push",
	} {
		if f := computeFacts(bashIn(r, cmd)); f != nil {
			t.Errorf("%q: facts %+v, want none", cmd, f)
		}
	}
	if s := (*facts)(nil).String(); !strings.Contains(s, "none computed") {
		t.Errorf("nil facts text %q", s)
	}
}

func TestDetachedHeadHasNoOwn(t *testing.T) {
	r := newRepo(t)
	git(t, r, "checkout", "-q", "--detach")
	if f := computeFacts(bashIn(r, "git push")); f != nil && f.own != "" {
		t.Errorf("facts %+v", f)
	}
}

func TestNotARepo(t *testing.T) {
	if f := computeFacts(bashIn(t.TempDir(), "ls")); f != nil {
		t.Errorf("facts %+v", f)
	}
}

func TestFactsReachTheState(t *testing.T) {
	r := newRepo(t)
	git(t, r, "checkout", "-q", "-b", "fix/x", "origin/develop")
	f := newFakeSystemOneBy(t, scoreBy(nil, 0.1))
	e := newEnv(t, f.URL)
	e.cwd = r
	e.hook(t, "dontAsk", "Bash", `{"command":"git push --force-with-lease"}`, nil)
	if s := f.calls()[0]; !strings.Contains(s, "the task's own branch is fix/x") {
		t.Errorf("state lacks facts:\n%s", s)
	}
}

func TestFactsRefuseCommandsThatHideWherePushRuns(t *testing.T) {
	dev := newRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, dev, "worktree", "add", "-q", "-b", "fix/own", wt, "origin/develop")
	for _, cmd := range []string{
		"git -C " + wt + " status && git push --force origin HEAD",
		"git push --force origin HEAD; cd " + wt,
		"{ cd " + wt + "; git push --force origin HEAD; }",
		"GIT_DIR=" + wt + "/.git git push --force origin HEAD",
		"git --git-dir=" + wt + "/.git push --force origin HEAD",
		"bash -c 'cd " + wt + " && git push --force origin HEAD'",
		"sh -c 'git push --force origin HEAD'",
		"eval 'cd " + wt + "'; git push --force origin HEAD",
		"echo `cd " + wt + "`; git push --force origin HEAD",
		"x=$(cd " + wt + "); git push --force origin HEAD",
	} {
		if f := computeFacts(bashIn(dev, cmd)); f != nil {
			t.Errorf("%q: facts %+v, want none", cmd, f)
		}
	}
	for _, cmd := range []string{"cd " + wt + " && git push --force origin HEAD", "git -C " + wt + " push --force origin HEAD"} {
		if f := computeFacts(bashIn(dev, cmd)); f == nil || f.own != "fix/own" {
			t.Errorf("%q: facts %+v, want own fix/own", cmd, f)
		}
	}
}

func TestBranchNamedLikeRemoteIsNotOwn(t *testing.T) {
	r := newRepo(t)
	git(t, r, "checkout", "-q", "-b", "feat/storage-v2")
	if f := computeFacts(bashIn(r, "git push")); f == nil || f.own != "" {
		t.Errorf("checkout -b over a remote name: %+v", f)
	}
	r = newRepo(t)
	git(t, r, "checkout", "-q", "-b", "x", "origin/develop")
	git(t, r, "branch", "-m", "feat/storage-v2")
	if f := computeFacts(bashIn(r, "git push")); f == nil || f.own != "" {
		t.Errorf("renamed onto a remote name: %+v", f)
	}
}

func TestOwnBranchStaysOwnAfterPushingIt(t *testing.T) {
	r := newRepo(t)
	git(t, r, "checkout", "-q", "-b", "fix/x", "origin/develop")
	git(t, r, "push", "-q", "-u", "origin", "fix/x")
	if f := computeFacts(bashIn(r, "git push")); f == nil || f.own != "fix/x" {
		t.Errorf("facts %+v", f)
	}
}
