package runner

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"
)

var mcpServerNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

type MCPEventKind string

const (
	MCPStatus            MCPEventKind = "status"
	MCPReconnectResult   MCPEventKind = "reconnect_result"
	MCPReconnectRejected MCPEventKind = "reconnect_rejected"
	MCPOwnerRetired      MCPEventKind = "owner_retired"
)

type MCPEvent struct {
	Kind    MCPEventKind
	Owner   string
	Server  string
	State   string
	Reason  string
	Hint    string
	Code    string
	Message string
}

var (
	ErrNoOwner                 = errors.New("no live session owner")
	ErrStaleOwner              = errors.New("session owner changed")
	ErrOwnerRetired            = errors.New("session owner retired")
	ErrMCPReconnectUnsupported = errors.New("owner does not support MCP reconnect")
	ErrMCPReconnectBusy        = errors.New("an MCP reconnect is already in progress")
)

func ValidMCPServerName(name string) bool {
	return mcpServerNamePattern.MatchString(name)
}

type mcpWaiter struct {
	server string
	done   chan error
}

func (rt *Runtime) ReconnectMCP(ctx context.Context, lane, server, ownerID string) error {
	if !ValidMCPServerName(server) {
		return errors.New("invalid MCP server name")
	}
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return ErrOwnerRetired
	}
	ls := rt.lanes[lane]
	if ls == nil || ls.owner == nil {
		rt.mu.Unlock()
		return ErrNoOwner
	}
	owner := ls.owner
	if ownerID == "" || owner.id != ownerID {
		rt.mu.Unlock()
		return ErrStaleOwner
	}
	if !owner.usable() {
		rt.mu.Unlock()
		return ErrOwnerRetired
	}
	if !owner.ready.HasFeature("mcp_reconnect") {
		rt.mu.Unlock()
		return ErrMCPReconnectUnsupported
	}
	ls.mcpActive++
	ls.idleGen++
	if ls.idleTimer != nil {
		ls.idleTimer.Stop()
		ls.idleTimer = nil
	}
	rt.mu.Unlock()
	defer rt.finishMCPActivity(ls, owner)

	waiter, err := owner.registerMCPWaiter(server)
	if err != nil {
		return err
	}
	if err := owner.writeJSON(map[string]any{"type": "mcp_reconnect", "server": server}); err != nil {
		owner.cancelMCPWaiter(waiter)
		owner.healthy.Store(false)
		_ = owner.close(false)
		return fmt.Errorf("send mcp_reconnect: %w", err)
	}
	select {
	case err := <-waiter.done:
		return err
	case <-ctx.Done():
		owner.cancelMCPWaiter(waiter)
		return ctx.Err()
	}
}

func (rt *Runtime) finishMCPActivity(ls *laneRuntime, owner *serveOwner) {
	rt.mu.Lock()
	if ls.mcpActive > 0 {
		ls.mcpActive--
	}
	if !rt.closed && ls.mcpActive == 0 && !ls.busy && ls.owner == owner && owner.usable() {
		ls.lastUsed = time.Now()
		rt.armIdleTimerLocked(ls)
	}
	rt.notifySlotChangedLocked()
	rt.mu.Unlock()
}

func (o *serveOwner) setMCPHandler(handler func(MCPEvent)) {
	o.mcpMu.Lock()
	o.mcpHandler = handler
	o.mcpMu.Unlock()
}

func (o *serveOwner) emitMCP(event MCPEvent) {
	event.Owner = o.id
	o.mcpMu.Lock()
	handler := o.mcpHandler
	o.mcpMu.Unlock()
	if handler != nil {
		handler(event)
	}
}

func (o *serveOwner) registerMCPWaiter(server string) (*mcpWaiter, error) {
	o.mcpMu.Lock()
	defer o.mcpMu.Unlock()
	if o.closed.Load() || !o.healthy.Load() {
		return nil, ErrOwnerRetired
	}
	if o.mcpWaiter != nil {
		return nil, ErrMCPReconnectBusy
	}
	waiter := &mcpWaiter{server: server, done: make(chan error, 1)}
	o.mcpWaiter = waiter
	return waiter, nil
}

func (o *serveOwner) cancelMCPWaiter(waiter *mcpWaiter) {
	o.mcpMu.Lock()
	if o.mcpWaiter == waiter {
		o.mcpWaiter = nil
	}
	o.mcpMu.Unlock()
}

func (o *serveOwner) resolveMCPWaiter(server string, err error) {
	o.mcpMu.Lock()
	waiter := o.mcpWaiter
	if waiter == nil || (server != "" && waiter.server != server) {
		o.mcpMu.Unlock()
		return
	}
	o.mcpWaiter = nil
	o.mcpMu.Unlock()
	waiter.done <- err
}

func (o *serveOwner) failMCPWaiter(err error) {
	o.resolveMCPWaiter("", err)
}

func (o *serveOwner) pendingMCPServer() string {
	o.mcpMu.Lock()
	defer o.mcpMu.Unlock()
	if o.mcpWaiter == nil {
		return ""
	}
	return o.mcpWaiter.server
}

func (o *serveOwner) startPump() {
	if !o.pumpStarted.CompareAndSwap(false, true) {
		return
	}
	go o.runPump()
}

func (o *serveOwner) runPump() {
	defer close(o.pumpDone)
	defer close(o.taskFrames)
	for {
		select {
		case <-o.pumpStop:
			return
		case frame, ok := <-o.frames:
			if !ok {
				o.healthy.Store(false)
				o.failMCPWaiter(ErrOwnerRetired)
				if !o.closed.Load() {
					o.emitMCP(MCPEvent{Kind: MCPOwnerRetired})
				}
				return
			}
			select {
			case <-o.pumpStop:
				return
			default:
			}
			if o.handleMCPControl(frame) {
				continue
			}
			if o.discard.Load() {
				continue
			}
			select {
			case o.taskFrames <- frame:
			case <-o.pumpStop:
				return
			}
		}
	}
}

func (o *serveOwner) handleMCPControl(frame *wireFrame) bool {
	switch frame.Type {
	case "mcp_server_status":
		o.emitMCP(MCPEvent{
			Kind:   MCPStatus,
			Server: frame.Server,
			State:  frame.State,
			Reason: frame.Reason,
			Hint:   frame.Hint,
		})
		return true
	case "mcp_reconnect_result":
		o.emitMCP(MCPEvent{
			Kind:   MCPReconnectResult,
			Server: frame.Server,
			State:  frame.State,
			Reason: frame.Reason,
			Hint:   frame.Hint,
		})
		o.resolveMCPWaiter(frame.Server, nil)
		return true
	case "serve_error":
		if frame.Fatal || !isMCPReconnectError(frame) {
			return false
		}
		server := o.pendingMCPServer()
		o.emitMCP(MCPEvent{
			Kind:    MCPReconnectRejected,
			Server:  server,
			Code:    frame.Code,
			Message: frame.Message,
		})
		o.resolveMCPWaiter("", nil)
		return true
	default:
		return false
	}
}

func isMCPReconnectError(frame *wireFrame) bool {
	if frame.RequestType == "mcp_reconnect" {
		return true
	}
	switch frame.Code {
	case "unknown_mcp_server", "mcp_server_not_failed", "mcp_reconnect_busy":
		return true
	default:
		return false
	}
}
