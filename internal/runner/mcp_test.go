package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func mcpServeScript(t *testing.T, features string) string {
	return writeFakeCake(t, `
case " $* " in
  *" serve --session new --stdio "*) ;;
  *) echo "unexpected args: $*" >&2; exit 11 ;;
esac
printf '{"type":"ready","protocol":"cake-serve","version":1,"session_id":"mcp-session","resumed":false,"cwd":"%s","features":`+features+`}\n' "$PWD"
printf '%s\n' \
 '{"type":"mcp_server_status","server":"ok","state":"ready"}' \
 '{"type":"mcp_server_status","server":"later","state":"deferred"}' \
 '{"type":"mcp_server_status","server":"xapi","state":"unavailable","reason":"initialize_timeout","hint":"Run xurl auth login"}' \
 '{"type":"mcp_server_status","server":"lost","state":"ready"}' \
 '{"type":"future_control","unknown":true}'
n=0
while IFS= read -r line; do
  case "$line" in
    *'"type":"prompt"'*)
      id=$(printf '%s' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
      n=$((n+1))
      printf '{"type":"prompt_accepted","id":"%s"}\n' "$id"
      printf '{"type":"task_start","session_id":"mcp-session","task_id":"task-%s","prompt_id":"%s"}\n' "$n" "$id"
      printf '{"type":"message","role":"assistant","content":"reply %s"}\n' "$n"
      printf '{"type":"task_complete","session_id":"mcp-session","task_id":"task-%s","subtype":"success","is_error":false,"result":"final %s"}\n' "$n" "$n"
      printf '{"type":"idle","last_task_id":"task-%s","outcome":"success"}\n' "$n"
      if [ "$n" = "1" ]; then
        sleep 0.05
        printf '{"type":"mcp_server_status","server":"lost","state":"unavailable","reason":"connection_lost"}\n'
      fi
      ;;
    *'"type":"mcp_reconnect"'*)
      printf '%s\n' "$line" >> "$PWD/reconnects"
      server=$(printf '%s' "$line" | sed -n 's/.*"server":"\([^"]*\)".*/\1/p')
      case "$server" in
        xapi) printf '%s\n' '{"type":"mcp_server_status","server":"xapi","state":"ready"}' '{"type":"mcp_reconnect_result","server":"xapi","state":"ready"}' ;;
        stuck) printf '%s\n' '{"type":"mcp_reconnect_result","server":"stuck","state":"unavailable","reason":"initialize_timeout","hint":"Run xurl auth login"}' ;;
        rejected) printf '%s\n' '{"type":"serve_error","code":"mcp_reconnect_busy","message":"busy","fatal":false,"request_type":"mcp_reconnect"}' ;;
        hang) exit 0 ;;
        *) printf '%s\n' '{"type":"serve_error","code":"unknown_mcp_server","message":"unknown","fatal":false,"request_type":"mcp_reconnect"}' ;;
      esac
      ;;
    *'"type":"shutdown"'*)
      exit 0
      ;;
  esac
done
`)
}

type mcpEventLog struct {
	mu     sync.Mutex
	events []MCPEvent
}

func (l *mcpEventLog) add(event MCPEvent) {
	l.mu.Lock()
	l.events = append(l.events, event)
	l.mu.Unlock()
}

func (l *mcpEventLog) snapshot() []MCPEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]MCPEvent(nil), l.events...)
}

func waitMCPEvent(t *testing.T, log *mcpEventLog, desc string, match func(MCPEvent) bool) MCPEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, event := range log.snapshot() {
			if match(event) {
				return event
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for MCP event: %s; got %+v", desc, log.snapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitMCPAbsent(t *testing.T, log *mcpEventLog, desc string, match func(MCPEvent) bool) {
	t.Helper()
	for _, event := range log.snapshot() {
		if match(event) {
			t.Fatalf("unexpected MCP event %s: %+v", desc, event)
		}
	}
}

func TestRuntimeServeMCPStatusReconnectAndIdleEvents(t *testing.T) {
	script := mcpServeScript(t, `["prompt_queue","keep_queue","prompt_cancelled","mcp_reconnect"]`)
	dir := t.TempDir()
	rt := NewRuntime(script, nil, nil)
	defer func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	var ready Owner
	log := &mcpEventLog{}
	events := Events{
		OnReady: func(owner Owner) error {
			ready = owner
			return nil
		},
		OnMCP: log.add,
	}
	got := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, Prompt: "hello"}, events)
	if got.Err != nil || got.Text != "final 1" {
		t.Fatalf("run = %+v", got)
	}
	if ready.ID == "" || !ready.HasFeature("mcp_reconnect") {
		t.Fatalf("ready owner = %+v", ready)
	}
	for _, want := range []struct {
		server, state, reason, hint string
	}{
		{"ok", "ready", "", ""},
		{"later", "deferred", "", ""},
		{"xapi", "unavailable", "initialize_timeout", "Run xurl auth login"},
		{"lost", "ready", "", ""},
	} {
		want := want
		waitMCPEvent(t, log, "initial status "+want.server, func(event MCPEvent) bool {
			return event.Kind == MCPStatus && event.Owner == ready.ID && event.Server == want.server && event.State == want.state && event.Reason == want.reason && event.Hint == want.hint
		})
	}
	waitMCPEvent(t, log, "idle connection loss", func(event MCPEvent) bool {
		return event.Kind == MCPStatus && event.Owner == ready.ID && event.Server == "lost" && event.State == "unavailable" && event.Reason == "connection_lost"
	})
	reconnectFile := filepath.Join(dir, "reconnects")
	if _, err := os.Stat(reconnectFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected reconnect request before explicit action: %v", err)
	}
	if err := rt.ReconnectMCP(context.Background(), "p", "xapi", "owner-bogus"); !errors.Is(err, ErrStaleOwner) {
		t.Fatalf("stale owner reconnect = %v, want ErrStaleOwner", err)
	}
	if _, err := os.Stat(reconnectFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale owner sent a reconnect request: %v", err)
	}
	if err := rt.ReconnectMCP(context.Background(), "p", "xapi", ready.ID); err != nil {
		t.Fatalf("reconnect xapi = %v", err)
	}
	raw, err := os.ReadFile(reconnectFile)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(raw)), "\n"); len(lines) != 1 || !strings.Contains(lines[0], `"type":"mcp_reconnect"`) || !strings.Contains(lines[0], `"server":"xapi"`) {
		t.Fatalf("reconnect frames = %q", raw)
	}
	waitMCPEvent(t, log, "xapi reconnect result", func(event MCPEvent) bool {
		return event.Kind == MCPReconnectResult && event.Owner == ready.ID && event.Server == "xapi" && event.State == "ready"
	})
	if err := rt.ReconnectMCP(context.Background(), "p", "stuck", ready.ID); err != nil {
		t.Fatalf("reconnect stuck = %v", err)
	}
	waitMCPEvent(t, log, "failed reconnect result", func(event MCPEvent) bool {
		return event.Kind == MCPReconnectResult && event.Owner == ready.ID && event.Server == "stuck" && event.State == "unavailable" && event.Reason == "initialize_timeout" && event.Hint == "Run xurl auth login"
	})
	if err := rt.ReconnectMCP(context.Background(), "p", "rejected", ready.ID); err != nil {
		t.Fatalf("reconnect rejected = %v", err)
	}
	waitMCPEvent(t, log, "reconnect rejection", func(event MCPEvent) bool {
		return event.Kind == MCPReconnectRejected && event.Owner == ready.ID && event.Server == "rejected" && event.Code == "mcp_reconnect_busy"
	})
	before, err := os.ReadFile(reconnectFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.ReconnectMCP(context.Background(), "p", "bad name", ready.ID); err == nil {
		t.Fatal("invalid server name was accepted")
	}
	after, err := os.ReadFile(reconnectFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("invalid server name sent a frame: %q", after)
	}
}

func TestRuntimeMCPReconnectRequiresOwnerFeature(t *testing.T) {
	script := mcpServeScript(t, `["prompt_queue","keep_queue","prompt_cancelled"]`)
	dir := t.TempDir()
	rt := NewRuntime(script, nil, nil)
	defer func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	var ready Owner
	log := &mcpEventLog{}
	events := Events{
		OnReady: func(owner Owner) error {
			ready = owner
			return nil
		},
		OnMCP: log.add,
	}
	got := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, Prompt: "hello"}, events)
	if got.Err != nil {
		t.Fatalf("run = %+v", got)
	}
	if ready.ID == "" || ready.HasFeature("mcp_reconnect") {
		t.Fatalf("ready owner = %+v", ready)
	}
	waitMCPEvent(t, log, "unavailable status from older owner", func(event MCPEvent) bool {
		return event.Kind == MCPStatus && event.Owner == ready.ID && event.Server == "xapi" && event.State == "unavailable"
	})
	if err := rt.ReconnectMCP(context.Background(), "p", "xapi", ready.ID); !errors.Is(err, ErrMCPReconnectUnsupported) {
		t.Fatalf("reconnect without feature = %v, want ErrMCPReconnectUnsupported", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "reconnects")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("older owner received a reconnect request: %v", err)
	}
}

func TestRuntimeMCPReconnectRejectsStaleOwnerAfterReplacement(t *testing.T) {
	script := mcpServeScript(t, `["prompt_queue","keep_queue","prompt_cancelled","mcp_reconnect"]`)
	dir := t.TempDir()
	rt := NewRuntime(script, nil, nil)
	defer func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	var ready Owner
	log := &mcpEventLog{}
	events := Events{
		OnReady: func(owner Owner) error {
			ready = owner
			return nil
		},
		OnMCP: log.add,
	}
	first := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, Prompt: "one"}, events)
	if first.Err != nil {
		t.Fatalf("first run = %+v", first)
	}
	firstOwner := ready.ID
	if firstOwner == "" {
		t.Fatal("first owner has no id")
	}
	if err := rt.Retire(context.Background(), "p"); err != nil {
		t.Fatal(err)
	}
	waitMCPEvent(t, log, "retired first owner", func(event MCPEvent) bool {
		return event.Kind == MCPOwnerRetired && event.Owner == firstOwner
	})
	if err := rt.ReconnectMCP(context.Background(), "p", "xapi", firstOwner); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("reconnect with no owner = %v, want ErrNoOwner", err)
	}
	second := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, Prompt: "two"}, events)
	if second.Err != nil {
		t.Fatalf("second run = %+v", second)
	}
	secondOwner := ready.ID
	if secondOwner == "" || secondOwner == firstOwner {
		t.Fatalf("second owner = %q, want a fresh id after %q", secondOwner, firstOwner)
	}
	if err := rt.ReconnectMCP(context.Background(), "p", "xapi", firstOwner); !errors.Is(err, ErrStaleOwner) {
		t.Fatalf("reconnect with replaced owner = %v, want ErrStaleOwner", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "reconnects")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale owner sent a reconnect request: %v", err)
	}
	if err := rt.ReconnectMCP(context.Background(), "p", "xapi", secondOwner); err != nil {
		t.Fatalf("reconnect with current owner = %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "reconnects"))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(raw)), "\n"); len(lines) != 1 {
		t.Fatalf("reconnect frames = %q", raw)
	}
}

func TestRuntimeMCPReconnectUnblocksWhenIdleOwnerExits(t *testing.T) {
	script := mcpServeScript(t, `["prompt_queue","keep_queue","prompt_cancelled","mcp_reconnect"]`)
	dir := t.TempDir()
	rt := NewRuntime(script, nil, nil)
	defer func() {
		if err := rt.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}()
	var ready Owner
	log := &mcpEventLog{}
	events := Events{
		OnReady: func(owner Owner) error {
			ready = owner
			return nil
		},
		OnMCP: log.add,
	}
	got := rt.Run(context.Background(), Request{Lane: "p", Dir: dir, Prompt: "hello"}, events)
	if got.Err != nil {
		t.Fatalf("run = %+v", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := rt.ReconnectMCP(ctx, "p", "hang", ready.ID)
	if !errors.Is(err, ErrOwnerRetired) {
		t.Fatalf("reconnect after owner exit = %v, want ErrOwnerRetired", err)
	}
	waitMCPEvent(t, log, "owner retired after exit", func(event MCPEvent) bool {
		return event.Kind == MCPOwnerRetired && event.Owner == ready.ID
	})
}

func TestValidMCPServerName(t *testing.T) {
	for _, name := range []string{"xapi", "my-server_2", "A", strings.Repeat("a", 32)} {
		if !ValidMCPServerName(name) {
			t.Fatalf("ValidMCPServerName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "bad name", "bad.name", "bad/name", strings.Repeat("a", 33)} {
		if ValidMCPServerName(name) {
			t.Fatalf("ValidMCPServerName(%q) = true, want false", name)
		}
	}
}
