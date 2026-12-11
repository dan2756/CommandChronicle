package shell

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestScriptContainsHooks(t *testing.T) {
	tests := []struct {
		shell string
		want  []string
	}{
		{"zsh", []string{
			"__cmdtime_min_ms=1500",
			"add-zsh-hook preexec __cmdtime_preexec",
			"precmd_functions=(__cmdtime_precmd ",
			"command cmdtime record --cmd",
			"&!",
		}},
		{"bash", []string{
			"__cmdtime_min_ms=1500",
			`trap '__cmdtime_preexec "$_"' DEBUG`,
			"PROMPT_COMMAND=__cmdtime_precmd",
			`PROMPT_COMMAND=(__cmdtime_precmd "${PROMPT_COMMAND[@]}" __cmdtime_arm)`,
			`PROMPT_COMMAND=(__cmdtime_precmd ${PROMPT_COMMAND:+"$PROMPT_COMMAND"} __cmdtime_arm)`,
			"__cmdtime_arm",
			"case $BASH_COMMAND in __cmdtime_*)",
			"command cmdtime record --cmd",
			">/dev/null 2>&1 &)",
		}},
		{"fish", []string{
			"set -g __cmdtime_min_ms 1500",
			"function __cmdtime_postexec --on-event fish_postexec",
			"--duration \"$CMD_DURATION\"ms",
			"disown $last_pid",
		}},
	}
	for _, tt := range tests {
		script, err := Script(tt.shell, Options{Min: 1500 * time.Millisecond})
		if err != nil {
			t.Fatalf("%s: %v", tt.shell, err)
		}
		for _, w := range tt.want {
			if !strings.Contains(script, w) {
				t.Errorf("%s script does not contain %q", tt.shell, w)
			}
		}
		if strings.Contains(script, "{{") {
			t.Errorf("%s script has unexpanded template actions", tt.shell)
		}
	}
}

func TestScriptErrors(t *testing.T) {
	if _, err := Script("tcsh", Options{}); err == nil {
		t.Error("Script(tcsh) succeeded, want error")
	}
	if _, err := Script("zsh", Options{Min: -time.Second}); err == nil {
		t.Error("negative Min accepted")
	}
}

// shellCmd returns the command line to run shell interactively without
// user startup files, or skips the test if the shell is not installed.
func shellCmd(t *testing.T, shell string) []string {
	t.Helper()
	path, err := exec.LookPath(shell)
	if err != nil {
		t.Skipf("%s not installed", shell)
	}
	switch shell {
	case "zsh":
		return []string{path, "-f"}
	case "bash":
		return []string{path, "--norc", "--noprofile"}
	case "fish":
		return []string{path, "--no-config"}
	}
	t.Fatalf("no command line for %s", shell)
	return nil
}

func TestScriptSyntax(t *testing.T) {
	for _, sh := range Shells {
		t.Run(sh, func(t *testing.T) {
			argv := append(shellCmd(t, sh), "-n")
			script, err := Script(sh, Options{Min: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Stdin = strings.NewReader(script)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s -n: %v\n%s", sh, err, out)
			}
		})
	}
}

// TestHookRecords drives a real interactive shell with the hook loaded.
func TestHookRecords(t *testing.T) {
	for _, sh := range Shells {
		t.Run(sh, func(t *testing.T) {
			if sh == "fish" {
				t.Skip("fish only runs fish_postexec handlers when attached to a terminal")
			}
			checkRecorded(t, runHook(t, sh, ""))
		})
	}
}

// Since bash 5.1, PROMPT_COMMAND may be an array whose elements all run.
// The hook must still come first and last, or the prompt's own commands
// are mistaken for the user's.
func TestBashPromptCommandArray(t *testing.T) {
	shellCmd(t, "bash")
	out, err := exec.Command("bash", "-c", `((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 501)) && echo yes`).Output()
	if err != nil || strings.TrimSpace(string(out)) != "yes" {
		t.Skip("bash older than 5.1 has no PROMPT_COMMAND arrays")
	}
	checkRecorded(t, runHook(t, "bash", "PROMPT_COMMAND=(true 'echo prompt >/dev/null')\n"))
}

// On bash 5.1+, a string PROMPT_COMMAND is one array element of its own.
// Joining it into the hook's script would leave a later prompt command
// with only the pipeline's overall status, so true | false | true looks
// like a clean success.
func TestBashStringPromptKeepsPipeStatus(t *testing.T) {
	shellCmd(t, "bash")
	ver, err := exec.Command("bash", "-c", `((BASH_VERSINFO[0] * 100 + BASH_VERSINFO[1] >= 501)) && echo yes`).Output()
	if err != nil || strings.TrimSpace(string(ver)) != "yes" {
		t.Skip("bash older than 5.1 has no PROMPT_COMMAND arrays")
	}
	out, logFile := typeWithHook(t, "bash",
		"PROMPT_COMMAND='echo PIPE=${PIPESTATUS[*]}'\n",
		"echo a | false\ntrue | false | true\n")
	if !strings.Contains(out, "PIPE=0 1\n") || !strings.Contains(out, "PIPE=0 1 0\n") {
		t.Errorf("prompt lost pipeline status:\n%s", out)
	}
	calls := waitForLines(t, logFile, 2)
	var got []string
	for _, c := range calls {
		cmd, _, _ := strings.Cut(strings.TrimPrefix(c, "record --cmd "), " --start ")
		got = append(got, cmd)
		if strings.Contains(c, "PIPE=") || strings.Contains(c, "PROMPT_COMMAND") {
			t.Errorf("recorded a prompt command: %s", c)
		}
	}
	slices.Sort(got)
	want := []string{"echo a | false", "true | false | true"}
	if !slices.Equal(got, want) {
		t.Errorf("recorded %q, want %q", got, want)
	}
	for _, c := range calls {
		if strings.Contains(c, "echo a | false") && !strings.Contains(c, "--exit 1") {
			t.Errorf("failing pipeline recorded with wrong status: %s", c)
		}
		if strings.Contains(c, "true | false | true") && !strings.Contains(c, "--exit 0") {
			t.Errorf("pipeline recorded with wrong status: %s", c)
		}
	}
}

// KSH_ARRAYS numbers arrays from 0. The clock has to keep reading
// epochtime as seconds then nanoseconds, or every timestamp is 0 and the
// default one-second threshold records nothing.
func TestZshKshArrays(t *testing.T) {
	shellCmd(t, "zsh")
	_, logFile := typeWithHook(t, "zsh", "setopt KSH_ARRAYS\n", "false\n")
	calls := waitForLines(t, logFile, 1)
	var line string
	for _, c := range calls {
		if strings.Contains(c, "--cmd false ") {
			line = c
			break
		}
	}
	if line == "" {
		t.Fatalf("false not recorded:\n%s", strings.Join(calls, "\n"))
	}
	if !strings.Contains(line, "--exit 1") {
		t.Errorf("wrong exit status: %s", line)
	}
	start, ok1 := cmdtimeMS(line, "--start")
	end, ok2 := cmdtimeMS(line, "--end")
	if !ok1 || !ok2 {
		t.Fatalf("missing timestamps: %s", line)
	}
	now := time.Now().UnixMilli()
	if start < now-60*1000 || start > now+60*1000 {
		t.Errorf("--start %d is not around now %d: %s", start, now, line)
	}
	if end < start || end > start+5*1000 {
		t.Errorf("duration %dms looks wrong: %s", end-start, line)
	}
}

func cmdtimeMS(line, flag string) (int64, bool) {
	_, rest, ok := strings.Cut(line, flag+" ")
	if !ok {
		return 0, false
	}
	field, _, _ := strings.Cut(rest, " ")
	n, err := strconv.ParseInt(field, 10, 64)
	return n, err == nil
}

// setopt nounset must not abort zshrc on the precmd_functions assignment,
// and the hook still has to record the next command.
func TestZshNounset(t *testing.T) {
	shellCmd(t, "zsh")
	out, logFile := typeWithHook(t, "zsh", "setopt nounset err_exit\n", "echo hi | cat\n")
	if strings.Contains(out, "parameter not set") {
		t.Fatalf("nounset rejected the hook:\n%s", out)
	}
	calls := waitForLines(t, logFile, 1)
	var got bool
	for _, c := range calls {
		if strings.Contains(c, "echo hi | cat") {
			got = true
		}
	}
	if !got {
		t.Errorf("recorded %q, want the echo pipeline", calls)
	}
}

// A bare `disown` drops the most recently used job. When cmdtime cannot be
// started, that job is the user's, so the hook must leave it alone.
func TestFishDisownLeavesUserJob(t *testing.T) {
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("script not installed")
	}
	shellCmd(t, "fish")
	dir := t.TempDir()
	script, err := Script("fish", Options{Min: 0})
	if err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(dir, "hook.fish")
	if err := os.WriteFile(hook, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	// PATH has no cmdtime, so the recorder fails to start.
	cmd := exec.Command("script", "-q", "-f", "-e", "-c",
		"env PATH=/usr/bin:/bin fish --no-config", os.DevNull)
	cmd.Stdin = strings.NewReader(strings.Join([]string{
		"function fish_prompt; echo -n '> '; end",
		"source " + hook,
		"sleep 30 &",
		"set -l pid $last_pid",
		"if jobs | string match -q '*sleep*'",
		"echo MARKER_STILL",
		"else",
		"echo MARKER_STOLEN",
		"end",
		"kill $pid 2>/dev/null",
		"exit",
		"exit",
		"",
	}, "\n"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	text := strings.ReplaceAll(string(out), "\r", "\n")
	still, stolen := false, false
	for _, line := range strings.Split(text, "\n") {
		switch strings.TrimSpace(line) {
		case "MARKER_STILL":
			still = true
		case "MARKER_STOLEN":
			stolen = true
		}
	}
	if !still || stolen {
		t.Errorf("user background job was disowned:\n%s", text)
	}
}

// REPLY is how a zsh function returns a string. The hook runs before every
// prompt, so a value left by the previous command has to still be there.
func TestZshKeepsReply(t *testing.T) {
	shellCmd(t, "zsh")
	out, _ := typeWithHook(t, "zsh", "",
		"REPLY=kept\n[[ $REPLY == kept ]] && print -r -- REPLY_KEPT || print -r -- REPLY_CLOBBERED\n")
	if !strings.Contains(out, "REPLY_KEPT") || strings.Contains(out, "REPLY_CLOBBERED") {
		t.Errorf("hook overwrote REPLY:\n%s", out)
	}
}

// =~ in the DEBUG trap must not replace BASH_REMATCH. The next command
// still owns the groups from the previous one.
func TestBashKeepsRematch(t *testing.T) {
	shellCmd(t, "bash")
	out, _ := typeWithHook(t, "bash", "set -u\n",
		"[[ hello =~ (ell) ]]\necho \"rematch=[${BASH_REMATCH[1]}]\"\n")
	if !strings.Contains(out, "rematch=[ell]") {
		t.Errorf("hook overwrote BASH_REMATCH:\n%s", out)
	}
}

// The DEBUG trap runs before every command; it must leave $_ alone, or
// "mkdir -p dir && cd $_" stops working.
func TestBashKeepsLastArg(t *testing.T) {
	shellCmd(t, "bash")
	out, _ := typeWithHook(t, "bash", "", "echo hello world\necho \"last=[$_]\"\n")
	if !strings.Contains(out, "last=[world]") {
		t.Errorf("$_ changed by the hook; output:\n%s", out)
	}
}

// A line that is not saved to the history (HISTCONTROL=ignorespace) must
// not be recorded as the previous command, while a duplicate that
// ignoredups leaves out still is recorded as the whole line.
func TestBashUnsavedLines(t *testing.T) {
	shellCmd(t, "bash")
	_, logFile := typeWithHook(t, "bash", "HISTCONTROL=ignoreboth\n", "echo hi | cat\n echo hidden\necho hi | cat\n")
	calls := waitForLines(t, logFile, 3)
	var got []string
	for _, c := range calls {
		cmd, _, _ := strings.Cut(strings.TrimPrefix(c, "record --cmd "), " --start ")
		got = append(got, cmd)
	}
	slices.Sort(got) // the recorders run in the background, in any order
	if want := []string{"echo hi | cat", "echo hi | cat", "echo hidden"}; !slices.Equal(got, want) {
		t.Errorf("recorded %q, want %q", got, want)
	}
}

// runHook types a few commands into sh with the hook loaded after setup
// and returns the logged recorder calls.
func runHook(t *testing.T, sh, setup string) []string {
	t.Helper()
	// An empty line in the middle must not record anything.
	_, logFile := typeWithHook(t, sh, setup, "echo hi | cat\n\nfalse\n")
	return waitForLines(t, logFile, 2)
}

// typeWithHook starts sh interactively with a stub cmdtime on PATH that logs
// how it was called, runs setup, loads the hook and types input. It returns
// the shell's output and the file the recorder calls are logged to.
func typeWithHook(t *testing.T, sh, setup, input string) (out, logFile string) {
	t.Helper()
	if testing.Short() {
		t.Skip("starts interactive shells")
	}
	argv := append(shellCmd(t, sh), "-i")
	dir := t.TempDir()
	logFile = filepath.Join(dir, "calls")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + logFile + "'\n"
	if err := os.WriteFile(filepath.Join(dir, "cmdtime"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	script, err := Script(sh, Options{Min: 0})
	if err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(dir, "hook")
	if err := os.WriteFile(hook, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HISTFILE="+filepath.Join(dir, "history"),
		"PROMPT_COMMAND=",
	)
	cmd.Stdin = strings.NewReader(setup + "source " + hook + "\n" + input)
	// The shell exits with the status of the last command typed.
	b, err := cmd.CombinedOutput()
	if _, ok := err.(*exec.ExitError); err != nil && !ok {
		t.Fatalf("%s: %v\n%s", sh, err, b)
	}
	return string(b), logFile
}

// checkRecorded checks that exactly the commands typed by runHook were
// recorded, each once, with the right exit status.
func checkRecorded(t *testing.T, calls []string) {
	t.Helper()
	if len(calls) != 2 {
		t.Errorf("got %d recorder calls, want 2:\n%s", len(calls), strings.Join(calls, "\n"))
	}
	want := map[string]string{"echo hi | cat": "--exit 0", "false": "--exit 1"}
	for _, c := range calls {
		if strings.Contains(c, "__cmdtime") || strings.Contains(c, "source ") {
			t.Errorf("recorded a hook command: %s", c)
			continue
		}
		for name, exit := range want {
			if strings.HasPrefix(c, "record --cmd "+name+" --start ") && strings.Contains(c, exit) {
				delete(want, name)
			}
		}
	}
	for name := range want {
		t.Errorf("%q not recorded as expected; calls:\n%s", name, strings.Join(calls, "\n"))
	}
}

// waitForLines waits for the background recorders to write n lines.
func waitForLines(t *testing.T, path string, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(path)
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(data) > 0 && len(lines) >= n {
			time.Sleep(100 * time.Millisecond) // catch any unexpected extra calls
			data, _ = os.ReadFile(path)
			return strings.Split(strings.TrimSpace(string(data)), "\n")
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d recorder calls, got:\n%s", n, data)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
