package claudellm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const streamScript = `#!/bin/sh
cat > "$STDIN_CAPTURE_FILE"
: > "$ARGS_CAPTURE_FILE"
for arg in "$@"; do printf '%s\n' "$arg" >> "$ARGS_CAPTURE_FILE"; done
printf '%s\n' "$EXTRA" > "$ENV_CAPTURE_FILE"
printf '%s\n' "${INHERITED-unset}" >> "$ENV_CAPTURE_FILE"
cat <<'EOF'
{"type":"system","subtype":"init","session_id":"s-1"}
{"type":"assistant","session_id":"s-1","message":{"content":[{"type":"text","text":"Looking."},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}}
{"type":"user","session_id":"s-1","message":{"content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":[{"type":"text","text":"boom"}]}]}}
{"type":"assistant","session_id":"s-1","parent_tool_use_id":"t0","message":{"content":[{"type":"tool_use","id":"t2","name":"Read","input":{"file_path":"a"}}]}}
not json
{"type":"result","subtype":"success","session_id":"s-1","result":"done","is_error":false,"num_turns":3,"duration_ms":1500,"total_cost_usd":0.25}
EOF
`

func TestStreamPassesEveryEventAndTheResult(t *testing.T) {
	tmp := t.TempDir()
	stdinFile, argsFile, envFile := filepath.Join(tmp, "stdin"), filepath.Join(tmp, "args"), filepath.Join(tmp, "env")
	bin := filepath.Join(tmp, "my-claude")
	if err := os.WriteFile(bin, []byte(streamScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INHERITED", "yes")
	c := &Client{
		Bin:            bin,
		Model:          "opus",
		SettingSources: "project,local",
		AddDirs:        []string{"/skills", " "},
		Environ: []string{
			"PATH=" + os.Getenv("PATH"),
			"STDIN_CAPTURE_FILE=" + stdinFile, "ARGS_CAPTURE_FILE=" + argsFile, "ENV_CAPTURE_FILE=" + envFile,
		},
		Env: []string{"EXTRA=on"},
	}
	var events []Event
	res, err := c.Stream(context.Background(), Request{Prompt: "the prompt", Resume: "s-0"}, func(ev Event) { events = append(events, ev) })
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if res.Text != "done" || res.SessionID != "s-1" || res.NumTurns != 3 || res.CostUSD != 0.25 || res.Duration.Seconds() != 1.5 {
		t.Errorf("result = %+v", res)
	}
	if got := strings.Join(readLines(t, argsFile), " "); got != "-p --output-format stream-json --verbose --dangerously-skip-permissions --model opus --setting-sources project,local --add-dir /skills --resume s-0" {
		t.Errorf("argv = %q", got)
	}
	if got, _ := os.ReadFile(stdinFile); string(got) != "the prompt" {
		t.Errorf("stdin = %q", got)
	}
	if env := readLines(t, envFile); env[0] != "on" || env[1] != "unset" {
		t.Errorf("child env EXTRA=%q INHERITED=%q, want on and unset (Environ replaces the environment)", env[0], env[1])
	}
	if len(events) != 5 {
		t.Fatalf("events = %d, want 5", len(events))
	}
	a := events[1].Blocks
	if len(a) != 2 || a[0].Text != "Looking." || a[1].Name != "Bash" || string(a[1].Input) != `{"command":"ls"}` {
		t.Errorf("assistant blocks = %+v", a)
	}
	if r := events[2].Blocks[0]; r.Type != "tool_result" || r.ToolUseID != "t1" || !r.IsError || r.Content != "boom" {
		t.Errorf("tool result = %+v", r)
	}
	if events[3].ParentToolUseID != "t0" {
		t.Errorf("subagent parent = %q", events[3].ParentToolUseID)
	}
	if events[4].Result == nil || events[4].Result.Text != "done" {
		t.Errorf("last event = %+v", events[4])
	}
}

func TestStreamReportsAFailedResultWithItsSession(t *testing.T) {
	stageFakeClaude(t, `#!/bin/sh
echo '{"type":"system","subtype":"init","session_id":"s-9"}'
echo '{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: 529 overloaded"}'
exit 1
`)
	res, err := (&Client{}).Stream(context.Background(), Request{Prompt: "p"}, nil)
	if err == nil || !errors.Is(err, ErrBusy) {
		t.Fatalf("err = %v, want ErrBusy", err)
	}
	if res.SessionID != "s-9" {
		t.Errorf("session = %q, want s-9 kept for a resume", res.SessionID)
	}
}

func TestStreamFailsAnErrorResultThatExitedZero(t *testing.T) {
	stageFakeClaude(t, `#!/bin/sh
echo '{"type":"result","subtype":"error_max_turns","is_error":true,"session_id":"s-2"}'
`)
	res, err := (&Client{}).Stream(context.Background(), Request{Prompt: "p"}, nil)
	var re *RunError
	if !errors.As(err, &re) || re.Reason != "error_max_turns" || res.SessionID != "s-2" {
		t.Fatalf("err = %v, res = %+v", err, res)
	}
}

func TestStreamFailsWithoutAResult(t *testing.T) {
	stageFakeClaude(t, "#!/bin/sh\necho '{\"type\":\"system\",\"session_id\":\"s\"}'\n")
	if _, err := (&Client{}).Stream(context.Background(), Request{Prompt: "p"}, nil); err == nil || !strings.Contains(err.Error(), "without a result") {
		t.Fatalf("err = %v", err)
	}
}

func TestStreamUsesStderrWhenNoResultSaysWhy(t *testing.T) {
	stageFakeClaude(t, "#!/bin/sh\necho 'Not logged in' >&2\nexit 2\n")
	_, err := (&Client{}).Stream(context.Background(), Request{Prompt: "p"}, nil)
	if err == nil || !strings.Contains(err.Error(), "Not logged in") {
		t.Fatalf("err = %v", err)
	}
}

func TestParseEventReadsStringContent(t *testing.T) {
	ev, ok := ParseEvent([]byte(`{"type":"user","message":{"content":"hi"}}`))
	if !ok || len(ev.Blocks) != 1 || ev.Blocks[0].Text != "hi" {
		t.Fatalf("ev = %+v ok=%v", ev, ok)
	}
	if _, ok := ParseEvent([]byte(`{"x":1}`)); ok {
		t.Error("a line without a type parsed")
	}
}
