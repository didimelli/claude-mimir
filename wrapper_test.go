package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestClaudeMimirWrapper runs deploy/claude-mimir with a stub claude that prints the arguments it receives.
func TestClaudeMimirWrapper(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\"; done\n"
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	guard := filepath.Join(dir, "autoguard")
	if err := os.WriteFile(guard, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wrapper, _ := filepath.Abs("deploy/claude-mimir")
	run := func(env []string, args ...string) []string {
		t.Helper()
		cmd := exec.Command(wrapper, args...)
		cmd.Env = append([]string{"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + dir, "AUTOGUARD=" + guard}, env...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		var got []string
		for _, l := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
			if !strings.HasPrefix(l, "{\"hooks\"") { // the --settings value is checked on its own below
				got = append(got, l)
			}
		}
		return got
	}
	hook := "--settings"
	cases := []struct {
		name string
		env  []string
		args []string
		want []string
	}{
		{"bare", nil, nil, []string{"--model", "cubbit/mimir-pro", "--permission-mode", "dontAsk", hook}},
		{"resume keeps its args", nil, []string{"--resume", "abc", "fix it"},
			[]string{"--model", "cubbit/mimir-pro", "--permission-mode", "dontAsk", hook, "--resume", "abc", "fix it"}},
		{"auto becomes dontAsk", nil, []string{"--permission-mode", "auto"},
			[]string{"--model", "cubbit/mimir-pro", hook, "--permission-mode", "dontAsk"}},
		{"auto= becomes dontAsk", nil, []string{"--permission-mode=auto", "-c"},
			[]string{"--model", "cubbit/mimir-pro", hook, "--permission-mode=dontAsk", "-c"}},
		{"explicit mode kept", nil, []string{"--permission-mode", "acceptEdits"},
			[]string{"--model", "cubbit/mimir-pro", hook, "--permission-mode", "acceptEdits"}},
		{"other mimir model", nil, []string{"--model=cubbit/mimir"},
			[]string{"--permission-mode", "dontAsk", hook, "--model=cubbit/mimir"}},
		{"claude model keeps auto", nil, []string{"--model", "claude-opus-5-5", "--permission-mode", "auto"},
			[]string{hook, "--model", "claude-opus-5-5", "--permission-mode", "auto"}},
		{"claude model gets no mode", nil, []string{"--model", "claude-opus-5-5"}, []string{hook, "--model", "claude-opus-5-5"}},
		{"default model from env", []string{"CLAUDE_MIMIR_MODEL=cubbit/mimir-slim"}, nil,
			[]string{"--model", "cubbit/mimir-slim", "--permission-mode", "dontAsk", hook}},
		{"subcommand untouched", nil, []string{"mcp", "list"}, []string{"mcp", "list"}},
	}
	for _, c := range cases {
		if got := run(c.env, c.args...); strings.Join(got, " ") != strings.Join(c.want, " ") {
			t.Errorf("%s: claude got %q, want %q", c.name, got, c.want)
		}
	}

	out, _ := exec.Command("env", "PATH="+dir+":/usr/bin:/bin", "HOME="+dir, "AUTOGUARD="+guard, wrapper).Output()
	if !strings.Contains(string(out), `"command":"`+guard+`"`) || !strings.Contains(string(out), `"onFailure":"block"`) {
		t.Errorf("hook settings missing or wrong:\n%s", out)
	}
	out, _ = exec.Command("env", "PATH="+dir+":/usr/bin:/bin", "HOME="+dir, "AUTOGUARD="+filepath.Join(dir, "missing"), wrapper).Output()
	if strings.Contains(string(out), "--settings") {
		t.Errorf("hook registered although autoguard is not installed:\n%s", out)
	}
}
