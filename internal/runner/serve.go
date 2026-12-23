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
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/travisennis/cake-bot/internal/envfile"
)

const (
	defaultMaxResidentOwners = 4
	defaultOwnerIdleTimeout  = 10 * time.Minute
	serveReadyFrameLimit     = 64 << 20
	serveFrameBuffer         = 256
	serveShutdownGrace       = 2 * time.Second
	serveInterruptGrace      = 3 * time.Second
	serveReaderGrace         = time.Second
)

// Runtime supervises long-lived cake serve owners per lane and falls back to
// one-shot cake runs when the executable has no serve command.
type Runtime struct {
	Binary      string
	Env         []string
	AddDirs     []string
	MaxResident int
	IdleTimeout time.Duration
	Logf        func(format string, args ...any)

	mu               sync.Mutex
	lanes            map[string]*laneRuntime
	residents        int
	closed           bool
	serveUnsupported bool
	slotChanged      chan struct{}
	ownerSeq         atomic.Uint64
}

type laneRuntime struct {
	op        sync.Mutex
	owner     *serveOwner
	busy      bool
	mcpActive int
	lastUsed  time.Time
	idleTimer *time.Timer
	idleGen   uint64
}

// NewRuntime returns a Runtime using the default resident-owner bound and
// idle timeout.
func NewRuntime(binary string, env, addDirs []string) *Runtime {
	return &Runtime{
		Binary:      binary,
		Env:         env,
		AddDirs:     addDirs,
		MaxResident: defaultMaxResidentOwners,
		IdleTimeout: defaultOwnerIdleTimeout,
		slotChanged: make(chan struct{}),
	}
}

// slotChangedLocked returns the channel closed when resident-slot state changes.
// Callers must hold rt.mu.
func (rt *Runtime) slotChangedLocked() chan struct{} {
	if rt.slotChanged == nil {
		rt.slotChanged = make(chan struct{})
	}
	return rt.slotChanged
}

// notifySlotChanged wakes every reserveSlot waiter.
func (rt *Runtime) notifySlotChanged() {
	rt.mu.Lock()
	rt.notifySlotChangedLocked()
	rt.mu.Unlock()
}

// notifySlotChangedLocked broadcasts a slot-state change. Callers must hold
// rt.mu.
func (rt *Runtime) notifySlotChangedLocked() {
	if rt.slotChanged == nil {
		rt.slotChanged = make(chan struct{})
		return
	}
	close(rt.slotChanged)
	rt.slotChanged = make(chan struct{})
}

func (rt *Runtime) logf(format string, args ...any) {
	if rt.Logf != nil {
		rt.Logf(format, args...)
	}
}

func (rt *Runtime) lane(name string) *laneRuntime {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.lanes == nil {
		rt.lanes = make(map[string]*laneRuntime)
	}
	if ls := rt.lanes[name]; ls != nil {
		return ls
	}
	ls := &laneRuntime{}
	rt.lanes[name] = ls
	return ls
}

// Run sends one prompt through the lane's resident owner, starting or resuming
// it lazily. It falls back to one-shot execution when serve is unavailable.
func (rt *Runtime) Run(ctx context.Context, req Request, events Events) Result {
	if err := ctx.Err(); err != nil {
		return Result{SessionID: req.SessionID, ExitCode: -1, Canceled: true, Err: err}
	}
	rt.mu.Lock()
	closed := rt.closed
	unsupported := rt.serveUnsupported
	rt.mu.Unlock()
	if closed {
		return Result{SessionID: req.SessionID, ExitCode: -1, Err: errors.New("runner is closed")}
	}
	if unsupported {
		return rt.oneShot().RunEvents(ctx, req, events)
	}
	ls := rt.lane(req.Lane)
	ls.op.Lock()
	defer func() {
		ls.op.Unlock()
		rt.notifySlotChanged()
	}()

	rt.mu.Lock()
	closed = rt.closed
	unsupported = rt.serveUnsupported
	rt.mu.Unlock()
	if closed {
		return Result{SessionID: req.SessionID, ExitCode: -1, Err: errors.New("runner is closed")}
	}
	if unsupported {
		return rt.oneShot().RunEvents(ctx, req, events)
	}
	return rt.runLocked(ctx, ls, req, events)
}

func (rt *Runtime) oneShot() Runner {
	return Runner{Binary: rt.Binary, Env: rt.Env, AddDirs: rt.AddDirs}
}

func (rt *Runtime) runLocked(ctx context.Context, ls *laneRuntime, req Request, events Events) Result {
	rt.mu.Lock()
	ls.idleGen++
	if ls.idleTimer != nil {
		ls.idleTimer.Stop()
		ls.idleTimer = nil
	}
	existing := ls.owner
	var stale *serveOwner
	if existing != nil && (!existing.usable() || !existing.matches(req.Dir, req.SessionID)) {
		stale = existing
		ls.owner = nil
		existing = nil
	}
	if ls.owner != nil {
		ls.busy = true
	} else {
		ls.busy = false
	}
	rt.mu.Unlock()

	if stale != nil {
		rt.disposeOwner(stale, stale.usable())
		rt.releaseResident()
	}
	if existing == nil {
		owner, startup, fallback, unsupported := rt.startOwner(ctx, req, events)
		if owner == nil {
			if ctx.Err() != nil || startup.Canceled {
				return startup
			}
			if fallback {
				if unsupported {
					rt.mu.Lock()
					rt.serveUnsupported = true
					rt.mu.Unlock()
				}
				return rt.oneShot().RunEvents(ctx, req, events)
			}
			return startup
		}
		rt.mu.Lock()
		if rt.closed {
			rt.mu.Unlock()
			rt.disposeOwner(owner, true)
			rt.releaseResident()
			return Result{SessionID: req.SessionID, ExitCode: -1, Err: errors.New("runner is closed")}
		}
		ls.owner = owner
		ls.busy = true
		rt.mu.Unlock()
		existing = owner
	}

	result := existing.runTask(ctx, req, events)
	rt.mu.Lock()
	owner := ls.owner
	if owner == existing {
		ls.busy = false
		if existing.usable() {
			ls.lastUsed = time.Now()
			rt.armIdleTimerLocked(ls)
			rt.notifySlotChangedLocked()
			rt.mu.Unlock()
			return result
		}
		ls.owner = nil
		ls.lastUsed = time.Now()
		rt.notifySlotChangedLocked()
	}
	rt.mu.Unlock()
	if owner == existing {
		rt.disposeOwner(existing, false)
		rt.releaseResident()
	}
	return result
}

func (rt *Runtime) residentLimitLocked() int {
	if rt.MaxResident > 0 {
		return rt.MaxResident
	}
	return defaultMaxResidentOwners
}

func (rt *Runtime) armIdleTimerLocked(ls *laneRuntime) {
	if ls.owner == nil {
		return
	}
	timeout := rt.IdleTimeout
	if timeout <= 0 {
		timeout = defaultOwnerIdleTimeout
	}
	ls.idleGen++
	gen := ls.idleGen
	if ls.idleTimer != nil {
		ls.idleTimer.Stop()
	}
	ls.idleTimer = time.AfterFunc(timeout, func() {
		rt.expireIdle(ls, gen, timeout)
	})
}

func (rt *Runtime) expireIdle(ls *laneRuntime, gen uint64, timeout time.Duration) {
	if !ls.op.TryLock() {
		return
	}
	rt.mu.Lock()
	if rt.closed || ls.owner == nil || ls.busy || ls.mcpActive > 0 || ls.idleGen != gen || time.Since(ls.lastUsed) < timeout {
		rt.mu.Unlock()
		ls.op.Unlock()
		rt.notifySlotChanged()
		return
	}
	owner := ls.owner
	ls.owner = nil
	ls.idleTimer = nil
	rt.notifySlotChangedLocked()
	rt.mu.Unlock()
	rt.disposeOwner(owner, owner.usable())
	rt.releaseResident()
	ls.op.Unlock()
	rt.notifySlotChanged()
}

func (rt *Runtime) reserveSlot(ctx context.Context, current *laneRuntime) error {
	for {
		rt.mu.Lock()
		if rt.closed {
			rt.mu.Unlock()
			return errors.New("runner is closed")
		}
		if rt.residents < rt.residentLimitLocked() {
			rt.residents++
			rt.mu.Unlock()
			return nil
		}
		type candidate struct {
			lane     *laneRuntime
			owner    *serveOwner
			lastUsed time.Time
		}
		var candidates []candidate
		for _, ls := range rt.lanes {
			if ls == current || ls.owner == nil || ls.busy || ls.mcpActive > 0 {
				continue
			}
			candidates = append(candidates, candidate{lane: ls, owner: ls.owner, lastUsed: ls.lastUsed})
		}
		wait := rt.slotChangedLocked()
		rt.mu.Unlock()
		sort.Slice(candidates, func(i, j int) bool {
			return candidates[i].lastUsed.Before(candidates[j].lastUsed)
		})
		evicted := false
		for _, c := range candidates {
			if !c.lane.op.TryLock() {
				continue
			}
			rt.mu.Lock()
			owner := c.lane.owner
			ok := owner != nil && owner == c.owner && !c.lane.busy && c.lane.mcpActive == 0
			if ok {
				c.lane.owner = nil
				c.lane.idleGen++
				if c.lane.idleTimer != nil {
					c.lane.idleTimer.Stop()
					c.lane.idleTimer = nil
				}
			}
			rt.mu.Unlock()
			if !ok {
				c.lane.op.Unlock()
				continue
			}
			rt.disposeOwner(owner, owner.usable())
			rt.releaseResident()
			c.lane.op.Unlock()
			rt.notifySlotChanged()
			evicted = true
			break
		}
		if evicted {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait:
		}
	}
}

func (rt *Runtime) releaseResident() {
	rt.mu.Lock()
	if rt.residents > 0 {
		rt.residents--
	}
	rt.notifySlotChangedLocked()
	rt.mu.Unlock()
}

func (rt *Runtime) disposeOwner(owner *serveOwner, graceful bool) {
	if owner == nil {
		return
	}
	if err := owner.close(graceful); err != nil {
		rt.logf("retire cake serve owner for %s: %v", owner.dir, err)
	}
}

// Retire shuts down one lane's resident owner and waits for process exit.
func (rt *Runtime) Retire(ctx context.Context, lane string) error {
	ls := rt.lane(lane)
	ls.op.Lock()
	defer func() {
		ls.op.Unlock()
		rt.notifySlotChanged()
	}()
	rt.mu.Lock()
	owner := ls.owner
	ls.owner = nil
	ls.busy = false
	ls.idleGen++
	if ls.idleTimer != nil {
		ls.idleTimer.Stop()
		ls.idleTimer = nil
	}
	rt.notifySlotChangedLocked()
	rt.mu.Unlock()
	if owner == nil {
		return nil
	}
	err := owner.close(owner.usable())
	rt.releaseResident()
	return err
}

// Shutdown retires every resident owner. Call after active tasks have settled.
func (rt *Runtime) Shutdown(ctx context.Context) error {
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return nil
	}
	rt.closed = true
	rt.notifySlotChangedLocked()
	lanes := make([]*laneRuntime, 0, len(rt.lanes))
	for _, ls := range rt.lanes {
		lanes = append(lanes, ls)
	}
	rt.mu.Unlock()
	var firstErr error
	for _, ls := range lanes {
		ls.op.Lock()
		rt.mu.Lock()
		owner := ls.owner
		ls.owner = nil
		ls.busy = false
		ls.idleGen++
		if ls.idleTimer != nil {
			ls.idleTimer.Stop()
			ls.idleTimer = nil
		}
		rt.notifySlotChangedLocked()
		rt.mu.Unlock()
		if owner != nil {
			if err := owner.close(owner.usable()); err != nil && firstErr == nil {
				firstErr = err
			}
			rt.releaseResident()
		}
		ls.op.Unlock()
		rt.notifySlotChanged()
	}
	return firstErr
}

// startOwner returns a ready owner or a startup result. fallback is true only
// when the executable showed no serve protocol handshake and is safe to retry
// through the one-shot runner.
func (rt *Runtime) startOwner(ctx context.Context, req Request, events Events) (*serveOwner, Result, bool, bool) {
	if err := rt.reserveSlot(ctx, rt.lane(req.Lane)); err != nil {
		return nil, resultForContext(req, err), false, false
	}
	owner, err := startServeOwner(rt.Binary, rt.Env, rt.AddDirs, req.Dir, req.SessionID)
	if err != nil {
		rt.releaseResident()
		if ctx.Err() != nil {
			return nil, resultForContext(req, ctx.Err()), false, false
		}
		return nil, Result{SessionID: req.SessionID, ExitCode: -1, Err: err}, true, false
	}
	owner.id = fmt.Sprintf("owner-%d", rt.ownerSeq.Add(1))
	ready, handshakeSeen, err := owner.waitReady(ctx, req)
	if err != nil {
		if ctx.Err() != nil {
			owner.close(false)
			rt.releaseResident()
			result := Result{SessionID: req.SessionID, ExitCode: -1, Canceled: true, Err: ctx.Err()}
			return nil, result, false, false
		}
		exited := owner.exited()
		owner.close(false)
		rt.releaseResident()
		exitCode := owner.exitCode()
		stderr := strings.TrimSpace(owner.stderr.String())
		if exitCode >= 0 && strings.Contains(err.Error(), "closed stdout before ready") {
			err = owner.streamEndedError("ready")
		}
		result := Result{
			SessionID: req.SessionID,
			ExitCode:  exitCode,
			Stderr:    stderr,
			Err:       err,
		}
		if result.Err != nil && result.Stderr != "" && !strings.Contains(result.Err.Error(), result.Stderr) {
			result.Err = fmt.Errorf("%w (stderr: %s)", result.Err, result.Stderr)
		}
		unsupported := serveUnsupportedError(result.Stderr)
		fallback := !handshakeSeen && !result.ContextMismatch() && (unsupported || exited)
		return nil, result, fallback, unsupported
	}
	ready.ID = owner.id
	owner.ready = ready
	owner.healthy.Store(true)
	if events.OnMCP != nil {
		owner.setMCPHandler(events.OnMCP)
	}
	if events.OnReady != nil {
		if err := events.OnReady(ready); err != nil {
			owner.close(true)
			rt.releaseResident()
			if ctx.Err() != nil {
				return nil, resultForContext(req, ctx.Err()), false, false
			}
			return nil, Result{SessionID: req.SessionID, ExitCode: -1, Err: err}, false, false
		}
	}
	owner.startPump()
	return owner, Result{}, false, false
}

func resultForContext(req Request, err error) Result {
	if err == nil {
		err = context.Canceled
	}
	return Result{SessionID: req.SessionID, ExitCode: -1, Canceled: errors.Is(err, context.Canceled), Err: err}
}

func serveUnsupportedError(stderr string) bool {
	text := strings.ToLower(stderr)
	return strings.Contains(text, "unrecognized subcommand") ||
		strings.Contains(text, "unknown subcommand") ||
		strings.Contains(text, "unexpected argument") ||
		strings.Contains(text, "no such subcommand") ||
		strings.Contains(text, "unknown command")
}

func serveArgs(addDirs []string, sessionID string) []string {
	var args []string
	for _, dir := range addDirs {
		if dir != "" {
			args = append(args, "--add-dir", dir)
		}
	}
	session := sessionID
	if session == "" {
		session = "new"
	}
	return append(args, "serve", "--session", session, "--stdio")
}

type serveOwner struct {
	cmd        *exec.Cmd
	stdin      *os.File
	stdout     *os.File
	stderrFile *os.File
	dir        string
	id         string

	frames      chan *wireFrame
	taskFrames  chan *wireFrame
	pumpStop    chan struct{}
	pumpDone    chan struct{}
	pumpStarted atomic.Bool
	readerDone  chan struct{}
	stopReader  chan struct{}
	readErr     error

	stderr     boundedBuffer
	stderrDone chan struct{}

	finished      chan struct{}
	waitErr       error
	exitCodeValue int

	writeMu sync.Mutex
	discard atomic.Bool
	dropAll atomic.Bool
	healthy atomic.Bool
	closed  atomic.Bool
	seq     uint64

	mcpMu      sync.Mutex
	mcpHandler func(MCPEvent)
	mcpWaiter  *mcpWaiter

	ready Owner
}

func startServeOwner(binary string, env, addDirs []string, dir, sessionID string) (*serveOwner, error) {
	if binary == "" {
		binary = "cake"
	}
	cmd := exec.Command(binary, serveArgs(addDirs, sessionID)...) // #nosec G204 -- configured executable.
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	baseEnv := env
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	cmd.Env = envfile.Remove(baseEnv, "TELEGRAM_BOT_TOKEN", "CAKE_INTERACTION_CHANNEL")
	cmd.Env = append(cmd.Env, "CAKE_INTERACTION_CHANNEL=telegram")

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		return nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		stdoutW.Close()
		return nil, err
	}
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{stdinR, stdinW, stdoutR, stdoutW, stderrR, stderrW} {
			f.Close()
		}
		return nil, fmt.Errorf("start cake serve: %w", err)
	}
	stdinR.Close()
	stdoutW.Close()
	stderrW.Close()

	o := &serveOwner{
		cmd:        cmd,
		stdin:      stdinW,
		stdout:     stdoutR,
		stderrFile: stderrR,
		dir:        dir,
		frames:     make(chan *wireFrame, serveFrameBuffer),
		taskFrames: make(chan *wireFrame, serveFrameBuffer),
		pumpStop:   make(chan struct{}),
		pumpDone:   make(chan struct{}),
		readerDone: make(chan struct{}),
		stopReader: make(chan struct{}),
		stderrDone: make(chan struct{}),
		finished:   make(chan struct{}),
	}
	go o.readStdout()
	go o.readStderr()
	go o.wait()
	return o, nil
}

func (o *serveOwner) readStdout() {
	defer close(o.readerDone)
	defer close(o.frames)
	scanner := bufio.NewScanner(o.stdout)
	scanner.Buffer(make([]byte, 64<<10), serveReadyFrameLimit)
	for scanner.Scan() {
		select {
		case <-o.stopReader:
			return
		default:
		}
		if o.dropAll.Load() {
			continue
		}
		var frame wireFrame
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			o.readErr = fmt.Errorf("invalid cake serve stream: %w", err)
			return
		}
		select {
		case o.frames <- &frame:
		case <-o.stopReader:
			return
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			o.readErr = fmt.Errorf("read cake serve stream: frame exceeds %d MiB limit", serveReadyFrameLimit>>20)
		} else {
			o.readErr = fmt.Errorf("read cake serve stream: %w", err)
		}
	}
}

func (o *serveOwner) readStderr() {
	defer close(o.stderrDone)
	_, _ = io.Copy(&o.stderr, o.stderrFile)
}

func (o *serveOwner) wait() {
	err := o.cmd.Wait()
	o.waitErr = err
	o.exitCodeValue = -1
	if err == nil {
		o.exitCodeValue = 0
	} else {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			o.exitCodeValue = exitErr.ExitCode()
		}
	}
	if o.cmd.Process != nil {
		_ = syscall.Kill(-o.cmd.Process.Pid, syscall.SIGKILL)
	}
	close(o.finished)
}

func (o *serveOwner) exited() bool {
	select {
	case <-o.finished:
		return true
	default:
		return false
	}
}

func (o *serveOwner) exitCode() int {
	select {
	case <-o.finished:
		return o.exitCodeValue
	default:
		return -1
	}
}

func (o *serveOwner) usable() bool {
	return o.healthy.Load() && !o.exited()
}

func (o *serveOwner) matches(dir, sessionID string) bool {
	if !sameDirectory(o.dir, dir) {
		return false
	}
	return sessionID != "" && o.ready.SessionID == sessionID
}

func sameDirectory(a, b string) bool {
	cmp := func(path string) string {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return resolved
		}
		return filepath.Clean(path)
	}
	return cmp(a) == cmp(b)
}

func (o *serveOwner) writeJSON(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	o.writeMu.Lock()
	defer o.writeMu.Unlock()
	for len(data) > 0 {
		n, err := o.stdin.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func (o *serveOwner) waitReady(ctx context.Context, req Request) (Owner, bool, error) {
	handshakeSeen := false
	for {
		select {
		case frame, ok := <-o.frames:
			if !ok {
				return Owner{}, handshakeSeen, o.streamEndedError("ready")
			}
			handshakeSeen = true
			switch frame.Type {
			case "ready":
				owner, err := validateReady(frame, req)
				return owner, handshakeSeen, err
			case "serve_error":
				if frame.Fatal {
					return Owner{}, handshakeSeen, fmt.Errorf("cake serve startup failed (%s): %s", frame.Code, frame.Message)
				}
			}
		case <-ctx.Done():
			return Owner{}, handshakeSeen, ctx.Err()
		}
	}
}

func validateReady(frame *wireFrame, req Request) (Owner, error) {
	if frame.Protocol != "cake-serve" {
		return Owner{}, fmt.Errorf("cake serve protocol %q is not supported", frame.Protocol)
	}
	if frame.Version != 1 {
		return Owner{}, fmt.Errorf("cake serve protocol version %d is not supported", frame.Version)
	}
	if frame.SessionID == "" {
		return Owner{}, errors.New("cake serve ready missing session_id")
	}
	if frame.Features == nil {
		return Owner{}, errors.New("cake serve ready missing features")
	}
	if frame.CWD == "" || !sameDirectory(frame.CWD, req.Dir) {
		return Owner{}, fmt.Errorf("cake serve cwd %q does not match project directory %q", frame.CWD, req.Dir)
	}
	if req.SessionID == "" {
		if frame.Resumed {
			return Owner{}, errors.New("cake serve resumed a session for a fresh conversation")
		}
	} else {
		if !frame.Resumed {
			return Owner{}, fmt.Errorf("cake serve did not resume saved session %q", req.SessionID)
		}
		if frame.SessionID != req.SessionID {
			return Owner{}, fmt.Errorf("cake serve resumed session %q, want %q", frame.SessionID, req.SessionID)
		}
	}
	features := append([]string(nil), (*frame.Features)...)
	return Owner{
		SessionID: frame.SessionID,
		Protocol:  frame.Protocol,
		Version:   frame.Version,
		Resumed:   frame.Resumed,
		CWD:       frame.CWD,
		Features:  features,
	}, nil
}

func (o *serveOwner) streamEndedError(stage string) error {
	if o.readErr != nil {
		return o.readErr
	}
	if o.exited() {
		stderr := strings.TrimSpace(o.stderr.String())
		if stderr != "" {
			return fmt.Errorf("cake serve exited before %s (exit %d): %s", stage, o.exitCode(), stderr)
		}
		return fmt.Errorf("cake serve exited before %s (exit %d)", stage, o.exitCode())
	}
	return fmt.Errorf("cake serve closed stdout before %s", stage)
}

func (o *serveOwner) nextPromptID() string {
	o.seq++
	return fmt.Sprintf("p%d", o.seq)
}

func (o *serveOwner) runTask(ctx context.Context, req Request, events Events) Result {
	if events.OnMCP != nil {
		o.setMCPHandler(events.OnMCP)
	}
	images := make([]string, 0, len(req.Images))
	for _, path := range req.Images {
		if path != "" {
			images = append(images, path)
		}
	}
	sendImages := len(images) > 0 && o.ready.HasFeature("image_attachments")
	result := Result{SessionID: o.ready.SessionID, ExitCode: -1}
	if len(images) > 0 && !sendImages {
		result.ImageFallback = ImageFallbackUnsupported
	}
	state := newStreamState(&result, events)
	if err := ctx.Err(); err != nil {
		result.Canceled = true
		result.Err = err
		return result
	}
	promptID := o.nextPromptID()
	o.discard.Store(false)
	defer o.discard.Store(true)
	writePrompt := func(images []string) error {
		frame := map[string]any{"type": "prompt", "id": promptID, "content": req.Prompt}
		if len(images) > 0 {
			entries := make([]map[string]string, 0, len(images))
			for _, path := range images {
				entries = append(entries, map[string]string{"type": "path", "path": path})
			}
			frame["images"] = entries
		}
		return o.writeJSON(frame)
	}
	var sendErr error
	if sendImages {
		sendErr = writePrompt(images)
	} else {
		sendErr = writePrompt(nil)
	}
	if sendErr != nil {
		o.healthy.Store(false)
		result = state.takeResult()
		result.Err = fmt.Errorf("send cake prompt: %w", sendErr)
		return result
	}

	accepted := false
	taskStarted := false
	taskID := ""
	promptCancelled := false
	cancelReason := ""
	var promptErr error
	var cancelTimer *time.Timer
	var cancelC <-chan time.Time
	interruptSent := false
	ctxDone := ctx.Done()
	defer func() {
		if cancelTimer != nil {
			cancelTimer.Stop()
		}
	}()

	for {
		if ctx.Err() != nil && !interruptSent {
			interruptSent = true
			ctxDone = nil
			if err := o.writeJSON(map[string]any{"type": "interrupt", "keep_queue": false}); err != nil {
				o.healthy.Store(false)
				_ = state.finish(time.Now())
				result = state.takeResult()
				result.Canceled = true
				result.Err = fmt.Errorf("interrupt cake serve: %w", err)
				return result
			}
			cancelTimer = time.NewTimer(serveInterruptGrace)
			cancelC = cancelTimer.C
		}
		select {
		case frame, ok := <-o.taskFrames:
			if !ok {
				o.healthy.Store(false)
				_ = state.finish(time.Now())
				result = state.takeResult()
				result.Stderr = strings.TrimSpace(o.stderr.String())
				if result.Err == nil {
					if state.complete {
						result.Err = errors.New("cake serve exited before idle")
					} else {
						result.Err = o.streamEndedError("idle")
					}
				}
				if interruptSent || ctx.Err() != nil {
					result.Canceled = true
					result.Err = context.Canceled
				}
				if result.Err != nil && result.Stderr != "" && !strings.Contains(result.Err.Error(), result.Stderr) {
					result.Err = fmt.Errorf("%w (stderr: %s)", result.Err, result.Stderr)
				}
				o.discard.Store(true)
				return result
			}
			switch frame.Type {
			case "ready":
				o.healthy.Store(false)
				_ = state.finish(time.Now())
				result = state.takeResult()
				result.Err = errors.New("cake serve sent duplicate ready")
				o.discard.Store(true)
				return result
			case "prompt_accepted":
				if frame.ID == promptID {
					accepted = true
				}
			case "queued":
				if frame.ID == promptID {
					accepted = true
				}
			case "prompt_cancelled":
				if frame.ID == promptID {
					promptCancelled = true
					cancelReason = frame.Reason
				}
			case "serve_error":
				if frame.Fatal {
					o.healthy.Store(false)
					_ = state.finish(time.Now())
					result = state.takeResult()
					result.Err = fmt.Errorf("cake serve failed (%s): %s", frame.Code, frame.Message)
					if interruptSent || ctx.Err() != nil {
						result.Canceled = true
						result.Err = context.Canceled
					}
					o.discard.Store(true)
					return result
				}
				matchesPrompt := frame.PromptID == promptID || (frame.PromptID == "" && !accepted)
				if matchesPrompt && !accepted && !taskStarted && frame.Code == "invalid_image" && sendImages && !interruptSent && ctx.Err() == nil {
					sendImages = false
					state.result.ImageFallback = ImageFallbackRejected
					promptID = o.nextPromptID()
					if err := writePrompt(nil); err != nil {
						o.healthy.Store(false)
						_ = state.finish(time.Now())
						result = state.takeResult()
						result.Err = fmt.Errorf("send cake prompt: %w", err)
						return result
					}
					continue
				}
				if matchesPrompt {
					promptErr = fmt.Errorf("cake serve rejected prompt (%s): %s", frame.Code, frame.Message)
					if !accepted && !taskStarted {
						_ = state.finish(time.Now())
						result = state.takeResult()
						result.Err = promptErr
						if interruptSent || ctx.Err() != nil {
							result.Canceled = true
							result.Err = context.Canceled
						}
						o.discard.Store(true)
						return result
					}
				}
			case "task_start":
				if frame.PromptID != "" && frame.PromptID != promptID {
					o.healthy.Store(false)
					_ = state.finish(time.Now())
					result = state.takeResult()
					result.Err = fmt.Errorf("cake serve started prompt %q, want %q", frame.PromptID, promptID)
					o.discard.Store(true)
					return result
				}
				if frame.SessionID != "" && frame.SessionID != o.ready.SessionID {
					o.healthy.Store(false)
					_ = state.finish(time.Now())
					result = state.takeResult()
					result.Err = fmt.Errorf("cake serve started session %q, want %q", frame.SessionID, o.ready.SessionID)
					o.discard.Store(true)
					return result
				}
				accepted = true
				taskStarted = true
				taskID = frame.TaskID
				if err := state.handle(frame, time.Now()); err != nil {
					return o.abortTask(state, err, interruptSent)
				}
			case "idle":
				goto done
			case "message", "function_call", "compaction_start", "compaction", "compaction_end", "task_complete":
				if taskID != "" && frame.TaskID != "" && frame.TaskID != taskID {
					return o.abortTask(state, fmt.Errorf("cake serve task id %q changed to %q", taskID, frame.TaskID), interruptSent)
				}
				if frame.Type == "task_complete" {
					if !taskStarted {
						return o.abortTask(state, errors.New("cake task_complete without task_start"), interruptSent)
					}
					if frame.TaskID != "" && frame.TaskID != taskID {
						return o.abortTask(state, fmt.Errorf("cake task_complete task id %q, want %q", frame.TaskID, taskID), interruptSent)
					}
				}
				if err := state.handle(frame, time.Now()); err != nil {
					return o.abortTask(state, err, interruptSent)
				}
			}
		case <-ctxDone:
			ctxDone = nil
		case <-cancelC:
			o.healthy.Store(false)
			_ = state.finish(time.Now())
			result = state.takeResult()
			result.Canceled = true
			result.Err = context.Canceled
			o.discard.Store(true)
			return result
		}
	}

done:
	o.discard.Store(true)
	finishErr := state.finish(time.Now())
	result = state.takeResult()
	if finishErr != nil && result.Err == nil {
		result.Err = finishErr
	}
	if taskStarted {
		if !state.complete {
			if interruptSent || ctx.Err() != nil {
				result.Canceled = true
				result.Err = context.Canceled
			} else if result.Err == nil {
				result.Err = errors.New("cake serve returned idle without task_complete")
			}
			return result
		}
		if interruptSent || ctx.Err() != nil {
			if result.Err != nil {
				result.Canceled = true
				result.Err = context.Canceled
			}
		}
		return result
	}
	if interruptSent || ctx.Err() != nil {
		result.Canceled = true
		result.Err = context.Canceled
	} else if promptErr != nil {
		result.Err = promptErr
	} else if promptCancelled {
		if cancelReason == "" {
			cancelReason = "cancelled"
		}
		result.Err = fmt.Errorf("cake serve cancelled prompt: %s", cancelReason)
	} else if result.Err == nil {
		result.Err = errors.New("cake serve returned idle without starting the prompt")
	}
	return result
}

func (o *serveOwner) abortTask(state *streamState, err error, interruptSent bool) Result {
	o.healthy.Store(false)
	_ = state.finish(time.Now())
	result := state.takeResult()
	if err != nil {
		result.Err = err
	}
	if interruptSent {
		result.Canceled = true
		result.Err = context.Canceled
	}
	o.discard.Store(true)
	return result
}

func (o *serveOwner) signal(sig syscall.Signal) {
	if o.cmd == nil || o.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-o.cmd.Process.Pid, sig)
}

func (o *serveOwner) waitFor(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-o.finished:
		return true
	case <-timer.C:
		return false
	}
}

func (o *serveOwner) close(graceful bool) error {
	if !o.closed.CompareAndSwap(false, true) {
		return nil
	}
	o.dropAll.Store(true)
	o.discard.Store(true)
	o.failMCPWaiter(ErrOwnerRetired)
	if o.pumpStarted.Load() {
		close(o.pumpStop)
		go func() {
			<-o.pumpDone
			o.emitMCP(MCPEvent{Kind: MCPOwnerRetired})
		}()
	}
	healthy := o.healthy.Swap(false)
	if !o.exited() {
		if graceful && healthy {
			_ = o.writeJSON(map[string]any{"type": "shutdown"})
		}
		_ = o.stdin.Close()
		if !o.waitFor(serveShutdownGrace) {
			o.signal(syscall.SIGTERM)
			if !o.waitFor(serveShutdownGrace) {
				o.signal(syscall.SIGKILL)
				if !o.waitFor(serveReaderGrace) {
					close(o.stopReader)
					o.cleanupReaders()
					return errors.New("cake serve did not exit after SIGKILL")
				}
			}
		}
	} else {
		_ = o.stdin.Close()
	}
	close(o.stopReader)
	o.cleanupReaders()
	return nil
}

func (o *serveOwner) cleanupReaders() {
	select {
	case <-o.readerDone:
	case <-time.After(serveReaderGrace):
		_ = o.stdout.Close()
		<-o.readerDone
	}
	_ = o.stdout.Close()
	select {
	case <-o.stderrDone:
	case <-time.After(serveReaderGrace):
		_ = o.stderrFile.Close()
		<-o.stderrDone
	}
	_ = o.stderrFile.Close()
}
