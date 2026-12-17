// Package runner adapts cake's stream-json process interface.
package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/travisennis/cake-bot/internal/envfile"
)

type Runner struct {
	Binary  string
	Env     []string
	AddDirs []string
}

// Usage is the provider-reported token usage for one cake turn.
type Usage struct {
	InputTokens       uint64
	CachedInputTokens uint64
	OutputTokens      uint64
	ReasoningTokens   uint64
	TotalTokens       uint64
}

// Result is the terminal state of one cake turn. ExitCode is -1 when cake
// never produced a process exit status. Stderr is bounded and trimmed.
type Result struct {
	SessionID         string
	Text              string
	Stderr            string
	ExitCode          int
	Canceled          bool
	Err               error
	DurationMS        uint64
	TurnCount         uint32
	ToolCallCount     uint32
	Usage             Usage
	PermissionDenials []string
	Model             string
	ModelConfig       string
	Compactions       []CompactionSummary
	ImageFallback     string
}

const (
	ImageFallbackUnsupported = "unsupported"
	ImageFallbackOneShot     = "one_shot"
	ImageFallbackRejected    = "rejected"
)

type usageRecord struct {
	InputTokens        uint64 `json:"input_tokens"`
	InputTokensDetails struct {
		CachedTokens uint64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens        uint64 `json:"output_tokens"`
	OutputTokensDetails struct {
		ReasoningTokens uint64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	TotalTokens uint64 `json:"total_tokens"`
}

const (
	inputErrorExitCode    = 3
	contextMismatchStderr = "Session context mismatch: context for session "
)

// ContextMismatch reports whether cake rejected a resume because the
// session's context identity changed. Exit code 3 alone is not enough: other
// input errors share it, so the stable prefix of cake's diagnostic is also
// required. The warning-only strict-drift diagnostic is excluded.
func (r Result) ContextMismatch() bool {
	return r.ExitCode == inputErrorExitCode &&
		!r.Canceled &&
		strings.Contains(r.Stderr, contextMismatchStderr) &&
		!strings.Contains(r.Stderr, "--strict-context-drift")
}

// Tool events can contain base64 images even though the bridge ignores them.
// Keep a finite bound while allowing ordinary image-bearing results.
const maxEvent = 64 << 20
const maxStderr = 16 << 10
const terminationGrace = 2 * time.Second

type boundedBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	if remaining := maxStderr - len(b.data); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		b.data = append(b.data, p...)
	}
	return n, nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}

// Run returns the final task result. Every non-empty assistant message is
// passed to onAssistant as it arrives. Function call names are passed to
// onTool; arguments and tool outputs are deliberately ignored. onSession runs
// before any further event is read.
func (r Runner) Run(ctx context.Context, dir, sessionID, prompt string, onSession, onAssistant, onTool func(string) error) Result {
	return r.RunEvents(ctx, Request{Dir: dir, SessionID: sessionID, Prompt: prompt}, Events{
		OnSession:   onSession,
		OnAssistant: onAssistant,
		OnTool:      onTool,
	})
}

// RunEvents runs one one-shot cake turn and reports synchronous lifecycle
// callbacks. Request.Lane is ignored by the one-shot runner.
func (r Runner) RunEvents(ctx context.Context, req Request, events Events) Result {
	result := Result{SessionID: req.SessionID, ExitCode: -1}
	if len(req.Images) > 0 {
		result.ImageFallback = ImageFallbackOneShot
	}
	if err := ctx.Err(); err != nil {
		result.Canceled = true
		result.Err = err
		return result
	}
	binary := r.Binary
	if binary == "" {
		binary = "cake"
	}
	args := []string{"--output-format", "stream-json"}
	for _, dir := range r.AddDirs {
		if dir != "" {
			args = append(args, "--add-dir", dir)
		}
	}
	if req.SessionID != "" {
		args = append(args, "--resume", req.SessionID)
	}
	args = append(args, "-")
	cmd := exec.Command(binary, args...)
	cmd.Dir = req.Dir
	cmd.Stdin = strings.NewReader(req.Prompt)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	baseEnv := r.Env
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	cmd.Env = envfile.Remove(baseEnv, "TELEGRAM_BOT_TOKEN", "CAKE_INTERACTION_CHANNEL")
	// Hooks use this explicit marker to add channel-specific developer context.
	cmd.Env = append(cmd.Env, "CAKE_INTERACTION_CHANNEL=telegram")
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		result.Err = err
		return result
	}
	defer stdoutR.Close()
	defer stdoutW.Close()
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		result.Err = err
		return result
	}
	defer stderrR.Close()
	defer stderrW.Close()
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	if err = cmd.Start(); err != nil {
		result.Err = fmt.Errorf("start cake: %w", err)
		return result
	}
	stdoutW.Close()
	stderrW.Close()
	abort := make(chan struct{})
	finished := make(chan struct{})
	watcherDone := make(chan struct{})
	var abortOnce sync.Once
	stop := func() { abortOnce.Do(func() { close(abort) }) }
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
		case <-abort:
		case <-finished:
			return
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		timer := time.NewTimer(terminationGrace)
		defer timer.Stop()
		select {
		case <-finished:
		case <-timer.C:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}()
	var stderr boundedBuffer
	stderrDone := make(chan struct{})
	go func() { _, _ = io.Copy(&stderr, stderrR); close(stderrDone) }()
	parsed := make(chan Result, 1)
	go func() {
		out := Result{SessionID: req.SessionID, ImageFallback: result.ImageFallback}
		state := newStreamState(&out, events)
		scanner := bufio.NewScanner(stdoutR)
		scanner.Buffer(make([]byte, 64<<10), maxEvent)
		for scanner.Scan() {
			var frame wireFrame
			if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
				state.result.Err = fmt.Errorf("invalid cake stream: %w", err)
				stop()
				break
			}
			if err := state.handle(&frame, time.Now()); err != nil {
				state.result.Err = err
				stop()
				break
			}
			if state.result.Err != nil {
				stop()
				break
			}
		}
		if err := scanner.Err(); err != nil && state.result.Err == nil {
			if errors.Is(err, bufio.ErrTooLong) {
				state.result.Err = fmt.Errorf("read cake stream: event exceeds %d MiB limit", maxEvent>>20)
			} else {
				state.result.Err = fmt.Errorf("read cake stream: %w", err)
			}
			stop()
		}
		if !state.complete && state.result.Err == nil {
			state.result.Err = errors.New("cake stream ended without task_complete")
			stop()
		}
		if err := state.finish(time.Now()); err != nil && state.result.Err == nil {
			state.result.Err = err
			stop()
		}
		parsed <- state.takeResult()
	}()
	waitErr := cmd.Wait()
	close(finished)
	<-watcherDone
	// A child may retain stdout/stderr after cake exits. Kill its process group,
	// then close our readers so such descriptors cannot hold the bridge open.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	select {
	case result = <-parsed:
	case <-time.After(time.Second):
		stdoutR.Close()
		result = <-parsed
	}
	stderrR.Close()
	<-stderrDone
	result.Stderr = strings.TrimSpace(stderr.String())
	if waitErr == nil {
		result.ExitCode = 0
	} else {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			result.ExitCode = exitErr.ExitCode()
		}
	}
	if ctx.Err() != nil {
		result.Canceled = true
		result.Err = ctx.Err()
	} else if waitErr != nil && result.Err == nil {
		result.Err = fmt.Errorf("cake exited: %w", waitErr)
	}
	if result.Err != nil && result.Stderr != "" {
		result.Err = fmt.Errorf("%w (stderr: %s)", result.Err, result.Stderr)
	}
	return result
}
