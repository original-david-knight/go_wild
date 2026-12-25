package claudellm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestParseStreamLineResult(t *testing.T) {
	line := `{"type":"result","result":"Hello, world!"}`
	text, ok := parseStreamLine(line)
	if !ok {
		t.Fatal("expected ok=true for result message")
	}
	if text != "Hello, world!" {
		t.Fatalf("expected %q, got %q", "Hello, world!", text)
	}
}

func TestParseStreamLineAssistant(t *testing.T) {
	line := `{"type":"assistant","content":[{"type":"text","text":"Generated output"}]}`
	text, ok := parseStreamLine(line)
	if !ok {
		t.Fatal("expected ok=true for assistant message")
	}
	if text != "Generated output" {
		t.Fatalf("expected %q, got %q", "Generated output", text)
	}
}

func TestParseStreamLineDeltaIgnored(t *testing.T) {
	line := `{"type":"content_block_delta","delta":{"type":"text_delta","text":"partial"}}`
	_, ok := parseStreamLine(line)
	if ok {
		t.Fatal("expected ok=false for delta messages")
	}
}

func TestParseStreamLineInvalidJSON(t *testing.T) {
	_, ok := parseStreamLine("not json")
	if ok {
		t.Fatal("expected ok=false for invalid JSON")
	}
}

func TestParseStreamLineEmptyResult(t *testing.T) {
	line := `{"type":"result","result":""}`
	_, ok := parseStreamLine(line)
	if ok {
		t.Fatal("expected ok=false for empty result")
	}
}

func TestParseStreamLineAssistantNoText(t *testing.T) {
	line := `{"type":"assistant","content":[{"type":"tool_use","text":""}]}`
	_, ok := parseStreamLine(line)
	if ok {
		t.Fatal("expected ok=false for non-text content block")
	}
}

func TestFindExecutableMissing(t *testing.T) {
	// This test verifies FindExecutable returns an error when the binary isn't found.
	// It will pass if claude is not in PATH, skip if it is.
	_, err := FindExecutable()
	if err == nil {
		t.Skip("claude binary found in PATH, skipping missing-binary test")
	}
	if err.Error() != "claude executable not found in PATH (tried: claude, claude-code)" {
		t.Fatalf("unexpected error: %v", err)
	}
}

// stageFakeClaude writes a shell script named "claude" to a temp dir and
// prepends that dir to PATH so FindExecutable resolves it.
func stageFakeClaude(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake-claude test uses a POSIX shell script")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "claude")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake claude: %v", err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// stageFakeClaudeCaptureArgs stages a fake claude that writes all argv entries
// (one per line) to the file at ARGS_CAPTURE_FILE and emits a minimal valid
// stream. Used to assert which CLI flags Generate() constructs.
func stageFakeClaudeCaptureArgs(t *testing.T, argsFile string) {
	t.Helper()
	stageFakeClaude(t, `#!/bin/sh
: > "$ARGS_CAPTURE_FILE"
for arg in "$@"; do
  printf '%s\n' "$arg" >> "$ARGS_CAPTURE_FILE"
done
echo '{"type":"result","result":"ok"}'
`)
	t.Setenv("ARGS_CAPTURE_FILE", argsFile)
}

func TestGeneratePrepareCommandCanRefuseLaunch(t *testing.T) {
	launched := filepath.Join(t.TempDir(), "launched")
	stageFakeClaude(t, "#!/bin/sh\ntouch \"$LAUNCHED_FILE\"\n")
	t.Setenv("LAUNCHED_FILE", launched)
	refused := errors.New("no process scope")
	c := &Client{PrepareCommand: func(_ context.Context, cmd *exec.Cmd) error {
		if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid || cmd.Cancel == nil {
			t.Fatal("command was prepared before cancellation was configured")
		}
		return refused
	}}
	_, err := c.Generate(context.Background(), "prompt", "")
	if !errors.Is(err, refused) {
		t.Fatalf("Generate() error = %v, want process scope refusal", err)
	}
	if _, err := os.Stat(launched); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("CLI launched after scope refusal: %v", err)
	}
}

// findFlagValue returns the value following flag in args, or "" if absent.
// e.g. findFlagValue(["-p","x","--model","opus"], "--model") == "opus".
func findFlagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// TestGenerate_EffortFlag verifies that Effort is passed as `--effort <effort>`
// and that an empty Effort passes no such flag, leaving the CLI's own default
// in force.
func TestGenerate_EffortFlag(t *testing.T) {
	cases := []struct {
		name   string
		effort string
		want   string // value after --effort; "" = flag absent
	}{
		{name: "empty passes no flag", effort: "", want: ""},
		{name: "xhigh", effort: "xhigh", want: "xhigh"},
		{name: "max", effort: "max", want: "max"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argsFile := filepath.Join(t.TempDir(), "args.txt")
			stageFakeClaudeCaptureArgs(t, argsFile)

			c := &Client{Label: "test", Model: "opus", Effort: tc.effort}
			if _, err := c.Generate(context.Background(), "p", ""); err != nil {
				t.Fatalf("Generate() error = %v", err)
			}
			raw, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read args file: %v", err)
			}
			args := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
			if got := findFlagValue(args, "--effort"); got != tc.want {
				t.Fatalf("--effort flag = %q, want %q (argv=%v)", got, tc.want, args)
			}
			if tc.want == "" {
				for _, a := range args {
					if a == "--effort" {
						t.Fatalf("did not expect --effort in argv with empty Effort: %v", args)
					}
				}
			}
			// The model flag is unaffected either way.
			if got := findFlagValue(args, "--model"); got != "opus" {
				t.Fatalf("--model flag = %q, want %q (argv=%v)", got, "opus", args)
			}
		})
	}
}

// stageFakeClaudeCaptureStdin stages a fake claude that copies its stdin to
// STDIN_CAPTURE_FILE and echoes a minimal result. It also records argv so a
// test can assert the prompt is NOT on the command line.
func stageFakeClaudeCaptureStdin(t *testing.T, stdinFile, argsFile string) {
	t.Helper()
	stageFakeClaude(t, `#!/bin/sh
cat > "$STDIN_CAPTURE_FILE"
: > "$ARGS_CAPTURE_FILE"
for arg in "$@"; do printf '%s\n' "$arg" >> "$ARGS_CAPTURE_FILE"; done
echo '{"type":"result","result":"ok"}'
`)
	t.Setenv("STDIN_CAPTURE_FILE", stdinFile)
	t.Setenv("ARGS_CAPTURE_FILE", argsFile)
}

// TestGenerate_PromptOnStdin is the regression guard for the ARG_MAX crash:
// a job prompt carrying a full item feed can exceed the OS argument limit, so
// the prompt must travel on stdin, never argv. A prompt larger than a typical
// ARG_MAX (~2MB) round-trips without a fork/exec "argument list too long".
func TestGenerate_PromptOnStdin(t *testing.T) {
	stdinFile := filepath.Join(t.TempDir(), "stdin.txt")
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	stageFakeClaudeCaptureStdin(t, stdinFile, argsFile)

	huge := strings.Repeat("x", 3<<20) // 3 MiB, past a typical 2 MiB ARG_MAX
	c := &Client{Label: "test", Model: "opus"}
	if _, err := c.Generate(context.Background(), huge, ""); err != nil {
		t.Fatalf("Generate() with a 3MiB prompt: %v", err)
	}
	got, err := os.ReadFile(stdinFile)
	if err != nil {
		t.Fatalf("read stdin capture: %v", err)
	}
	if len(got) != len(huge) {
		t.Fatalf("stdin got %d bytes, want %d", len(got), len(huge))
	}
	raw, _ := os.ReadFile(argsFile)
	for _, a := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if len(a) > 1024 {
			t.Fatalf("a large argument reached argv (len=%d); prompt must be on stdin", len(a))
		}
	}
}

// A run that ends on an error result reports the result's text, not only
// the exit status: "exit status 1" cannot tell an overloaded API or a spent
// usage limit from a crash.
func TestGenerate_ErrorResultInError(t *testing.T) {
	stageFakeClaude(t, `#!/bin/sh
cat > /dev/null
echo '{"type":"system"}'
echo '{"type":"result","subtype":"success","is_error":true,"result":"API Error: 529 Overloaded"}'
exit 1
`)
	c := &Client{Label: "test"}
	_, err := c.Generate(context.Background(), "prompt", "")
	if err == nil {
		t.Fatal("Generate() expected error, got nil")
	}
	if !strings.HasPrefix(err.Error(), "test: claude exited with error after ") || !strings.HasSuffix(err.Error(), "(exit status 1): API Error: 529 Overloaded") {
		t.Fatalf("Generate() error = %q, want the exit status and the result's text", err)
	}
}

func TestStreamFailure(t *testing.T) {
	cases := []struct {
		name, line, sofar, want string
	}{
		{"error result", `{"type":"result","is_error":true,"result":"Claude AI usage limit reached"}`, "", "Claude AI usage limit reached"},
		{"successful result", `{"type":"result","result":"done"}`, "", ""},
		{"error result without text", `{"type":"result","is_error":true}`, "earlier", "earlier"},
		{"other event", `{"type":"assistant"}`, "earlier", "earlier"},
		{"not json", `garbage`, "earlier", "earlier"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := streamFailure(tc.line, tc.sofar); got != tc.want {
				t.Fatalf("streamFailure() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestArgsPermissionModeReplacesSkippingPermissions(t *testing.T) {
	plain := (&Client{}).args("", "")
	if !slices.Contains(plain, "--dangerously-skip-permissions") || slices.Contains(plain, "--permission-mode") {
		t.Errorf("default args = %q", plain)
	}
	args := (&Client{PermissionMode: "dontAsk", AllowedTools: "ToolSearch", Settings: `{"hooks":{}}`, OutputStylePath: "/x.md"}).args("", "")
	if slices.Contains(args, "--dangerously-skip-permissions") {
		t.Errorf("a permission mode must not skip permissions: %q", args)
	}
	for flag, want := range map[string]string{"--permission-mode": "dontAsk", "--settings": `{"hooks":{}}`} {
		if i := slices.Index(args, flag); i < 0 || args[i+1] != want {
			t.Errorf("%s in %q, want %q", flag, args, want)
		}
	}
}
