package codexllm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const streamFake = `#!/bin/sh
: > "$ARGS_CAPTURE_FILE"
for arg in "$@"; do printf '%s\n' "$arg" >> "$ARGS_CAPTURE_FILE"; done
cat > "$PROMPT_CAPTURE_FILE"
echo '{"type":"thread.started","thread_id":"t-1"}'
echo '{"type":"item.started","item":{"id":"i0","type":"command_execution","command":"ls","status":"in_progress"}}'
echo '{"type":"item.completed","item":{"id":"i0","type":"command_execution","command":"ls","exit_code":0,"status":"completed"}}'
echo '{"type":"item.completed","item":{"id":"i1","type":"file_change","changes":[{"path":"a.go","kind":"add"}],"status":"completed"}}'
echo '{"type":"item.completed","item":{"id":"i2","type":"agent_message","text":"done"}}'
echo '{"type":"turn.completed","usage":{"input_tokens":5,"output_tokens":2}}'
`

func stageStreamFake(t *testing.T) (argsFile, promptFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile, promptFile = filepath.Join(dir, "args"), filepath.Join(dir, "prompt")
	stageFakeCodex(t, streamFake)
	t.Setenv("ARGS_CAPTURE_FILE", argsFile)
	t.Setenv("PROMPT_CAPTURE_FILE", promptFile)
	return argsFile, promptFile
}

func readArgs(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

func TestStreamEventsAndResult(t *testing.T) {
	argsFile, promptFile := stageStreamFake(t)
	c := &Client{Model: "m", ReasoningEffort: "high", SandboxMode: "danger-full-access", IgnoreUserConfig: true, AddDirs: []string{"/skills"}}
	var events []Event
	res, err := c.Stream(context.Background(), Request{Prompt: "do it"}, func(e Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "done" || res.ThreadID != "t-1" || res.InputTokens != 5 || res.OutputTokens != 2 {
		t.Fatalf("result = %+v", res)
	}
	if len(events) != 6 || events[1].Item == nil || events[1].Item.Command != "ls" || events[3].Item.Changes[0].Path != "a.go" {
		t.Fatalf("events = %+v", events)
	}
	if code := events[2].Item.ExitCode; code == nil || *code != 0 {
		t.Fatalf("exit code = %v", code)
	}
	args := readArgs(t, argsFile)
	for _, want := range []string{"--json", "--ignore-user-config", `sandbox_mode="danger-full-access"`, "/skills", `model_reasoning_effort="high"`} {
		if !slices.Contains(args, want) {
			t.Errorf("argv %q lacks %q", args, want)
		}
	}
	if slices.Contains(args, "--ephemeral") || slices.Contains(args, "resume") {
		t.Errorf("a new streamed thread must be kept and fresh: %q", args)
	}
	if b, _ := os.ReadFile(promptFile); string(b) != "do it" {
		t.Errorf("prompt = %q", b)
	}
}

func TestStreamResumeArgs(t *testing.T) {
	argsFile, _ := stageStreamFake(t)
	c := &Client{Profile: "p", AddDirs: []string{"/skills"}}
	if _, err := c.Stream(context.Background(), Request{Prompt: "go on", Resume: "t-1"}, nil); err != nil {
		t.Fatal(err)
	}
	args := readArgs(t, argsFile)
	if len(args) < 3 || args[0] != "exec" || args[1] != "resume" || args[2] != "t-1" {
		t.Fatalf("argv = %q", args)
	}
	for _, flag := range []string{"-s", "-p", "--add-dir"} {
		if slices.Contains(args, flag) {
			t.Errorf("codex exec resume does not take %s: %q", flag, args)
		}
	}
}

func TestStreamEnvironReplacesInherited(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "env")
	stageFakeCodex(t, "#!/bin/sh\nenv > \""+out+"\"\necho '{\"type\":\"item.completed\",\"item\":{\"id\":\"i\",\"type\":\"agent_message\",\"text\":\"ok\"}}'\n")
	t.Setenv("LEAKED_VAR", "1")
	c := &Client{Environ: []string{"PATH=" + os.Getenv("PATH")}, Env: []string{"EXTRA=2"}}
	if _, err := c.Stream(context.Background(), Request{Prompt: "x"}, nil); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	if strings.Contains(string(b), "LEAKED_VAR") || !strings.Contains(string(b), "EXTRA=2") {
		t.Fatalf("env = %s", b)
	}
}

func TestStreamFailedTurnKeepsThread(t *testing.T) {
	stageFakeCodex(t, `#!/bin/sh
echo '{"type":"thread.started","thread_id":"t-9"}'
echo '{"type":"turn.failed","error":{"message":"model not supported"}}'
exit 1
`)
	res, err := (&Client{}).Stream(context.Background(), Request{Prompt: "x"}, nil)
	var re *RunError
	if !errors.As(err, &re) || !strings.Contains(re.Reason, "model not supported") {
		t.Fatalf("err = %v", err)
	}
	if res.ThreadID != "t-9" {
		t.Fatalf("thread = %q", res.ThreadID)
	}
}

func TestStreamNoReplyIsAnError(t *testing.T) {
	stageFakeCodex(t, "#!/bin/sh\necho '{\"type\":\"thread.started\",\"thread_id\":\"t\"}'\n")
	if _, err := (&Client{}).Stream(context.Background(), Request{Prompt: "x"}, nil); err == nil {
		t.Fatal("want an error for a run with no agent message")
	}
}
