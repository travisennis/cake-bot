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
type sessionRequest struct {
	lane string
	id   string
	ack  chan error
}
type jobRun struct {
	lane        string
	job         state.Job
	ctx         context.Context
	cancel      context.CancelFunc
	canceling   bool
	interrupted bool
}
type compactionRun struct {
	lane      string
	cancel    context.CancelFunc
	canceling bool
}
type jobResult struct {
	lane   string
	result runner.Result
}
type compactionResult struct {
	lane   string
	result compact.Result
}
type scheduler struct {
	running    map[string]*jobRun
	compacting map[string]*compactionRun
	names      []string
	next       int
}

// Run owns all state mutations. Network and cake workers communicate through channels.
func (b *Bridge) Run(ctx context.Context) error {
	if b.Logger == nil {
		b.Logger = log.Default()
	}
	if b.Config.Compaction.Enabled && b.Compactor == nil {
		return errors.New("compaction is enabled but no compactor is configured")
	}
	if b.Config.Lanes.MaxConcurrent < 1 {
		b.Config.Lanes.MaxConcurrent = 1
	}
	if b.Config.Lanes.MaxPendingPerProject < 1 {
		b.Config.Lanes.MaxPendingPerProject = 20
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
	names := projectNames(b.Config.Projects)
	if err := state.MigrateLanes(d, names, b.Config.DefaultProject); err != nil {
		return err
	}
	if d.PendingDelivery != nil {
		d.FailedReplies = append(d.FailedReplies, *d.PendingDelivery)
		d.PendingDelivery = nil
		b.reply(b.Config.OwnerID, "A reply delivery was interrupted. Use /status and /retry to recover it; retrying may duplicate a message.")
	}
	for _, name := range names {
		lane := d.Lanes[name]
		if lane.Active == nil {
			continue
		}
		chat := b.replyChat(lane.Active.ChatID)
		b.reply(chat, fmt.Sprintf("The bridge restarted during your previous task in %s. It may have changed files. I will not repeat it automatically. Queued follow-ups were kept; the lane is held. Use /cancel %s to drop them.", name, name))
		lane.Active = nil
		lane.Compacting = false
		lane.Held = true
	}
	if err := b.Store.Save(); err != nil {
		return err
	}
	workCtx, stop := context.WithCancel(ctx)
	defer stop()
	batches := make(chan batch)
	go b.poll(workCtx, d.Offset, batches)
	results := make(chan jobResult)
	compactions := make(chan compactionResult)
	sessions := make(chan sessionRequest)
	deliveries := make(chan error, 1)
	s := &scheduler{
		running:    make(map[string]*jobRun),
		compacting: make(map[string]*compactionRun),
		names:      names,
	}
	sending, stopping := false, false
	defer func() {
		stop()
		for _, run := range s.running {
			run.cancel()
		}
		for _, comp := range s.compacting {
			comp.cancel()
		}
		for i := 0; i < len(s.running); i++ {
			<-results
		}
		for i := 0; i < len(s.compacting); i++ {
			<-compactions
		}
		if sending {
			<-deliveries
		}
	}()
	done := ctx.Done()
	for {
		if !stopping && ctx.Err() != nil {
			stopping = true
			done = nil
			s.interrupt()
		}
		if !stopping {
			if err := b.schedule(workCtx, d, s, sessions, results); err != nil {
				return err
			}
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
		if stopping && len(s.running) == 0 && len(s.compacting) == 0 {
			return nil
		}
		select {
		case <-done:
			stopping = true
			done = nil
			s.interrupt()
		case batch := <-batches:
			for _, u := range batch.updates {
				if u.UpdateID < d.Offset {
					continue
				}
				if u.Message != nil && u.Message.From != nil && u.Message.From.ID == b.Config.OwnerID && u.Message.Chat.Type == "private" && u.Message.Chat.ID == b.Config.OwnerID {
					b.handle(u, d, s)
				}
				d.Offset = u.UpdateID + 1
			}
			if err := b.Store.Save(); err != nil {
				return err
			}
			batch.ack <- d.Offset
		case req := <-sessions:
			if s.running[req.lane] == nil {
				req.ack <- fmt.Errorf("session update for inactive lane %q", req.lane)
				continue
			}
			d.Sessions[req.lane] = req.id
			err := b.Store.Save()
			req.ack <- err
			if err != nil {
				return err
			}
		case got := <-results:
			run := s.running[got.lane]
			if run == nil {
				return fmt.Errorf("runner completed for inactive lane %q", got.lane)
			}
			delete(s.running, got.lane)
			lane := d.Lanes[got.lane]
			if lane == nil || lane.Active == nil {
				return fmt.Errorf("runner completed without an active job in lane %q", got.lane)
			}
			if !run.canceling && got.result.Err != nil && (run.interrupted || stopping || ctx.Err() != nil) {
				// Leave the active job in place so restart recovery reports it as
				// interrupted. The job itself is never replayed.
				if err := b.Store.Save(); err != nil {
					return err
				}
				break
			}
			job := *lane.Active
			if got.result.SessionID != "" {
				d.Sessions[job.Project] = got.result.SessionID
			}
			sessionID := d.Sessions[job.Project]
			text := got.result.Text
			held := false
			if got.result.Err != nil {
				if text != "" {
					text += "\n\n"
				}
				text += "Task stopped: " + got.result.Err.Error()
				if !run.canceling {
					lane.Held = true
					held = true
					text += fmt.Sprintf("\nProject %s is held. Use /cancel %s to drop its queued messages.", job.Project, job.Project)
				}
			}
			if text == "" {
				text = "Cake finished without a text response."
			}
			b.reply(b.replyChat(job.ChatID), text)
			shouldCompact := !stopping && !held && !run.canceling && got.result.Err == nil && b.Config.Compaction.Enabled && sessionID != ""
			if shouldCompact {
				// Keep the active job and its context alive until the compactor
				// settles. The lane cannot start another job while compacting.
				lane.Compacting = true
				if err := b.Store.Save(); err != nil {
					run.cancel()
					return err
				}
				opts := compact.Options{
					Bin:              b.Config.Compaction.Binary,
					Cwd:              b.Config.Projects[job.Project],
					SessionID:        sessionID,
					CakeBin:          b.Config.CakeBinary,
					ThresholdPercent: b.Config.Compaction.ThresholdPercent,
					KeepTokens:       b.Config.Compaction.KeepTokens,
					DebugLog:         b.Logger.Writer(),
				}
				comp := &compactionRun{lane: got.lane, cancel: run.cancel}
				s.compacting[got.lane] = comp
				go func() { compactions <- compactionResult{lane: got.lane, result: b.Compactor.Compact(run.ctx, opts)} }()
			} else {
				lane.Active = nil
				lane.Compacting = false
				run.cancel()
				if err := b.Store.Save(); err != nil {
					return err
				}
			}
		case got := <-compactions:
			comp := s.compacting[got.lane]
			if comp == nil {
				return fmt.Errorf("compactor completed for inactive lane %q", got.lane)
			}
			delete(s.compacting, got.lane)
			lane := d.Lanes[got.lane]
			if lane == nil || lane.Active == nil {
				return fmt.Errorf("compactor completed without an active job in lane %q", got.lane)
			}
			job := *lane.Active
			if text := b.compactionNotice(d.Sessions[job.Project], got.result); text != "" {
				b.reply(b.replyChat(job.ChatID), text)
			}
			lane.Active = nil
			lane.Compacting = false
			comp.cancel()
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

// schedule processes queued /new barriers and starts ready prompt jobs. The
// scheduler keeps at most one job per lane and at most the configured global
// cap, choosing ready lanes round-robin.
func (b *Bridge) schedule(ctx context.Context, d *state.Data, s *scheduler, sessions chan<- sessionRequest, results chan<- jobResult) error {
	for {
		if err := b.dispatchControl(d, s); err != nil {
			return err
		}
		if len(s.running) >= b.Config.Lanes.MaxConcurrent {
			return nil
		}
		name, ok := s.nextReady(d)
		if !ok {
			return nil
		}
		lane := d.Lanes[name]
		job := lane.Pending[0]
		lane.Pending = lane.Pending[1:]
		lane.Active = &job
		if err := b.Store.Save(); err != nil {
			return err
		}
		jobCtx, cancel := context.WithCancel(ctx)
		run := &jobRun{lane: name, job: job, ctx: jobCtx, cancel: cancel}
		s.running[name] = run
		dir := b.Config.Projects[name]
		id := d.Sessions[name]
		go func() {
			result := b.Runner.Run(jobCtx, dir, id, job.Prompt, func(id string) error {
				req := sessionRequest{lane: name, id: id, ack: make(chan error, 1)}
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
			results <- jobResult{lane: name, result: result}
		}()
	}
}

// dispatchControl applies command barriers at the head of idle lanes. Commands
// are never merged into task prompts or sent to cake.
func (b *Bridge) dispatchControl(d *state.Data, s *scheduler) error {
	for _, name := range s.names {
		lane := d.Lanes[name]
		if lane == nil {
			continue
		}
		for lane.Active == nil && !lane.Compacting && !lane.Held && len(lane.Pending) > 0 && lane.Pending[0].Kind == state.JobNew {
			job := lane.Pending[0]
			lane.Pending = lane.Pending[1:]
			delete(d.Sessions, name)
			b.reply(b.replyChat(job.ChatID), "Started a fresh conversation in "+name+".")
			if err := b.Store.Save(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *scheduler) interrupt() {
	for _, run := range s.running {
		run.interrupted = true
		run.cancel()
	}
	for _, comp := range s.compacting {
		comp.canceling = true
		comp.cancel()
	}
}

func (s *scheduler) nextReady(d *state.Data) (string, bool) {
	names := s.names
	for offset := 0; offset < len(names); offset++ {
		idx := (s.next + offset) % len(names)
		name := names[idx]
		lane := d.Lanes[name]
		if lane == nil || lane.Held || lane.Active != nil || lane.Compacting {
			continue
		}
		if s.running[name] != nil || s.compacting[name] != nil {
			continue
		}
		if len(lane.Pending) == 0 || lane.Pending[0].Kind != "" {
			continue
		}
		s.next = (idx + 1) % len(names)
		return name, true
	}
	return "", false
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

func (b *Bridge) replyChat(chat int64) int64 {
	if chat == 0 {
		return b.Config.OwnerID
	}
	return chat
}

func projectNames(projects map[string]string) []string {
	names := make([]string, 0, len(projects))
	for name := range projects {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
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

func (b *Bridge) handle(u telegram.Update, d *state.Data, s *scheduler) {
	m := u.Message
	text := strings.TrimSpace(m.Text)
	if text == "" {
		b.reply(m.Chat.ID, "Send a text message; attachments and voice messages are not supported yet.")
		return
	}
	fields := strings.Fields(text)
	command := strings.SplitN(fields[0], "@", 2)[0]
	switch command {
	case "/start", "/help":
		b.reply(m.Chat.ID, "Send a task to work in the default project. Follow-up messages continue its conversation.\n/project [name] — list or select the default project\n/new [project] — fresh conversation in the default or named project\n/status — every project lane\n/queue — pending counts and the next job per lane\n/cancel [project|all] — stop one lane or all lanes and clear their queues\n/retry — resend failed replies (may duplicate)\n/help — this help")
	case "/project":
		if len(fields) == 1 {
			b.reply(m.Chat.ID, "Default: "+d.DefaultLane+"\nProjects: "+strings.Join(s.names, ", "))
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
		d.DefaultLane = fields[1]
		b.reply(m.Chat.ID, "Default project set to "+path+". Queued work is unchanged.")
	case "/new":
		target := d.DefaultLane
		if len(fields) > 2 {
			b.reply(m.Chat.ID, "Usage: /new [project]")
			return
		}
		if len(fields) == 2 {
			target = fields[1]
		}
		lane, ok := d.Lanes[target]
		if !ok || lane == nil {
			b.reply(m.Chat.ID, "Unknown project. Use /project to list configured projects.")
			return
		}
		if lane.Held {
			b.reply(m.Chat.ID, "Project "+target+" is held after a failed task. Use /cancel "+target+" to reset it.")
			return
		}
		if lane.Active == nil && !lane.Compacting && len(lane.Pending) == 0 {
			delete(d.Sessions, target)
			b.reply(m.Chat.ID, "Started a fresh conversation in "+target+".")
			return
		}
		if len(lane.Pending) >= b.Config.Lanes.MaxPendingPerProject {
			b.reply(m.Chat.ID, fmt.Sprintf("The queue for %s is full (%d messages). Wait or use /cancel %s.", target, b.Config.Lanes.MaxPendingPerProject, target))
			return
		}
		lane.Pending = append(lane.Pending, state.Job{
			UpdateIDs:        []int64{u.UpdateID},
			ChatID:           m.Chat.ID,
			Project:          target,
			ReplyToMessageID: m.MessageID,
			Kind:             state.JobNew,
		})
		b.reply(m.Chat.ID, "Queued /new for "+target+" after its pending work.")
	case "/status":
		lines := []string{"Lanes:"}
		for _, name := range s.names {
			lane := d.Lanes[name]
			stateText := laneStatus(lane)
			lines = append(lines, name+": "+stateText)
		}
		lines = append(lines, "Default project: "+d.DefaultLane, fmt.Sprintf("Failed or uncertain replies: %d", len(d.FailedReplies)))
		b.reply(m.Chat.ID, strings.Join(lines, "\n"))
	case "/queue":
		lines := []string{"Queue:"}
		for _, name := range s.names {
			lane := d.Lanes[name]
			if lane == nil {
				lines = append(lines, name+": missing")
				continue
			}
			if len(lane.Pending) == 0 {
				lines = append(lines, name+": 0 pending")
				continue
			}
			lines = append(lines, fmt.Sprintf("%s: %d pending, next: %s", name, len(lane.Pending), lane.Pending[0].Label()))
		}
		b.reply(m.Chat.ID, strings.Join(lines, "\n"))
	case "/retry":
		if len(d.FailedReplies) == 0 {
			b.reply(m.Chat.ID, "No failed replies.")
			return
		}
		d.Outbox = append(d.Outbox, d.FailedReplies...)
		d.FailedReplies = nil
	case "/cancel":
		if len(fields) > 2 {
			b.reply(m.Chat.ID, "Usage: /cancel [project|all]")
			return
		}
		if len(fields) == 2 && fields[1] != "all" {
			target := fields[1]
			if lane, ok := d.Lanes[target]; !ok || lane == nil {
				b.reply(m.Chat.ID, "Unknown project. Use /project to list configured projects.")
				return
			}
			active := b.cancelLane(d, s, target)
			if active {
				b.reply(m.Chat.ID, "Cancellation requested for "+target+"; its queued messages were cleared. Completed work is not undone.")
			} else {
				b.reply(m.Chat.ID, "No active task in "+target+". Its queue was cleared.")
			}
			return
		}
		active := b.cancelAll(d, s)
		if active {
			b.reply(m.Chat.ID, "Cancellation requested for all lanes; queued messages were cleared. Completed work is not undone.")
		} else {
			b.reply(m.Chat.ID, "No active task. All queues were cleared.")
		}
	default:
		if strings.HasPrefix(text, "/") {
			b.reply(m.Chat.ID, "Unknown command. Use /help.")
			return
		}
		lane := d.Lanes[d.DefaultLane]
		if lane == nil {
			b.reply(m.Chat.ID, "The default project is unavailable. Use /project to select a configured project.")
			return
		}
		if lane.Held {
			b.reply(m.Chat.ID, "Project "+d.DefaultLane+" is held after a failed task. Use /cancel "+d.DefaultLane+" to reset it.")
			return
		}
		if len(lane.Pending) >= b.Config.Lanes.MaxPendingPerProject {
			b.reply(m.Chat.ID, fmt.Sprintf("The queue for %s is full (%d messages). Wait or use /cancel %s.", d.DefaultLane, b.Config.Lanes.MaxPendingPerProject, d.DefaultLane))
			return
		}
		lane.Pending = append(lane.Pending, state.Job{
			UpdateIDs:        []int64{u.UpdateID},
			ChatID:           m.Chat.ID,
			Project:          d.DefaultLane,
			Prompt:           text,
			ReplyToMessageID: m.MessageID,
		})
		b.reply(m.Chat.ID, "Queued for "+d.DefaultLane+".")
	}
}

func laneStatus(lane *state.Lane) string {
	if lane == nil {
		return "missing"
	}
	parts := make([]string, 0, 3)
	if lane.Active != nil {
		if lane.Compacting {
			parts = append(parts, "compacting")
		} else {
			parts = append(parts, "active")
		}
	}
	if lane.Held {
		parts = append(parts, "held")
	}
	if len(lane.Pending) > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", len(lane.Pending)))
	}
	if len(parts) == 0 {
		return "idle"
	}
	return strings.Join(parts, ", ")
}

func (b *Bridge) cancelLane(d *state.Data, s *scheduler, name string) bool {
	active := false
	if run := s.running[name]; run != nil {
		run.canceling = true
		run.cancel()
		active = true
	}
	if comp := s.compacting[name]; comp != nil {
		comp.canceling = true
		comp.cancel()
		active = true
	}
	lane := d.Lanes[name]
	if lane != nil {
		lane.Pending = nil
		lane.Held = false
	}
	return active
}

func (b *Bridge) cancelAll(d *state.Data, s *scheduler) bool {
	active := false
	for _, name := range s.names {
		if b.cancelLane(d, s, name) {
			active = true
		}
	}
	return active
}
