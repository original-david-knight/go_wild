package claudellm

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

// Client wraps the `claude` CLI for text generation.
type Client struct {
	Model           string        // e.g. "opus", "sonnet"
	Effort          string        // low, medium, high, xhigh, max; "" passes no flag
	MCPConfigPath   string        // optional path to MCP server config JSON
	AllowedTools    string        // optional comma-separated list of allowed tools
	Tools           []string      // nil = default built-ins, empty = disable built-ins
	StrictMCPConfig bool          // when true, ignore all MCP configs except MCPConfigPath
	DisallowedTools []string      // optional list of disallowed tools
	OutputStylePath string        // optional path to a .md output style file (strips default SE prompt)
	Timeout         time.Duration // per-call timeout (0 = no limit, uses parent context only)
	Label           string        // optional label for log lines (e.g. "planner", "synthesizer")
	Dir             string        // optional working directory for the claude process ("" = inherit)
	Env             []string      // optional extra KEY=VALUE pairs appended to the inherited environment
	// Environ, when not nil, is the whole environment the CLI starts from in
	// place of this process's; Env is still appended to it.
	Environ []string
	// Bin is the CLI to run; "" finds claude or claude-code in PATH.
	Bin string
	// AddDirs are directories beside Dir the session may use (--add-dir).
	AddDirs []string
	// SettingSources limits the settings the CLI loads (--setting-sources):
	// "project,local" leaves out the user's own settings, hooks, plugins,
	// and skills. "" loads every source.
	SettingSources string
	// PermissionMode is the CLI's --permission-mode. "dontAsk" refuses every
	// tool that AllowedTools does not name. "" skips permission checks.
	PermissionMode string
	// Settings is a settings file, or settings as JSON, for this run
	// (--settings). It replaces the settings OutputStylePath would pass.
	Settings string
	// PrepareCommand can place the CLI in a caller-owned process scope before
	// it starts. It must leave the configured cancellation behavior intact.
	PrepareCommand func(context.Context, *exec.Cmd) error
}

// Generate runs `claude -p` with the given prompt and optional system prompt,
// returning the final text output.
func (c *Client) Generate(ctx context.Context, prompt, systemPrompt string) (string, error) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}

	label := c.label()
	bin, err := c.executable()
	if err != nil {
		return "", err
	}
	args := c.args(systemPrompt, "")

	log.Printf("[%s] starting claude CLI (model=%s, effort=%s, prompt_len=%d)", label, c.Model, c.Effort, len(prompt))
	started := time.Now()

	cmd, err := c.command(ctx, bin, args, prompt)
	if err != nil {
		return "", fmt.Errorf("%s: prepare claude command: %w", label, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("%s: failed to create stdout pipe: %w", label, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("%s: failed to create stderr pipe: %w", label, err)
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("%s: failed to start claude: %w", label, err)
	}

	// Drain stderr in background.
	var stderrBuf strings.Builder
	var stderrWG sync.WaitGroup
	stderrWG.Go(func() {
		s := bufio.NewScanner(stderr)
		s.Buffer(make([]byte, 0, 64*1024), 256*1024)
		for s.Scan() {
			line := s.Text()
			stderrBuf.WriteString(line)
			stderrBuf.WriteByte('\n')
			log.Printf("[%s] stderr: %s", label, line)
		}
	})

	var result, failure string
	lastEventTime := time.Now()
	eventCount := 0
	scanner := bufio.NewScanner(stdout)
	// One stream-json event carries a whole assistant message, so a line can
	// run to megabytes; a cap the stream exceeds used to end this loop
	// silently and present as a hung run.
	scanner.Buffer(make([]byte, 0, 256*1024), 16*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		eventCount++
		lastEventTime = time.Now()
		logStreamEvent(label, line, eventCount)
		text, ok := parseStreamLine(line)
		if ok {
			result = text
		}
		failure = streamFailure(line, failure)
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		// The child may still be writing; drain so it can exit instead of
		// blocking on a full pipe until the timeout.
		_, _ = io.Copy(io.Discard, stdout)
	}

	// Wait closes the pipe, so the reader has to reach EOF first.
	stderrWG.Wait()
	elapsed := time.Since(started).Round(time.Millisecond)
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			log.Printf("[%s] context canceled after %s (events=%d, last_event=%s ago)", label, elapsed, eventCount, time.Since(lastEventTime).Round(time.Millisecond))
			return "", ctx.Err()
		}
		stderrStr := strings.TrimSpace(stderrBuf.String())
		if stderrStr != "" {
			log.Printf("[%s] stderr output: %s", label, stderrStr)
		}
		msg := fmt.Sprintf("%s: claude exited with error after %s: %v", label, elapsed, err)
		if failure != "" {
			msg = fmt.Sprintf("%s: claude exited with error after %s (%v): %s", label, elapsed, err, failure)
		}
		return "", &RunError{Msg: msg, Exit: err, Reason: failure}
	}

	if scanErr != nil {
		return "", fmt.Errorf("%s: reading claude output after %s: %w", label, elapsed, scanErr)
	}
	log.Printf("[%s] completed in %s (events=%d, result_len=%d)", label, elapsed, eventCount, len(result))

	if strings.TrimSpace(result) == "" {
		return "", fmt.Errorf("%s: claude returned empty response after %s", label, elapsed)
	}
	return result, nil
}

// label is the client's log label.
func (c *Client) label() string {
	if c.Label == "" {
		return "claudellm"
	}
	return c.Label
}

// executable is the CLI to run: Bin when set, else the one FindExecutable finds.
func (c *Client) executable() (string, error) {
	if b := strings.TrimSpace(c.Bin); b != "" {
		return b, nil
	}
	return FindExecutable()
}

// args is the CLI's argv for one run. The prompt goes in on stdin, not argv:
// a job prompt carrying a full item feed can run to megabytes, past the OS
// ARG_MAX, and `claude -p` with no positional prompt reads it from stdin.
// resume, when set, continues that session.
func (c *Client) args(systemPrompt, resume string) []string {
	args := []string{"-p", "--output-format", "stream-json", "--verbose"}
	if m := strings.TrimSpace(c.PermissionMode); m != "" {
		args = append(args, "--permission-mode", m)
	} else {
		args = append(args, "--dangerously-skip-permissions")
	}
	if c.Model != "" {
		args = append(args, "--model", c.Model)
	}
	if c.Effort != "" {
		args = append(args, "--effort", c.Effort)
	}
	if strings.TrimSpace(systemPrompt) != "" {
		args = append(args, "--system-prompt", strings.TrimSpace(systemPrompt))
	}
	if strings.TrimSpace(c.MCPConfigPath) != "" {
		args = append(args, "--mcp-config", strings.TrimSpace(c.MCPConfigPath))
	}
	if c.StrictMCPConfig {
		args = append(args, "--strict-mcp-config")
	}
	if strings.TrimSpace(c.AllowedTools) != "" {
		args = append(args, "--allowedTools", strings.TrimSpace(c.AllowedTools))
	}
	if c.Tools != nil {
		toolsArg := ""
		if len(c.Tools) > 0 {
			toolsArg = strings.Join(c.Tools, ",")
		}
		args = append(args, "--tools", toolsArg)
	}
	if len(c.DisallowedTools) > 0 {
		args = append(args, "--disallowedTools", strings.Join(c.DisallowedTools, ","))
	}
	if set := strings.TrimSpace(c.Settings); set != "" {
		args = append(args, "--settings", set)
	} else if strings.TrimSpace(c.OutputStylePath) != "" {
		args = append(args, "--settings", fmt.Sprintf(`{"outputStyle":"%s"}`, strings.TrimSpace(c.OutputStylePath)))
	}
	if s := strings.TrimSpace(c.SettingSources); s != "" {
		args = append(args, "--setting-sources", s)
	}
	for _, d := range c.AddDirs {
		if d = strings.TrimSpace(d); d != "" {
			args = append(args, "--add-dir", d)
		}
	}
	if r := strings.TrimSpace(resume); r != "" {
		args = append(args, "--resume", r)
	}
	return args
}

// command is the CLI process for one run, not yet started.
func (c *Client) command(ctx context.Context, bin string, args []string, prompt string) (*exec.Cmd, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	// The CLI's tools run in its process group, so a cancel or a timeout
	// stops a build the agent started through its shell, not only the CLI.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Stdin = strings.NewReader(prompt)
	if c.Dir != "" {
		cmd.Dir = c.Dir
	}
	switch {
	case c.Environ != nil:
		cmd.Env = append(slices.Clone(c.Environ), c.Env...)
	case len(c.Env) > 0:
		cmd.Env = append(os.Environ(), c.Env...)
	}
	if c.PrepareCommand != nil {
		if err := c.PrepareCommand(ctx, cmd); err != nil {
			return nil, err
		}
	}
	return cmd, nil
}

// logStreamEvent logs interesting stream events for visibility.
func logStreamEvent(label, line string, eventNum int) {
	var msg streamMessage
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return
	}
	switch msg.Type {
	case "system":
		log.Printf("[%s] event #%d: system message", label, eventNum)
	case "assistant":
		var blockTypes []string
		for _, b := range msg.Content {
			blockTypes = append(blockTypes, b.Type)
		}
		log.Printf("[%s] event #%d: assistant (blocks=%v)", label, eventNum, blockTypes)
	case "result":
		log.Printf("[%s] event #%d: result (len=%d)", label, eventNum, len(msg.Result))
	case "error":
		log.Printf("[%s] event #%d: ERROR: %.500s", label, eventNum, line)
	default:
		// Log every 50th event or unknown types to avoid flooding.
		if eventNum <= 3 || eventNum%50 == 0 {
			log.Printf("[%s] event #%d: type=%s", label, eventNum, msg.Type)
		}
	}
}

// parseStreamLine extracts text from a stream-json NDJSON line.
// Returns the accumulated text and true if this line contained text content.
func parseStreamLine(line string) (string, bool) {
	var msg streamMessage
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return "", false
	}

	// type:"result" has the final text in .result
	if msg.Type == "result" && msg.Result != "" {
		return msg.Result, true
	}

	// type:"assistant" with content blocks containing text
	if msg.Type == "assistant" {
		for _, block := range msg.Content {
			if block.Type == "text" && block.Text != "" {
				return block.Text, true
			}
		}
	}

	// content_block_delta with text delta
	if msg.Type == "content_block_delta" && msg.Delta.Type == "text_delta" && msg.Delta.Text != "" {
		// We don't accumulate deltas — we only use the final result message.
		return "", false
	}

	return "", false
}

// streamFailure returns why the run failed as of line, given the reason
// read so far: the text of a result that is an error, such as an API error
// or a spent usage limit. An exit status alone does not tell those from a
// crash, and the caller only sees the error Generate returns.
func streamFailure(line, sofar string) string {
	var msg streamMessage
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return sofar
	}
	if msg.Type == "result" && msg.IsError {
		if r := strings.TrimSpace(msg.Result); r != "" {
			return r
		}
	}
	return sofar
}

type streamMessage struct {
	Type    string         `json:"type"`
	Result  string         `json:"result,omitempty"`
	IsError bool           `json:"is_error,omitempty"`
	Content []contentBlock `json:"content,omitempty"`
	Delta   deltaBlock     `json:"delta,omitempty"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type deltaBlock struct {
	Type string `json:"type,omitempty"`
	Text string `json:"text,omitempty"`
}
