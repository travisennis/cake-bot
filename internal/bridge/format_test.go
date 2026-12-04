package bridge

import (
	"strings"
	"testing"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func TestAssistantRepliesRenderMarkdownInHTMLMode(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Config.Telegram = config.Telegram{Format: "html"}
	})
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	call.finish <- runner.Result{Text: "**done** with `code` and [link](https://example.com)"}
	message := h.delivered(t, "done")
	if message.ParseMode != "HTML" {
		t.Fatalf("parse mode = %q, want HTML", message.ParseMode)
	}
	if want := `<b>done</b> with <code>code</code> and <a href="https://example.com">link</a>`; message.Text != want {
		t.Fatalf("text = %q, want %q", message.Text, want)
	}
	h.tg.updates <- []telegram.Update{update(2, "/status")}
	status := h.delivered(t, "Current project")
	if status.ParseMode != "HTML" || !strings.Contains(status.Text, "Current project: p") {
		t.Fatalf("status = %+v", status)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestOperationalRepliesEscapeHTMLInHTMLMode(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Config.Telegram = config.Telegram{Format: "html"}
	})
	h.tg.updates <- []telegram.Update{update(1, "/help")}
	message := h.delivered(t, "/to")
	if message.ParseMode != "HTML" {
		t.Fatalf("parse mode = %q, want HTML", message.ParseMode)
	}
	if !strings.Contains(message.Text, "&lt;project&gt;") || strings.Contains(message.Text, "<project>") {
		t.Fatalf("operational text was not escaped: %q", message.Text)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestPlainFormatLeavesMarkdownLiteral(t *testing.T) {
	h := newHarnessConfigured(t, nil, "", nil, func(b *Bridge) {
		b.Config.Telegram = config.Telegram{Format: "plain"}
	})
	h.tg.updates <- []telegram.Update{update(1, "task")}
	call := receive(t, h.r.calls)
	call.finish <- runner.Result{Text: "**done**"}
	message := h.delivered(t, "**done**")
	if message.ParseMode != "" || message.Text != "**done**" {
		t.Fatalf("message = %+v", message)
	}
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}
