package codexllm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Request is one Stream run.
type Request struct {
	Prompt       string
	SystemPrompt string
	// Resume continues the thread with this ID (`codex exec resume <id>`).
	Resume string
}

// Event is one line of `codex exec --json` output.
type Event struct {
	// Type is the line's type: thread.started, turn.started, item.started,
	// item.updated, item.completed, turn.completed, turn.failed, error.
	Type     string
	ThreadID string
	// Item is set on the item.* lines.
	Item *Item
	// Message is an error line's message, or a failed turn's.
	Message string
	Raw     json.RawMessage
}

// Item is one thread item: agent_message, reasoning, command_execution,
// file_change, mcp_tool_call, web_search, todo_list, error, and others the
// CLI adds (see Raw).
type Item struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Text   string `json:"text,omitempty"`
	Status string `json:"status,omitempty"`
	// Command, ExitCode, and Output are a command_execution's.
	Command  string `json:"command,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Output   string `json:"aggregated_output,omitempty"`
	// Changes are a file_change's files.
	Changes []FileChange `json:"changes,omitempty"`
	// Server and Tool name an mcp_tool_call; Query is a web_search's.
	Server  string          `json:"server,omitempty"`
	Tool    string          `json:"tool,omitempty"`
	Query   string          `json:"query,omitempty"`
	Message string          `json:"message,omitempty"`
	Raw     json.RawMessage `json:"-"`
}

// FileChange is one file a file_change item touched.
type FileChange struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// Result is how a Stream run ended.
type Result struct {
	// Text is the last agent message.
	Text     string
	ThreadID string
	Duration time.Duration
	// InputTokens and OutputTokens sum the run's turns.
	InputTokens  int
	OutputTokens int
}

// Stream runs `codex exec --json` (or `codex exec resume`) and hands each
// line of its output to onEvent as it arrives. Unlike Generate the thread is
// kept (no --ephemeral), so the returned ThreadID can be resumed; it is set
// whenever the CLI named one, also when the run failed.
func (c *Client) Stream(ctx context.Context, req Request, onEvent func(Event)) (Result, error) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	label := c.Label
	if label == "" {
		label = "codexllm"
	}
	bin := strings.TrimSpace(c.Bin)
	if bin == "" {
		var err error
		if bin, err = FindExecutable(); err != nil {
			return Result{}, err
		}
	}
	prompt := WrapSystemPrompt(req.SystemPrompt, req.Prompt)
	log.Printf("[%s] starting codex CLI stream (model=%s, effort=%s, prompt_len=%d, resume=%q)", label, c.Model, c.ReasoningEffort, len(prompt), req.Resume)
	started := time.Now()

	cmd := exec.CommandContext(ctx, bin, c.streamArgs(strings.TrimSpace(req.Resume))...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Stdin = strings.NewReader(prompt)
	cmd.Dir = c.Dir
	switch {
	case c.Environ != nil:
		cmd.Env = append(slices.Clone(c.Environ), c.Env...)
	case len(c.Env) > 0:
		cmd.Env = append(os.Environ(), c.Env...)
	}
	if c.PrepareCommand != nil {
		if err := c.PrepareCommand(ctx, cmd); err != nil {
			return Result{}, fmt.Errorf("%s: prepare codex command: %w", label, err)
		}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, fmt.Errorf("%s: failed to create stdout pipe: %w", label, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return Result{}, fmt.Errorf("%s: failed to create stderr pipe: %w", label, err)
	}
	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("%s: failed to start codex: %w", label, err)
	}

	var stderrBuf strings.Builder
	var stderrWG sync.WaitGroup
	stderrWG.Go(func() {
		s := bufio.NewScanner(stderr)
		s.Buffer(make([]byte, 0, 64*1024), 256*1024)
		for s.Scan() {
			stderrBuf.WriteString(s.Text())
			stderrBuf.WriteByte('\n')
		}
	})

	var res Result
	var failure string
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 256*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		ev, ok := ParseEvent([]byte(line))
		if !ok {
			continue
		}
		if ev.ThreadID != "" {
			res.ThreadID = ev.ThreadID
		}
		if text, ok := parseCodexStreamLine(line); ok {
			res.Text = text
		}
		var msg codexStreamMessage
		if json.Unmarshal([]byte(line), &msg) == nil && msg.Type == "turn.completed" && msg.Usage != nil {
			res.InputTokens += msg.Usage.InputTokens
			res.OutputTokens += msg.Usage.OutputTokens
		}
		failure = codexFailure(line, failure)
		if onEvent != nil {
			onEvent(ev)
		}
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		_, _ = io.Copy(io.Discard, stdout)
	}
	stderrWG.Wait()
	res.Duration = time.Since(started)
	elapsed := res.Duration.Round(time.Millisecond)
	waitErr := cmd.Wait()
	switch {
	case waitErr != nil && ctx.Err() != nil:
		return res, ctx.Err()
	case waitErr != nil:
		reason := failure
		if reason == "" {
			reason = lastLines(stderrBuf.String(), 5)
		}
		msg := fmt.Sprintf("%s: codex exited with error after %s: %v", label, elapsed, waitErr)
		if reason != "" {
			msg = fmt.Sprintf("%s: codex exited with error after %s (%v): %s", label, elapsed, waitErr, reason)
		}
		return res, &RunError{Msg: msg, Exit: waitErr, Reason: reason}
	case scanErr != nil:
		return res, fmt.Errorf("%s: reading codex output after %s: %w", label, elapsed, scanErr)
	case strings.TrimSpace(res.Text) == "":
		reason := failure
		if reason == "" {
			reason = "no agent message"
		}
		return res, &RunError{Msg: fmt.Sprintf("%s: codex ended after %s without a reply: %s", label, elapsed, reason), Exit: fmt.Errorf("empty reply"), Reason: failure}
	}
	log.Printf("[%s] stream completed in %s (thread=%s, result_len=%d)", label, elapsed, res.ThreadID, len(res.Text))
	return res, nil
}

// streamArgs is Stream's argv. `codex exec resume` takes no -s, -p, or
// --add-dir, so the sandbox goes in as a config key on both paths and a
// resumed run keeps the directories its first run was given.
func (c *Client) streamArgs(resume string) []string {
	sandboxMode := strings.TrimSpace(c.SandboxMode)
	if sandboxMode == "" || c.NoTools {
		sandboxMode = "read-only"
	}
	args := []string{"exec"}
	if resume != "" {
		args = append(args, "resume", resume)
	}
	args = append(args, "--json", "--skip-git-repo-check",
		"-c", fmt.Sprintf("sandbox_mode=%q", sandboxMode),
		"-c", `approval_policy="never"`)
	if c.IgnoreUserConfig {
		args = append(args, "--ignore-user-config")
	}
	if c.NoTools {
		for _, o := range NoToolsOverrides {
			args = append(args, "-c", o)
		}
	} else {
		if c.WebSearch {
			args = append(args, "-c", "tools.web_search=true")
		}
		for _, o := range c.ConfigOverrides {
			args = append(args, "-c", o)
		}
	}
	if resume == "" {
		if c.Profile != "" {
			args = append(args, "-p", c.Profile)
		}
		for _, d := range c.AddDirs {
			args = append(args, "--add-dir", d)
		}
	}
	if c.Model != "" {
		args = append(args, "-m", c.Model)
	}
	if c.ReasoningEffort != "" {
		args = append(args, "-c", fmt.Sprintf("model_reasoning_effort=%q", c.ReasoningEffort))
	}
	return append(args, "-")
}

// ParseEvent reads one `codex exec --json` line; ok is false when it is not
// a JSON object with a type.
func ParseEvent(line []byte) (Event, bool) {
	var raw struct {
		Type     string            `json:"type"`
		ThreadID string            `json:"thread_id"`
		Message  string            `json:"message"`
		Item     json.RawMessage   `json:"item"`
		Error    *codexErrorDetail `json:"error"`
	}
	if err := json.Unmarshal(line, &raw); err != nil || raw.Type == "" {
		return Event{}, false
	}
	ev := Event{Type: raw.Type, ThreadID: raw.ThreadID, Message: raw.Message, Raw: append(json.RawMessage(nil), line...)}
	if raw.Error != nil && ev.Message == "" {
		ev.Message = raw.Error.Message
	}
	if len(raw.Item) > 0 && string(raw.Item) != "null" {
		var it Item
		if json.Unmarshal(raw.Item, &it) == nil {
			it.Raw = append(json.RawMessage(nil), raw.Item...)
			ev.Item = &it
		}
	}
	return ev, true
}

// lastLines is the last n non-empty lines of s.
func lastLines(s string, n int) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
