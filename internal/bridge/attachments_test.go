package bridge

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

func attachmentPromptPath(t *testing.T, prompt string) string {
	t.Helper()
	const prefix = "[telegram attachment: "
	start := strings.Index(prompt, prefix)
	if start < 0 {
		t.Fatalf("prompt has no attachment line: %q", prompt)
	}
	rest := prompt[start+len(prefix):]
	end := strings.Index(rest, "]")
	if end < 0 {
		t.Fatalf("prompt has no attachment terminator: %q", prompt)
	}
	return rest[:end]
}

func TestInboundDocumentIsSavedAndQueued(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.files["doc"] = telegram.File{FileID: "doc", FileSize: 5, FilePath: "documents/report.pdf"}
	h.tg.fileContents["documents/report.pdf"] = []byte("hello")

	u := update(1, "")
	u.Message.Document = &telegram.Document{FileID: "doc", FileSize: 5}
	u.Message.Caption = "Summarize this"
	h.tg.updates <- []telegram.Update{u}

	call := receive(t, h.r.calls)
	if !strings.Contains(call.prompt, "Summarize this") {
		t.Fatalf("prompt lost the caption: %q", call.prompt)
	}
	if len(call.req.Images) != 0 {
		t.Fatalf("document produced image attachments: %v", call.req.Images)
	}
	file := attachmentPromptPath(t, call.prompt)
	if filepath.Dir(file) != AttachmentsDir(h.path) {
		t.Fatalf("attachment %q is outside %q", file, AttachmentsDir(h.path))
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "hello" {
		t.Fatalf("attachment data = %q, err = %v", data, err)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("attachment mode = %v, err = %v", info, err)
	}
	h.sent(t, "Task queued.")
	call.finish <- runner.Result{Text: "done"}
	h.sent(t, "done")
	h.stop(t)
	if h.err != nil {
		t.Fatal(h.err)
	}
}

func TestInboundPhotoUsesLargestRendition(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.files["small"] = telegram.File{FileID: "small", FilePath: "photos/small.jpg"}
	h.tg.files["large"] = telegram.File{FileID: "large", FilePath: "photos/large.jpg"}
	h.tg.fileContents["photos/large.jpg"] = []byte("large")

	u := update(1, "")
	u.Message.Photo = []telegram.PhotoSize{
		{FileID: "small", Width: 10, Height: 10, FileSize: 100},
		{FileID: "large", Width: 800, Height: 600, FileSize: 200},
	}
	h.tg.updates <- []telegram.Update{u}

	call := receive(t, h.r.calls)
	if fileID := receive(t, h.tg.requestedFiles); fileID != "large" {
		t.Fatalf("requested %q, want the largest photo", fileID)
	}
	file := attachmentPromptPath(t, call.prompt)
	if filepath.Ext(file) != ".jpg" {
		t.Fatalf("photo path = %q", file)
	}
	if len(call.req.Images) != 1 || call.req.Images[0] != file {
		t.Fatalf("photo images = %v, want [%s]", call.req.Images, file)
	}
	call.finish <- runner.Result{Text: "done"}
	h.sent(t, "done")
	h.stop(t)
}

func TestInboundUnsupportedMediaIsRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		media func(*telegram.Message)
	}{
		{"voice", func(m *telegram.Message) { m.Voice = &telegram.Media{FileID: "voice"} }},
		{"audio", func(m *telegram.Message) { m.Audio = &telegram.Media{FileID: "audio"} }},
		{"video", func(m *telegram.Message) { m.Video = &telegram.Media{FileID: "video"} }},
		{"sticker", func(m *telegram.Message) { m.Sticker = &telegram.Media{FileID: "sticker"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, nil, "", nil)
			u := update(1, "")
			tc.media(u.Message)
			h.tg.updates <- []telegram.Update{u}
			h.sent(t, "Voice, audio, video, stickers, and other media are not supported")
			assertNoCalls(t, h)
			h.stop(t)
		})
	}
}

func TestInboundOversizedFileIsRejected(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	u := update(1, "")
	u.Message.Document = &telegram.Document{FileID: "big", FileSize: defaultAttachmentMax + 1}
	h.tg.updates <- []telegram.Update{u}
	h.sent(t, "larger than the 10 MB limit")
	assertNoCalls(t, h)
	if entries, err := os.ReadDir(AttachmentsDir(h.path)); err == nil && len(entries) != 0 {
		t.Fatalf("oversized attachment left files: %v", entries)
	}
	h.stop(t)
}

func TestInboundDownloadLimitIsReported(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.files["doc"] = telegram.File{FileID: "doc", FilePath: "documents/report.pdf"}
	h.tg.downloadErr = telegram.ErrFileTooLarge
	u := update(1, "")
	u.Message.Document = &telegram.Document{FileID: "doc"}
	h.tg.updates <- []telegram.Update{u}
	h.sent(t, "larger than the 10 MB limit")
	assertNoCalls(t, h)
	h.stop(t)
}

func TestInboundInvalidRemotePathIsRejected(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.files["doc"] = telegram.File{FileID: "doc", FilePath: ".."}
	h.tg.fileContents[".."] = []byte("unused")
	u := update(1, "")
	u.Message.Document = &telegram.Document{FileID: "doc"}
	h.tg.updates <- []telegram.Update{u}
	h.sent(t, "unusable file path")
	assertNoCalls(t, h)
	h.stop(t)
}

func TestInboundDownloadFailureDoesNotQueue(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.files["doc"] = telegram.File{FileID: "doc", FileSize: 5, FilePath: "documents/report.pdf"}
	h.tg.fileContents["documents/report.pdf"] = []byte("hello")
	h.tg.downloadErr = errors.New("network down")
	u := update(1, "")
	u.Message.Document = &telegram.Document{FileID: "doc", FileSize: 5}
	h.tg.updates <- []telegram.Update{u}
	h.sent(t, "Could not download that attachment")
	assertNoCalls(t, h)
	entries, err := os.ReadDir(AttachmentsDir(h.path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed download left files: %v", entries)
	}
	h.stop(t)
}

func TestInboundAttachmentPathTraversalStaysInAttachmentsDir(t *testing.T) {
	h := newHarness(t, nil, "", nil)
	h.tg.files["doc"] = telegram.File{FileID: "doc", FilePath: "../../outside.txt"}
	h.tg.fileContents["../../outside.txt"] = []byte("safe")
	u := update(1, "")
	u.Message.Document = &telegram.Document{FileID: "doc"}
	h.tg.updates <- []telegram.Update{u}

	call := receive(t, h.r.calls)
	file := attachmentPromptPath(t, call.prompt)
	if filepath.Dir(file) != AttachmentsDir(h.path) {
		t.Fatalf("attachment escaped: %q", file)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(h.path), "outside.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path traversal created an outside file: %v", err)
	}
	call.finish <- runner.Result{Text: "done"}
	h.sent(t, "done")
	h.stop(t)
}

func TestAttachmentCleanupKeepsReferencedRecentAndSymlinks(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	b := &Bridge{Config: config.Config{StatePath: statePath}, attachmentTTL: time.Hour, Logger: log.New(io.Discard, "", 0)}
	dir := AttachmentsDir(statePath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	write := func(name string, mtime time.Time) string {
		t.Helper()
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return file
	}
	pending := write("pending.txt", old)
	active := write("active.txt", old)
	failed := write("failed.txt", old)
	chosen := write("choice.txt", old)
	expired := write("expired.txt", old)
	recent := write("recent.txt", time.Now())
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	d := &state.Data{
		Lanes: map[string]*state.Lane{
			"p": {
				Pending: []state.Job{{Attachments: []string{pending}}},
				Active:  &state.Job{Attachments: []string{active}},
				Failed:  &state.FailedJob{Job: state.Job{Attachments: []string{failed}}},
			},
		},
		Choices: map[string]state.Choice{"t": {Attachments: []string{chosen}}},
	}
	b.cleanupAttachments(d)
	for _, file := range []string{pending, active, failed, chosen, recent} {
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("referenced or recent file %q was removed: %v", file, err)
		}
	}
	if _, err := os.Stat(expired); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired file remained: %v", err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("cleanup followed or removed a symlink: %v", err)
	}
	if data, err := os.ReadFile(outside); err != nil || string(data) != "outside" {
		t.Fatalf("cleanup touched the symlink target: %q %v", data, err)
	}
	if _, err := os.Stat(sub); err != nil {
		t.Fatalf("cleanup removed a directory: %v", err)
	}
}

func TestAttachmentDirectorySymlinkIsRejected(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	dir := AttachmentsDir(statePath)
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	tg := &fakeTelegram{files: map[string]telegram.File{}, fileContents: map[string][]byte{}, requestedFiles: make(chan string, 1)}
	tg.files["doc"] = telegram.File{FileID: "doc", FilePath: "documents/report.pdf"}
	tg.fileContents["documents/report.pdf"] = []byte("hello")
	b := &Bridge{Config: config.Config{StatePath: statePath}, Telegram: tg, Logger: log.New(io.Discard, "", 0)}
	if _, err := b.saveAttachment(context.Background(), "doc", 5, false); err == nil || !strings.Contains(err.Error(), "not a private directory") {
		t.Fatalf("err = %v", err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("attachment escaped through the symlink: %v %v", entries, err)
	}
}

func TestAttachmentReferencesFollowChoicesAndCoalescing(t *testing.T) {
	data := &state.Data{
		DefaultLane: "a",
		Lanes:       map[string]*state.Lane{"a": {}, "b": {}},
	}
	svc := Bridge{Store: &state.Store{Data: *data}, Config: config.Config{Routing: config.Routing{Reply: true, Prefix: true}, Lanes: config.Lanes{MaxPendingPerProject: 20}}}
	d := &svc.Store.Data
	m := &telegram.Message{MessageID: 1, Text: "task", MessageThreadID: 5}
	svc.routeInput(context.Background(), telegram.Update{Message: m, UpdateID: 1}, d, &scheduler{names: []string{"a", "b"}}, "", "", "task", []string{"/tmp/attachment"}, []string{"/tmp/photo.jpg"})
	if len(d.Choices) != 1 {
		t.Fatalf("choices = %+v", d.Choices)
	}
	for _, choice := range d.Choices {
		if len(choice.Attachments) != 1 || choice.Attachments[0] != "/tmp/attachment" {
			t.Fatalf("choice lost attachment reference: %+v", choice)
		}
		if len(choice.Images) != 1 || choice.Images[0] != "/tmp/photo.jpg" {
			t.Fatalf("choice lost image reference: %+v", choice)
		}
	}

	merged := mergeJobs([]state.Job{
		{Prompt: "one", Attachments: []string{"/a"}, Images: []string{"/a.jpg"}},
		{Prompt: "two", Attachments: []string{"/b"}, Images: []string{"/b.jpg"}},
	})
	if len(merged.Attachments) != 2 || merged.Attachments[0] != "/a" || merged.Attachments[1] != "/b" {
		t.Fatalf("merged attachments = %v", merged.Attachments)
	}
	if len(merged.Images) != 2 || merged.Images[0] != "/a.jpg" || merged.Images[1] != "/b.jpg" {
		t.Fatalf("merged images = %v", merged.Images)
	}
}
