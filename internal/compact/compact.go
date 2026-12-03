// Package compact runs the external cake-compact binary and decodes its
// one-document result. It is the only place cake-bot invokes the
// compactor: the compactor is an external process with a documented JSON
// contract, and the bridge never reads or writes cake session files itself.
package compact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/travisennis/cake-bot/internal/envfile"
)

const (
	// outputLimit bounds the result document. It is metadata only (ids, counts,
	// estimates), so this only guards against a pathological or wrong binary.
	outputLimit = 1 << 20 // 1 MiB
	// stderrLimit bounds the retained error tail, matching the cake runner.
	stderrLimit = 8 * 1024
	// waitDelay bounds teardown after cancellation: a compactor that ignores
	// SIGTERM, or a summarizer descendant that inherited stdout, cannot hang
	// the bridge.
	waitDelay = 3 * time.Second
)

// Options configures one `cake-compact compact` invocation.
type Options struct {
	// Bin is the compactor executable.
	Bin string
	// Cwd is the working directory the compactor runs in, so the compactor
	// resolves its own relative -cake-bin and cake data root against it.
	Cwd string
	// SessionID is the session to compact in place.
	SessionID string
	// CakeBin is passed through as -cake-bin; empty lets the compactor resolve
	// its own default.
	CakeBin string
	// ThresholdPercent and KeepTokens are passed through. Zero omits the flag
	// and lets the compactor apply its own default.
	ThresholdPercent int
	KeepTokens       int
	// DebugLog receives a content-free lifecycle line when set.
	DebugLog io.Writer
	// Env is the base environment for the compactor. Nil inherits the
	// bridge's process environment. The bot token and channel marker are
	// removed before the child starts.
	Env []string

	// waitDelay overrides the teardown bound; zero keeps the production value.
	waitDelay time.Duration
}

// Args returns the compactor CLI arguments. -threshold is always present: the
// bridge invokes the compactor after every clean turn and the compactor decides
// whether the session is over the line.
func (o Options) Args() []string {
	args := []string{"compact", "-json", "-threshold"}
	if o.ThresholdPercent > 0 {
		args = append(args, "-threshold-percent", fmt.Sprint(o.ThresholdPercent))
	}
	if o.KeepTokens > 0 {
		args = append(args, "-keep-tokens", fmt.Sprint(o.KeepTokens))
	}
	if o.CakeBin != "" {
		args = append(args, "-cake-bin", o.CakeBin)
	}
	// The session argument may be a path, so end flag parsing before it.
	return append(args, "--", o.SessionID)
}

// Document is the documented `cake-compact compact -json` result the bridge
// consumes. Unknown fields are ignored so a newer compactor keeps working.
type Document struct {
	Compacted       bool   `json:"compacted"`
	Reason          string `json:"reason"`
	SourceSessionID string `json:"source_session_id"`
	SessionID       string `json:"session_id"`
	SessionFile     string `json:"session_file"`
	InPlace         bool   `json:"in_place"`
	CheckpointID    string `json:"checkpoint_id"`
	Boundary        int    `json:"boundary"`
	BeforeTokens    int    `json:"before_tokens"`
	AfterTokens     int    `json:"after_tokens"`
	Window          int    `json:"window"`
	RetainedCount   int    `json:"retained_count"`
}

// Result is the terminal state of one compaction attempt. Document is non-nil
// only when the compactor exited 0 and emitted a decodable document.
type Result struct {
	Document *Document
	Stderr   string
	ExitCode int
	Canceled bool
	Err      error
}

// Client is the production Compactor implementation.
type Client struct{}

// Compact runs one compactor process.
func (Client) Compact(ctx context.Context, opts Options) Result {
	return Run(ctx, opts)
}

// Run runs the compactor until it exits or ctx is canceled. It never panics
// and always returns a Result; a missing binary is reported as an Err.
func Run(ctx context.Context, opts Options) Result {
	if opts.Bin == "" {
		return Result{ExitCode: -1, Err: errors.New("no compactor executable configured")}
	}
	if opts.SessionID == "" {
		return Result{ExitCode: -1, Err: errors.New("no session id configured")}
	}
	if err := ctx.Err(); err != nil {
		return Result{ExitCode: -1, Canceled: true, Err: err}
	}
	cmd := exec.Command(opts.Bin, opts.Args()...) // #nosec G204 -- the executable intentionally comes from config.
	if opts.Cwd != "" {
		cmd.Dir = opts.Cwd
	}
	cmd.Env = sanitizedEnv(opts.Env)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	delay := opts.waitDelay
	if delay <= 0 {
		delay = waitDelay
	}
	cmd.WaitDelay = delay

	stdout := &capWriter{limit: outputLimit}
	stderr := &tailBuffer{limit: stderrLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	res := Result{ExitCode: -1}
	if err := cmd.Start(); err != nil {
		res.Err = fmt.Errorf("start cake-compact: %w", err)
		return res
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()

	var waitErr error
	canceled := false
	select {
	case waitErr = <-waited:
	case <-ctx.Done():
		canceled = true
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		timer := time.NewTimer(delay)
		select {
		case waitErr = <-waited:
		case <-timer.C:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			waitErr = <-waited
		}
		timer.Stop()
	}
	// A summarizer descendant may outlive the compactor and keep inherited
	// descriptors open. Reap the whole group after the leader exits.
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	// A clean exit wins over a late cancellation, matching the cake runner.
	if waitErr == nil {
		canceled = false
	}
	res.Stderr = stderr.String()
	var exitErr *exec.ExitError
	switch {
	case waitErr == nil:
		res.ExitCode = 0
	case errors.As(waitErr, &exitErr):
		res.ExitCode = exitErr.ExitCode()
		res.Canceled = canceled
	default:
		res.Err = waitErr
	}
	if opts.DebugLog != nil {
		// Metadata only: stderr may contain session content and is already
		// bounded for the failure warning.
		fmt.Fprintf(opts.DebugLog, "compaction: session=%s exit=%d canceled=%v err=%v\n",
			opts.SessionID, res.ExitCode, res.Canceled, res.Err)
	}
	if res.ExitCode != 0 || res.Err != nil {
		return res
	}
	if stdout.overflow {
		res.Err = fmt.Errorf("compactor output exceeded %d bytes", outputLimit)
		return res
	}
	var doc Document
	if err := json.Unmarshal(stdout.buf.Bytes(), &doc); err != nil {
		res.Err = fmt.Errorf("decoding compactor output: %w", err)
		return res
	}
	res.Document = &doc
	return res
}

// sanitizedEnv removes bridge-only secrets and markers before the compactor
// starts. The compactor may launch cake as its summarizer, so the bot token and
// Telegram interaction marker must not leak into that child.
func sanitizedEnv(base []string) []string {
	if base == nil {
		base = os.Environ()
	}
	return envfile.Remove(base, "TELEGRAM_BOT_TOKEN", "CAKE_INTERACTION_CHANNEL")
}

// capWriter keeps at most limit bytes and records whether more arrived. It
// keeps the head because the document is one JSON object parsed from byte zero.
type capWriter struct {
	limit    int
	buf      bytes.Buffer
	overflow bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	room := w.limit - w.buf.Len()
	if room <= 0 {
		w.overflow = true
		return len(p), nil
	}
	if len(p) > room {
		w.buf.Write(p[:room])
		w.overflow = true
		return len(p), nil
	}
	w.buf.Write(p)
	return len(p), nil
}

// tailBuffer retains the last limit bytes of stderr, which is enough to show a
// diagnostic without letting a chatty or wrong binary grow memory.
type tailBuffer struct {
	limit     int
	buf       []byte
	truncated bool
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n > b.limit {
		b.truncated = true
		p = p[n-b.limit:]
	}
	b.buf = append(b.buf, p...)
	if overflow := len(b.buf) - b.limit; overflow > 0 {
		b.truncated = true
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:b.limit]
	}
	return n, nil
}

// String returns the retained tail, trimmed, with an ellipsis marking any
// dropped output and a cut kept on a rune boundary.
func (b *tailBuffer) String() string {
	buf := b.buf
	if b.truncated {
		for len(buf) > 0 && !utf8.RuneStart(buf[0]) {
			buf = buf[1:]
		}
	}
	s := strings.TrimSpace(string(buf))
	if b.truncated {
		return "…" + s
	}
	return s
}
