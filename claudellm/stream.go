package claudellm

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"time"
)

// Request is one Stream run.
type Request struct {
	Prompt       string
	SystemPrompt string
	// Resume continues the session with this ID (--resume).
	Resume string
}

// Event is one line of the CLI's stream-json output.
type Event struct {
	// Type is the line's type: system, assistant, user, result, and others
	// the CLI adds (rate_limit_event, ...).
	Type    string
	Subtype string
	// SessionID is the session the line belongs to.
	SessionID string
	// ParentToolUseID is set on a subagent's messages: the ID of the tool
	// call that started the subagent.
	ParentToolUseID string
	// Blocks is the content of an assistant or user message.
	Blocks []Block
	// Result is set on the result line.
	Result *Result
	// Raw is the line as the CLI wrote it.
	Raw json.RawMessage
}

// Block is one content block of a message.
type Block struct {
	// Type is text, thinking, tool_use, or tool_result.
	Type string
	// Text is a text block's text.
	Text string
	// ID, Name, and Input are a tool_use block's call.
	ID    string
	Name  string
	Input json.RawMessage
	// ToolUseID, IsError, and Content are a tool_result block's answer to
	// the call with that ID. Content is the result as text.
	ToolUseID string
	IsError   bool
	Content   string
}

// Result is how a run ended: the result line's fields.
type Result struct {
	Text       string
	SessionID  string
	Subtype    string
	IsError    bool
	NumTurns   int
	Duration   time.Duration
	CostUSD    float64
	StopReason string
}

// Stream runs `claude -p` like Generate and hands each line of its output to
// onEvent as it arrives. It returns the run's result; the session ID is set
// whenever the CLI named one, also when the run failed, so a caller can
// resume it.
func (c *Client) Stream(ctx context.Context, req Request, onEvent func(Event)) (Result, error) {
	if c.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.Timeout)
		defer cancel()
	}
	label := c.label()
	bin, err := c.executable()
	if err != nil {
		return Result{}, err
	}
	log.Printf("[%s] starting claude CLI stream (model=%s, effort=%s, prompt_len=%d, resume=%q)", label, c.Model, c.Effort, len(req.Prompt), req.Resume)
	started := time.Now()

	cmd, err := c.command(ctx, bin, c.args(req.SystemPrompt, req.Resume), req.Prompt)
	if err != nil {
		return Result{}, fmt.Errorf("%s: prepare claude command: %w", label, err)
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
		return Result{}, fmt.Errorf("%s: failed to start claude: %w", label, err)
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
	sawResult := false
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
		if ev.SessionID != "" {
			res.SessionID = ev.SessionID
		}
		if ev.Result != nil {
			sawResult = true
			sid := res.SessionID
			res = *ev.Result
			if res.SessionID == "" {
				res.SessionID = sid
			}
			if res.IsError {
				failure = strings.TrimSpace(res.Text)
				if failure == "" {
					failure = res.Subtype
				}
			}
		}
		if onEvent != nil {
			onEvent(ev)
		}
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		_, _ = io.Copy(io.Discard, stdout)
	}
	stderrWG.Wait()
	elapsed := time.Since(started).Round(time.Millisecond)
	waitErr := cmd.Wait()
	switch {
	case waitErr != nil && ctx.Err() != nil:
		return res, ctx.Err()
	case waitErr != nil:
		reason := failure
		if reason == "" {
			reason = lastLines(stderrBuf.String(), 5)
		}
		msg := fmt.Sprintf("%s: claude exited with error after %s: %v", label, elapsed, waitErr)
		if reason != "" {
			msg = fmt.Sprintf("%s: claude exited with error after %s (%v): %s", label, elapsed, waitErr, reason)
		}
		return res, &RunError{Msg: msg, Exit: waitErr, Reason: reason}
	case scanErr != nil:
		return res, fmt.Errorf("%s: reading claude output after %s: %w", label, elapsed, scanErr)
	case !sawResult:
		return res, fmt.Errorf("%s: claude ended after %s without a result", label, elapsed)
	case res.IsError:
		msg := fmt.Sprintf("%s: claude run failed after %s: %s", label, elapsed, failure)
		return res, &RunError{Msg: msg, Exit: fmt.Errorf("result %s", res.Subtype), Reason: failure}
	}
	log.Printf("[%s] stream completed in %s (turns=%d, result_len=%d)", label, elapsed, res.NumTurns, len(res.Text))
	return res, nil
}

// ParseEvent reads one stream-json line; ok is false when it is not a JSON
// object with a type.
func ParseEvent(line []byte) (Event, bool) {
	var raw struct {
		Type            string `json:"type"`
		Subtype         string `json:"subtype"`
		SessionID       string `json:"session_id"`
		ParentToolUseID string `json:"parent_tool_use_id"`
		Message         struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
		Result     string  `json:"result"`
		IsError    bool    `json:"is_error"`
		NumTurns   int     `json:"num_turns"`
		DurationMS float64 `json:"duration_ms"`
		CostUSD    float64 `json:"total_cost_usd"`
		StopReason string  `json:"stop_reason"`
	}
	if err := json.Unmarshal(line, &raw); err != nil || raw.Type == "" {
		return Event{}, false
	}
	ev := Event{
		Type:            raw.Type,
		Subtype:         raw.Subtype,
		SessionID:       raw.SessionID,
		ParentToolUseID: raw.ParentToolUseID,
		Blocks:          parseBlocks(raw.Message.Content),
		Raw:             json.RawMessage(append([]byte(nil), line...)),
	}
	if raw.Type == "result" {
		ev.Result = &Result{
			Text:       raw.Result,
			SessionID:  raw.SessionID,
			Subtype:    raw.Subtype,
			IsError:    raw.IsError,
			NumTurns:   raw.NumTurns,
			Duration:   time.Duration(raw.DurationMS * float64(time.Millisecond)),
			CostUSD:    raw.CostUSD,
			StopReason: raw.StopReason,
		}
	}
	return ev, true
}

// parseBlocks reads a message's content: a list of blocks, or a plain string
// (one text block).
func parseBlocks(content json.RawMessage) []Block {
	if len(content) == 0 {
		return nil
	}
	var text string
	if json.Unmarshal(content, &text) == nil {
		if text == "" {
			return nil
		}
		return []Block{{Type: "text", Text: text}}
	}
	var raw []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Thinking  string          `json:"thinking"`
		ID        string          `json:"id"`
		Name      string          `json:"name"`
		Input     json.RawMessage `json:"input"`
		ToolUseID string          `json:"tool_use_id"`
		IsError   bool            `json:"is_error"`
		Content   json.RawMessage `json:"content"`
	}
	if json.Unmarshal(content, &raw) != nil {
		return nil
	}
	blocks := make([]Block, 0, len(raw))
	for _, r := range raw {
		b := Block{Type: r.Type, Text: r.Text, ID: r.ID, Name: r.Name, Input: r.Input, ToolUseID: r.ToolUseID, IsError: r.IsError}
		if r.Type == "thinking" {
			b.Text = r.Thinking
		}
		if r.Type == "tool_result" {
			b.Content = resultText(r.Content)
		}
		blocks = append(blocks, b)
	}
	return blocks
}

// resultText is a tool result's content as text: a string, or the text of
// its text blocks.
func resultText(content json.RawMessage) string {
	if len(content) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// lastLines is the last n non-empty lines of s, joined by "; ".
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
	return strings.Join(lines, "; ")
}
