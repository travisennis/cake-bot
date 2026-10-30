package bridge

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/travisennis/cake-telegram/internal/compact"
	"github.com/travisennis/cake-telegram/internal/config"
	"github.com/travisennis/cake-telegram/internal/runner"
	"github.com/travisennis/cake-telegram/internal/state"
	"github.com/travisennis/cake-telegram/internal/telegram"
)

type Telegram interface {
	GetUpdates(context.Context, int64) ([]telegram.Update, error)
	SendMessage(context.Context, int64, string) error
}
type Runner interface {
	Run(context.Context, string, string, string, func(string) error) runner.Result
}
type Compactor interface {
	Compact(context.Context, compact.Options) compact.Result
}
type Bridge struct {
	Config    config.Config
	Store     *state.Store
	Telegram  Telegram
	Runner    Runner
	Compactor Compactor
	Logger    *log.Logger
}
type batch struct {
	updates []telegram.Update
	ack     chan int64
}
type session struct {
	id  string
	ack chan error
}

// Run owns all state mutations. Network and cake workers communicate through channels.
func (b *Bridge) Run(ctx context.Context) error {
	if b.Logger == nil {
		b.Logger = log.Default()
	}
	if b.Config.Compaction.Enabled && b.Compactor == nil {
		return errors.New("compaction is enabled but no compactor is configured")
	}
	d := &b.Store.Data
	if d.OwnerID != 0 && d.OwnerID != b.Config.OwnerID {
		return errors.New("state belongs to a different Telegram owner; use a separate state_path")
	}
	d.OwnerID = b.Config.OwnerID
	if d.ProjectPaths == nil {
		d.ProjectPaths = map[string]string{}
	}
	for name, old := range d.ProjectPaths {
		if path, ok := b.Config.Projects[name]; !ok || path != old {
			return fmt.Errorf("saved project %q has moved or been removed; restore its path or use a separate state_path", name)
		}
	}
	for name, path := range b.Config.Projects {
		d.ProjectPaths[name] = path
	}
	if d.Project == "" {
		d.Project = b.Config.DefaultProject
	}
	if _, ok := b.Config.Projects[d.Project]; !ok {
		return errors.New("saved project is no longer configured; restore its configuration before starting")
	}
	if d.PendingDelivery != nil {
		d.FailedReplies = append(d.FailedReplies, *d.PendingDelivery)
		d.PendingDelivery = nil
		b.reply(b.Config.OwnerID, "A reply delivery was interrupted. Use /status and /retry to recover it; retrying may duplicate a message.")
	}
	if d.Active != nil {
		b.reply(d.Active.ChatID, "The bridge restarted during your previous task. It may have changed files. I will not repeat it automatically. Inspect the work or send a follow-up to continue.")
		d.Active = nil
		// Pending follow-ups may assume successful completion of the interrupted task.
		d.Queue = nil
	}
	for _, job := range d.Queue {
		if _, ok := b.Config.Projects[job.Project]; !ok {
			return fmt.Errorf("queued project %q is no longer configured", job.Project)
		}
	}
	if err := b.Store.Save(); err != nil {
		return err
	}
	workCtx, stop := context.WithCancel(ctx)
	batches := make(chan batch)
	go b.poll(workCtx, d.Offset, batches)
	results := make(chan runner.Result, 1)
	compactions := make(chan compact.Result, 1)
	sessions := make(chan session)
	deliveries := make(chan error, 1)
	var cancel context.CancelFunc
	var jobCtx context.Context
	running, compacting, sending, stopping := false, false, false, false
	defer func() {
		stop()
		if running {
			<-results
		}
		if compacting {
			<-compactions
		}
		if sending {
			<-deliveries
		}
	}()
	done := ctx.Done()
	for {
		if !stopping && !running && !compacting && len(d.Queue) > 0 {
			job := d.Queue[0]
			d.Queue = d.Queue[1:]
			d.Active = &job
			if err := b.Store.Save(); err != nil {
				return err
			}
			var c context.CancelFunc
			jobCtx, c = context.WithCancel(workCtx)
			cancel = c
			running = true
			dir := b.Config.Projects[job.Project]
			id := d.Sessions[job.Project]
			go func() {
				results <- b.Runner.Run(jobCtx, dir, id, job.Prompt, func(id string) error {
					req := session{id: id, ack: make(chan error, 1)}
					select {
					case sessions <- req:
					case <-jobCtx.Done():
						return jobCtx.Err()
					}
					select {
					case err := <-req.ack:
						return err
					case <-jobCtx.Done():
						return jobCtx.Err()
					}
				})
			}()
		}
		if !stopping && !sending && len(d.Outbox) > 0 {
			r := d.Outbox[0]
			d.Outbox = d.Outbox[1:]
			d.PendingDelivery = &r
			if err := b.Store.Save(); err != nil {
				return err
			}
			sending = true
			go func() { deliveries <- b.Telegram.SendMessage(workCtx, r.ChatID, r.Text) }()
		}
		if stopping && !running && !compacting {
			return nil
		}
		select {
		case <-done:
			stopping = true
			done = nil
			if cancel != nil {
				cancel()
			}
		case batch := <-batches:
			for _, u := range batch.updates {
				if u.UpdateID < d.Offset {
					continue
				}
				if u.Message != nil && u.Message.From != nil && u.Message.From.ID == b.Config.OwnerID && u.Message.Chat.Type == "private" && u.Message.Chat.ID == b.Config.OwnerID {
					b.handle(u, cancel, compacting)
				}
				d.Offset = u.UpdateID + 1
			}
			if err := b.Store.Save(); err != nil {
				return err
			}
			batch.ack <- d.Offset
		case req := <-sessions:
			if d.Active != nil {
				d.Sessions[d.Active.Project] = req.id
			}
			err := b.Store.Save()
			req.ack <- err
			if err != nil {
				return err
			}
		case result := <-results:
			running = false
			if d.Active == nil {
				if cancel != nil {
					cancel()
					cancel, jobCtx = nil, nil
				}
				return errors.New("runner completed without active job")
			}
			job := *d.Active
			if result.SessionID != "" {
				d.Sessions[job.Project] = result.SessionID
			}
			sessionID := d.Sessions[job.Project]
			text := result.Text
			if result.Err != nil {
				if text != "" {
					text += "\n\n"
				}
				text += "Task stopped: " + result.Err.Error()
				if len(d.Queue) > 0 {
					text += "\nQueued follow-ups were cleared. Send another message when ready."
					d.Queue = nil
				}
			}
			if text == "" {
				text = "Cake finished without a text response."
			}
			b.reply(job.ChatID, text)
			shouldCompact := result.Err == nil && b.Config.Compaction.Enabled && sessionID != ""
			if shouldCompact {
				// Keep the active job and the job context alive until the compactor
				// settles. Queued turns and project switches wait for it, and /cancel
				// reaches the compactor through the same context.
				if err := b.Store.Save(); err != nil {
					if cancel != nil {
						cancel()
						cancel, jobCtx = nil, nil
					}
					return err
				}
				compacting = true
				opts := compact.Options{
					Bin:              b.Config.Compaction.Binary,
					Cwd:              b.Config.Projects[job.Project],
					SessionID:        sessionID,
					CakeBin:          b.Config.CakeBinary,
					ThresholdPercent: b.Config.Compaction.ThresholdPercent,
					KeepTokens:       b.Config.Compaction.KeepTokens,
					DebugLog:         b.Logger.Writer(),
				}
				runCtx := jobCtx
				go func() { compactions <- b.Compactor.Compact(runCtx, opts) }()
			} else {
				d.Active = nil
				if cancel != nil {
					cancel()
					cancel, jobCtx = nil, nil
				}
				if err := b.Store.Save(); err != nil {
					return err
				}
			}
		case res := <-compactions:
			compacting = false
			if cancel != nil {
				cancel()
				cancel, jobCtx = nil, nil
			}
			if d.Active == nil {
				return errors.New("compactor completed without active job")
			}
			job := *d.Active
			if text := b.compactionNotice(d.Sessions[job.Project], res); text != "" {
				b.reply(job.ChatID, text)
			}
			d.Active = nil
			if err := b.Store.Save(); err != nil {
				return err
			}
		case err := <-deliveries:
			sending = false
			if err != nil {
				b.Logger.Printf("reply delivery failed; use /retry to resend (may duplicate): %v", err)
				d.FailedReplies = append(d.FailedReplies, *d.PendingDelivery)
			}
			d.PendingDelivery = nil
			if err := b.Store.Save(); err != nil {
				return err
			}
		}
	}
}

func (b *Bridge) poll(ctx context.Context, offset int64, out chan<- batch) {
	for ctx.Err() == nil {
		updates, err := b.Telegram.GetUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.Logger.Printf("Telegram polling failed: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		if len(updates) == 0 {
			continue
		}
		// Telegram normally orders updates; sort defensively before advancing offset.
		sort.Slice(updates, func(i, j int) bool { return updates[i].UpdateID < updates[j].UpdateID })
		v := batch{updates: updates, ack: make(chan int64, 1)}
		select {
		case out <- v:
		case <-ctx.Done():
			return
		}
		select {
		case offset = <-v.ack:
		case <-ctx.Done():
			return
		}
	}
}
func (b *Bridge) reply(chat int64, text string) {
	for _, chunk := range telegram.Split(text) {
		b.Store.Data.Outbox = append(b.Store.Data.Outbox, state.Reply{ChatID: chat, Text: chunk})
	}
}

// compactionNotice turns one compactor result into a user-facing line. A no-op
// is silent; failures leave the conversation unchanged and never alter the
// turn's outcome.
func (b *Bridge) compactionNotice(sessionID string, res compact.Result) string {
	if res.Canceled {
		b.Logger.Printf("context compaction canceled for session %s", sessionID)
		return ""
	}
	if res.Err != nil {
		b.Logger.Printf("context compaction failed for session %s: %v", sessionID, res.Err)
		return "Context compaction failed; the conversation is unchanged."
	}
	if res.ExitCode != 0 {
		b.Logger.Printf("context compaction failed for session %s (exit %d): %s", sessionID, res.ExitCode, res.Stderr)
		return "Context compaction failed; the conversation is unchanged."
	}
	doc := res.Document
	if doc == nil {
		b.Logger.Printf("context compaction returned no document for session %s", sessionID)
		return "Context compaction failed; the conversation is unchanged."
	}
	if !doc.Compacted {
		b.Logger.Printf("context compaction skipped for session %s: %s", sessionID, doc.Reason)
		return ""
	}
	if !doc.InPlace || doc.SessionID != sessionID || (doc.SourceSessionID != "" && doc.SourceSessionID != sessionID) {
		b.Logger.Printf("context compaction result did not match session %s (in_place=%v source=%s result=%s)", sessionID, doc.InPlace, doc.SourceSessionID, doc.SessionID)
		return "Context compaction was not applied; the conversation is unchanged."
	}
	b.Logger.Printf("context compacted: session=%s before=%d after=%d checkpoint=%s", sessionID, doc.BeforeTokens, doc.AfterTokens, doc.CheckpointID)
	if doc.BeforeTokens <= 0 && doc.AfterTokens <= 0 {
		return "Context compacted."
	}
	return fmt.Sprintf("Context compacted: ~%d → ~%d estimated tokens.", doc.BeforeTokens, doc.AfterTokens)
}

func (b *Bridge) handle(u telegram.Update, cancel context.CancelFunc, compacting bool) {
	m := u.Message
	d := &b.Store.Data
	text := strings.TrimSpace(m.Text)
	if text == "" {
		b.reply(m.Chat.ID, "Send a text message; attachments and voice messages are not supported yet.")
		return
	}
	fields := strings.Fields(text)
	command := strings.SplitN(fields[0], "@", 2)[0]
	switch command {
	case "/start", "/help":
		b.reply(m.Chat.ID, "Send a task to work in the selected project. Follow-up messages continue its conversation.\n/project [name] — list or select projects\n/new — fresh conversation in selected project\n/status — current work\n/cancel — stop active work and clear queued messages\n/retry — resend failed replies (may duplicate)\n/help — this help")
	case "/project":
		if len(fields) == 1 {
			names := make([]string, 0, len(b.Config.Projects))
			for name := range b.Config.Projects {
				names = append(names, name)
			}
			sort.Strings(names)
			b.reply(m.Chat.ID, "Selected: "+d.Project+"\nProjects: "+strings.Join(names, ", "))
			return
		}
		if d.Active != nil || len(d.Queue) > 0 {
			b.reply(m.Chat.ID, "Wait for queued work to finish or use /cancel before switching projects.")
			return
		}
		if len(fields) != 2 {
			b.reply(m.Chat.ID, "Usage: /project name")
			return
		}
		path, ok := b.Config.Projects[fields[1]]
		if !ok {
			b.reply(m.Chat.ID, "Unknown project. Use /project to list configured projects.")
			return
		}
		d.Project = fields[1]
		b.reply(m.Chat.ID, "Using "+path+". Messages continue this project's saved conversation; use /new to start fresh.")
	case "/new":
		if d.Active != nil || len(d.Queue) > 0 {
			b.reply(m.Chat.ID, "Wait for work to finish or use /cancel before starting a new conversation.")
			return
		}
		delete(d.Sessions, d.Project)
		b.reply(m.Chat.ID, "Started a fresh conversation in "+d.Project+".")
	case "/status":
		status := "Idle"
		if d.Active != nil {
			status = "Working in " + d.Active.Project
			if compacting {
				status = "Compacting context in " + d.Active.Project
			}
		}
		b.reply(m.Chat.ID, fmt.Sprintf("%s\nSelected project: %s\nQueued messages: %d\nFailed or uncertain replies: %d", status, d.Project, len(d.Queue), len(d.FailedReplies)))
	case "/retry":
		if len(d.FailedReplies) == 0 {
			b.reply(m.Chat.ID, "No failed replies.")
			return
		}
		d.Outbox = append(d.Outbox, d.FailedReplies...)
		d.FailedReplies = nil
	case "/cancel":
		d.Queue = nil
		if cancel != nil {
			cancel()
			b.reply(m.Chat.ID, "Cancellation requested; queued messages cleared. Completed work is not undone.")
		} else {
			b.reply(m.Chat.ID, "No active task. Queued messages cleared.")
		}
	default:
		if strings.HasPrefix(text, "/") {
			b.reply(m.Chat.ID, "Unknown command. Use /help.")
			return
		}
		if len(d.Queue) >= 20 {
			b.reply(m.Chat.ID, "The queue is full (20 messages). Wait or use /cancel.")
			return
		}
		d.Queue = append(d.Queue, state.Job{UpdateID: u.UpdateID, ChatID: m.Chat.ID, Project: d.Project, Prompt: text})
		b.reply(m.Chat.ID, "Queued for "+d.Project+".")
	}
}
