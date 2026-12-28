package bridge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	mathrand "math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/travisennis/cake-bot/internal/config"
	"github.com/travisennis/cake-bot/internal/runner"
	"github.com/travisennis/cake-bot/internal/state"
	"github.com/travisennis/cake-bot/internal/telegram"
)

type Telegram interface {
	GetMe(context.Context) (telegram.BotInfo, error)
	CreateTopic(context.Context, int64, string) (int64, error)
	SendToThread(context.Context, int64, string, int64, int64, [][]telegram.InlineKeyboardButton, string) ([]telegram.Message, error)
	Edit(context.Context, int64, int64, string, [][]telegram.InlineKeyboardButton, string) error
	React(context.Context, int64, int64) error
	Pin(context.Context, int64, int64) error
	GetUpdates(context.Context, int64) ([]telegram.Update, error)
	GetFile(context.Context, string) (telegram.File, error)
	DownloadFile(context.Context, string, io.Writer, int64) error
	AnswerCallbackQuery(context.Context, string, string) error
	SetMyCommands(context.Context, int64, []telegram.BotCommand) error
	SendChatAction(context.Context, int64, int64, string) error
}

// primaryCommands is the owner's Telegram command menu. Compatibility aliases
// remain usable when typed but are omitted to keep the menu short.
var primaryCommands = []telegram.BotCommand{
	{Command: "project", Description: "Show or choose a project"},
	{Command: "new", Description: "Start a fresh conversation after pending work"},
	{Command: "status", Description: "Show project lanes, queues, and delivery failures"},
	{Command: "stop", Description: "Stop a project or all projects and clear queues"},
	{Command: "help", Description: "Show commands and routing"},
}

const helpText = "Send a task in a project topic or shared chat. Follow-ups continue its conversation. Consecutive queued tasks run as one turn; later messages win. A failed task does not pause the project; its notice offers Try again.\n" +
	"/project — show projects; with topics, open a project topic\n" +
	"/new — start a fresh conversation in a project topic after pending work\n" +
	"/status — show lane state and delivery failures; in a topic, only that project (/queue)\n" +
	"/stop — stop the project topic's lane and clear its queue (/cancel); /stop all confirms first\n" +
	"/resend — resend failed Telegram replies, shown in /status (may duplicate)\n" +
	"/mcp reconnect <server> — reconnect one unavailable MCP server in the current project lane\n" +
	"/help — this help\n" +
	"With topics, use General for the overview and /stop all. With several projects in shared chat, replies start with the project name."

type Runner interface {
	Run(context.Context, runner.Request, runner.Events) runner.Result
}

type ownerRuntime interface {
	Retire(context.Context, string) error
	Shutdown(context.Context) error
}
type Bridge struct {
	Config   config.Config
	Store    *state.Store
	Telegram Telegram
	Runner   Runner
	EnvPath  string
	Version  string
	Logger   *log.Logger
	topicBot string

	typingInterval    time.Duration
	topicRetry        func(int) time.Duration
	attachmentTTL     time.Duration
	maxAttachmentSize int64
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
type ownerEvent struct {
	lane string
	info runner.Owner
	ack  chan error
}
type compactionEvent struct {
	lane     string
	progress runner.CompactionProgress
	ack      chan error
}
type messageEvent struct {
	lane string
	text string
	ack  chan error
}
type toolEvent struct {
	lane string
	name string
	ack  chan error
}
type jobRun struct {
	lane             string
	job              state.Job
	ctx              context.Context
	cancel           context.CancelFunc
	typingCancel     context.CancelFunc
	startedAt        time.Time
	lastTool         string
	compacting       bool
	compactionStart  time.Time
	compactionBefore uint64
	canceling        bool
	interrupted      bool
	streamed         bool
	lastText         string
}
type jobResult struct {
	lane   string
	result runner.Result
}
type deliveryResult struct {
	messages []telegram.Message
	err      error
}
type stopAllConfirmation struct {
	token    string
	snapshot string
}

type scheduler struct {
	running map[string]*jobRun
	names   []string
	next    int
	stopAll *stopAllConfirmation
	epoch   string
	typing  sync.WaitGroup
	mcp     map[string]*laneMCP
	mcpDone chan mcpReconnectDone
	mcpSeq  uint64
}

// Run owns all state mutations. Network and cake workers communicate through channels.
func (b *Bridge) Run(ctx context.Context) error {
	if b.Logger == nil {
		b.Logger = log.Default()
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
	if err := b.reconcileProjects(d); err != nil {
		return err
	}
	names := projectNames(b.Config.Projects)
	if err := state.MigrateLanes(d, names, b.Config.DefaultProject); err != nil {
		return err
	}
	d.Prune(time.Now())
	b.cleanupAttachments(d)
	if err := b.setupTopics(ctx, d, names); err != nil {
		return err
	}
	epoch, err := newStopToken()
	if err != nil {
		return err
	}
	s := &scheduler{running: make(map[string]*jobRun), names: names, epoch: epoch, mcp: make(map[string]*laneMCP), mcpDone: make(chan mcpReconnectDone, 4)}
	if d.PendingDelivery != nil {
		d.FailedReplies = append(d.FailedReplies, *d.PendingDelivery)
		d.PendingDelivery = nil
		b.reply(b.Config.OwnerID, "A reply delivery was interrupted. Use /status or /resend to recover it; resending may duplicate a message.")
	}
	b.updateDirectory(d)
	for _, name := range names {
		lane := d.Lanes[name]
		if lane.Active == nil {
			continue
		}
		job := *lane.Active
		lane.Active = nil
		lane.Failed = &state.FailedJob{
			Job:   job,
			Error: "The bridge restarted during this task.",
		}
		b.jobFeedback(job, "The bridge restarted during your previous task. It may have changed files. I will not repeat it automatically.", b.failureButtons(d, s, name))
	}
	d.Prune(time.Now())
	if err := b.Store.Save(); err != nil {
		return err
	}
	workCtx, stop := context.WithCancel(ctx)
	defer stop()
	if err := b.Telegram.SetMyCommands(workCtx, b.Config.OwnerID, primaryCommands); err != nil && workCtx.Err() == nil {
		b.Logger.Printf("could not register the Telegram command menu: %v", err)
	}
	batches := make(chan batch)
	pollErrors := make(chan error, 1)
	go b.poll(workCtx, d.Offset, batches, pollErrors)
	results := make(chan jobResult)
	sessions := make(chan sessionRequest)
	owners := make(chan ownerEvent)
	messages := make(chan messageEvent)
	tools := make(chan toolEvent)
	compactions := make(chan compactionEvent)
	mcpEvents := make(chan mcpEvent)
	deliveries := make(chan deliveryResult, 1)
	sending, stopping, mcpClosed := false, false, false
	defer func() {
		stop()
		for _, run := range s.running {
			run.cancel()
		}
		for i := 0; i < len(s.running); i++ {
			<-results
		}
		if sending {
			<-deliveries
		}
		s.typing.Wait()
		if manager, ok := b.Runner.(ownerRuntime); ok {
			if err := manager.Shutdown(context.Background()); err != nil {
				b.Logger.Printf("cake runtime shutdown failed: %v", err)
			}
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
			if err := b.schedule(workCtx, d, s, sessions, owners, messages, tools, compactions, mcpEvents, results); err != nil {
				return err
			}
		}
		if !stopping && !sending && len(d.Outbox) > 0 {
			r := d.Outbox[0]
			d.Outbox = d.Outbox[1:]
			b.prepareDelivery(d, &r)
			d.PendingDelivery = &r
			if err := b.Store.Save(); err != nil {
				return err
			}
			sending = true
			go func() {
				messages, err := b.sendReply(workCtx, r)
				deliveries <- deliveryResult{messages: messages, err: err}
			}()
		}
		if stopping && len(s.running) == 0 && !sending {
			if !mcpClosed {
				mcpClosed = true
				b.closeMCPNoticesOnShutdown(s, d)
			}
			return nil
		}
		select {
		case err := <-pollErrors:
			return err
		case <-done:
			stopping = true
			done = nil
			s.interrupt()
		case batch := <-batches:
			for _, u := range batch.updates {
				if u.UpdateID < d.Offset {
					continue
				}
				if cq := u.CallbackQuery; cq != nil {
					if callbackAllowed(cq, b.Config.OwnerID) {
						b.handleCallback(workCtx, cq, d, s)
					} else if cq.ID != "" {
						b.answerCallback(workCtx, cq.ID, "Not authorized.")
					}
					d.Offset = u.UpdateID + 1
					continue
				}
				m := u.Message
				edited := false
				if m == nil && u.EditedMessage != nil {
					m = u.EditedMessage
					edited = true
				}
				if m != nil && m.From != nil && m.From.ID == b.Config.OwnerID && m.Chat.Type == "private" && m.Chat.ID == b.Config.OwnerID {
					if edited {
						b.handleEdited(u, d, s)
					} else {
						b.handle(workCtx, u, d, s)
					}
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
		case ev := <-owners:
			if s.running[ev.lane] == nil {
				ev.ack <- fmt.Errorf("owner update for inactive lane %q", ev.lane)
				continue
			}
			if stopping {
				ev.ack <- nil
				continue
			}
			if ev.info.SessionID != "" {
				d.Sessions[ev.lane] = ev.info.SessionID
			}
			b.prepareMCPOwner(s, d, ev.lane, ev.info)
			if err := b.Store.Save(); err != nil {
				ev.ack <- err
				return err
			}
			b.Logger.Printf("cake serve ready for project %s: session=%s resumed=%t protocol=%s/%d features=%s", ev.lane, ev.info.SessionID, ev.info.Resumed, ev.info.Protocol, ev.info.Version, strings.Join(ev.info.Features, ","))
			ev.ack <- nil
		case ev := <-mcpEvents:
			if !stopping {
				b.handleMCPEvent(s, d, ev.lane, ev.event)
				if err := b.Store.Save(); err != nil {
					close(ev.ack)
					return err
				}
			}
			close(ev.ack)
		case got := <-s.mcpDone:
			if !stopping {
				b.finishMCPReconnect(s, d, got)
				if err := b.Store.Save(); err != nil {
					return err
				}
			}
		case ev := <-compactions:
			run := s.running[ev.lane]
			if run == nil {
				ev.ack <- fmt.Errorf("compaction event for inactive lane %q", ev.lane)
				continue
			}
			if stopping || run.canceling || run.interrupted {
				ev.ack <- nil
				continue
			}
			if ev.progress.Active {
				if !run.compacting || ev.progress.Status == "started" {
					run.compactionStart = time.Now()
					run.compactionBefore = ev.progress.BeforeTokens
				}
				run.compacting = true
			} else {
				run.compacting = false
				run.compactionStart = time.Time{}
				run.compactionBefore = 0
			}
			ev.ack <- nil
		case ev := <-tools:
			run := s.running[ev.lane]
			if run == nil {
				ev.ack <- fmt.Errorf("tool event for inactive lane %q", ev.lane)
				continue
			}
			if stopping || run.canceling || run.interrupted {
				ev.ack <- nil
				continue
			}
			run.lastTool = statusPreview(ev.name)
			ev.ack <- nil
		case ev := <-messages:
			run := s.running[ev.lane]
			if run == nil {
				ev.ack <- fmt.Errorf("assistant message for inactive lane %q", ev.lane)
				continue
			}
			if stopping || run.canceling || run.interrupted {
				ev.ack <- nil
				continue
			}
			text := ev.text
			if !run.streamed {
				run.streamed = true
				if count := jobMessageCount(run.job); count > 1 {
					text = fmt.Sprintf("Handled %d queued messages as one turn.\n\n%s", count, text)
				}
			}
			run.lastText = ev.text
			b.assistantFeedback(run.job, text, nil)
			if err := b.Store.Save(); err != nil {
				ev.ack <- err
				return err
			}
			ev.ack <- nil
		case got := <-results:
			run := s.running[got.lane]
			if run == nil {
				return fmt.Errorf("runner completed for inactive lane %q", got.lane)
			}
			run.stopTyping()
			delete(s.running, got.lane)
			lane := d.Lanes[got.lane]
			if lane == nil || lane.Active == nil {
				return fmt.Errorf("runner completed without an active job in lane %q", got.lane)
			}
			job := *lane.Active
			run.compacting = false
			run.compactionStart = time.Time{}
			run.compactionBefore = 0
			b.logCompactions(job.Project, got.result.Compactions)
			if got.result.ImageFallback != "" {
				b.Logger.Printf("image attachment fallback for project %s: reason=%s", job.Project, got.result.ImageFallback)
			}
			if !run.canceling && got.result.Err != nil && (run.interrupted || stopping || ctx.Err() != nil) {
				// Leave the active job in place so restart recovery reports it as
				// interrupted. The job itself is never replayed.
				if err := b.Store.Save(); err != nil {
					return err
				}
				break
			}
			mismatch := got.result.ContextMismatch()
			if mismatch {
				delete(d.Sessions, job.Project)
				b.Logger.Printf("session context mismatch for project %s; cleared saved session", job.Project)
			} else if got.result.SessionID != "" {
				d.Sessions[job.Project] = got.result.SessionID
			}
			text := got.result.Text
			if run.streamed && strings.TrimSpace(text) == strings.TrimSpace(run.lastText) {
				text = ""
			}
			markdown := got.result.Err == nil && strings.TrimSpace(text) != ""
			failed := false
			summary, hasSummary := summarizeTurn(got.result)
			if !run.canceling && !got.result.Canceled && hasSummary {
				lane.LastTurn = &summary
			}
			if !run.canceling && got.result.Err == nil && !got.result.Canceled {
				lane.Failed = nil
			}
			if run.canceling && (got.result.Canceled || errors.Is(got.result.Err, context.Canceled)) {
				b.Logger.Printf("cake task canceled for project %s", job.Project)
				if text != "" {
					text += "\n\n"
				}
				text += "Task stopped."
			} else if got.result.Err != nil {
				b.Logger.Printf("cake task failed for project %s (exit %d): %v", job.Project, got.result.ExitCode, got.result.Err)
				// The runner already appends stderr to Err. Log it separately only
				// when the error does not carry it, so the service log keeps the
				// full captured stderr without duplicating every failure.
				if got.result.Stderr != "" && !strings.Contains(got.result.Err.Error(), got.result.Stderr) {
					b.Logger.Printf("cake stderr for project %s:\n%s", job.Project, got.result.Stderr)
				}
				if text != "" {
					text += "\n\n"
				}
				text += "Task stopped: " + sanitizeFailureNotice(got.result.Err.Error())
				if hint := b.environmentHint(got.result.Err); hint != "" {
					text += "\n" + hint
				}
				if mismatch {
					text += "\nCake could not resume the saved conversation because its project context changed. The saved session was cleared; the next task will start a fresh conversation."
				}
				if !run.canceling {
					lane.Failed = &state.FailedJob{
						Job:   job,
						Error: truncateRunes(got.result.Err.Error(), failedErrorRunes),
					}
					failed = true
				}
			}
			if text == "" && !run.streamed {
				text = "Cake finished without a text response."
			}
			if count := jobMessageCount(job); count > 1 && !run.streamed {
				text = fmt.Sprintf("Handled %d queued messages as one turn.\n\n%s", count, text)
			}
			if !run.canceling && !got.result.Canceled {
				if telemetry := b.turnTelemetry(got.result, summary, hasSummary); telemetry != "" {
					if text == "" {
						text = telemetry
					} else {
						text += "\n\n" + telemetry
					}
				}
				if notice := imageFallbackNotice(got.result.ImageFallback); notice != "" {
					b.jobFeedback(job, notice, nil)
				}
				if notice := compactionNotice(got.result.Compactions); notice != "" {
					b.jobFeedback(job, notice, nil)
				}
			}
			if text != "" {
				var buttons [][]state.Button
				if failed {
					buttons = b.failureButtons(d, s, job.Project)
				}
				if markdown {
					b.assistantFeedback(job, text, buttons)
				} else {
					b.jobFeedback(job, text, buttons)
				}
			}
			lane.Active = nil
			run.cancel()
			if err := b.Store.Save(); err != nil {
				return err
			}
		case got := <-deliveries:
			sending = false
			r := d.PendingDelivery
			if r == nil {
				return errors.New("reply delivery completed without a pending reply")
			}
			b.finishDelivery(d, *r, got)
			for _, message := range got.messages {
				d.RecordReply(message.MessageID, r.Project)
			}
			if got.err != nil {
				b.Logger.Printf("reply delivery failed; use /resend to resend (may duplicate): %v", got.err)
				d.FailedReplies = append(d.FailedReplies, *r)
			}
			d.PendingDelivery = nil
			b.finishMCPDelivery(s, d, *r, got)
			d.Prune(time.Now())
			if err := b.Store.Save(); err != nil {
				return err
			}
		}
	}
}

const defaultTypingInterval = 4 * time.Second

func (b *Bridge) typingEvery() time.Duration {
	if b.typingInterval > 0 {
		return b.typingInterval
	}
	return defaultTypingInterval
}

func (b *Bridge) typeWhileActive(ctx context.Context, run *jobRun) {
	logged := false
	send := func() {
		err := b.Telegram.SendChatAction(ctx, run.job.ChatID, run.job.ThreadID, "typing")
		if err != nil && ctx.Err() == nil && !logged {
			b.Logger.Printf("typing action for project %s failed: %v", run.lane, err)
			logged = true
		}
	}
	send()
	ticker := time.NewTicker(b.typingEvery())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			send()
		}
	}
}

func (r *jobRun) stopTyping() {
	if r.typingCancel != nil {
		r.typingCancel()
		r.typingCancel = nil
	}
}

// schedule processes queued /new barriers and starts ready prompt jobs. The
// scheduler keeps at most one job per lane and at most the configured global
// cap, choosing ready lanes round-robin.
func (b *Bridge) schedule(ctx context.Context, d *state.Data, s *scheduler, sessions chan<- sessionRequest, owners chan<- ownerEvent, messages chan<- messageEvent, tools chan<- toolEvent, compactions chan<- compactionEvent, mcpEvents chan<- mcpEvent, results chan<- jobResult) error {
	for {
		if err := b.dispatchControl(ctx, d, s); err != nil {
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
		job := mergeJobs(b.takePending(lane))
		lane.Active = &job
		if err := b.Store.Save(); err != nil {
			return err
		}
		jobCtx, cancel := context.WithCancel(ctx)
		typingCtx, typingCancel := context.WithCancel(jobCtx)
		run := &jobRun{lane: name, job: job, ctx: jobCtx, cancel: cancel, typingCancel: typingCancel, startedAt: time.Now()}
		s.running[name] = run
		s.typing.Add(1)
		go func() {
			defer s.typing.Done()
			b.typeWhileActive(typingCtx, run)
		}()
		dir := b.Config.Projects[name]
		id := d.Sessions[name]
		go func() {
			sendSession := func(id string) error {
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
			}
			sendOwner := func(info runner.Owner) error {
				ev := ownerEvent{lane: name, info: info, ack: make(chan error, 1)}
				select {
				case owners <- ev:
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
				select {
				case err := <-ev.ack:
					return err
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
			}
			sendMessage := func(text string) error {
				ev := messageEvent{lane: name, text: text, ack: make(chan error, 1)}
				select {
				case messages <- ev:
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
				select {
				case err := <-ev.ack:
					return err
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
			}
			sendTool := func(tool string) error {
				ev := toolEvent{lane: name, name: tool, ack: make(chan error, 1)}
				select {
				case tools <- ev:
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
				select {
				case err := <-ev.ack:
					return err
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
			}
			sendCompaction := func(progress runner.CompactionProgress) error {
				ev := compactionEvent{lane: name, progress: progress, ack: make(chan error, 1)}
				select {
				case compactions <- ev:
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
				select {
				case err := <-ev.ack:
					return err
				case <-jobCtx.Done():
					return jobCtx.Err()
				}
			}
			sendMCP := func(event runner.MCPEvent) {
				ev := mcpEvent{lane: name, event: event, ack: make(chan struct{})}
				select {
				case mcpEvents <- ev:
				case <-ctx.Done():
					return
				}
				select {
				case <-ev.ack:
				case <-ctx.Done():
				}
			}
			result := b.Runner.Run(jobCtx, runner.Request{Lane: name, Dir: dir, SessionID: id, Prompt: job.Prompt, Images: job.Images}, runner.Events{
				OnReady:      sendOwner,
				OnSession:    sendSession,
				OnAssistant:  sendMessage,
				OnTool:       sendTool,
				OnCompaction: sendCompaction,
				OnMCP:        sendMCP,
			})
			results <- jobResult{lane: name, result: result}
		}()
	}
}

// takePending removes the next runnable group from a lane. With coalescing
// enabled it stops at a control job, which remains as a barrier.
func (b *Bridge) takePending(lane *state.Lane) []state.Job {
	count := 1
	if b.Config.Lanes.Coalesce {
		count = 0
		for count < len(lane.Pending) && count < b.Config.Lanes.MaxPendingPerProject && lane.Pending[count].Kind == "" && !lane.Pending[count].Retry && lane.Pending[count].ThreadID == lane.Pending[0].ThreadID {
			count++
		}
		if count == 0 {
			count = 1
		}
	}
	jobs := append([]state.Job(nil), lane.Pending[:count]...)
	lane.Pending = lane.Pending[count:]
	return jobs
}

// mergeJobs combines consecutive task messages into one prompt with numbered
// parts. The final reply threads to the last source message.
func mergeJobs(jobs []state.Job) state.Job {
	if len(jobs) == 1 {
		return jobs[0]
	}
	last := jobs[len(jobs)-1]
	prefixStripped := jobs[0].PrefixStripped
	for _, job := range jobs[1:] {
		if job.PrefixStripped != prefixStripped {
			prefixStripped = false
			break
		}
	}
	merged := state.Job{
		ChatID:           last.ChatID,
		ThreadID:         last.ThreadID,
		Project:          jobs[0].Project,
		PrefixStripped:   prefixStripped,
		ReplyToMessageID: last.ReplyToMessageID,
	}
	parts := make([]string, 0, len(jobs))
	for _, job := range jobs {
		merged.UpdateIDs = append(merged.UpdateIDs, job.UpdateIDs...)
		merged.Attachments = append(merged.Attachments, job.Attachments...)
		merged.Images = append(merged.Images, job.Images...)
		sources := job.SourceMessageIDs
		if len(sources) == 0 && job.ReplyToMessageID != 0 {
			sources = []int64{job.ReplyToMessageID}
		}
		merged.SourceMessageIDs = append(merged.SourceMessageIDs, sources...)
		parts = append(parts, job.Prompt)
	}
	merged.Prompt = coalescedPrompt(parts)
	return merged
}

func coalescedPrompt(parts []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The following %d messages were sent in order. Treat them as one request; later messages override earlier messages on conflict.\n\n", len(parts))
	for i, part := range parts {
		fmt.Fprintf(&b, "%d. %s\n", i+1, strings.ReplaceAll(strings.TrimSpace(part), "\n", "\n   "))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func jobMessageCount(job state.Job) int {
	if len(job.SourceMessageIDs) > 0 {
		return len(job.SourceMessageIDs)
	}
	if job.ReplyToMessageID != 0 {
		return 1
	}
	if len(job.UpdateIDs) > 1 {
		return len(job.UpdateIDs)
	}
	return 1
}

// dispatchControl applies command barriers at the head of idle lanes. Commands
// are never merged into task prompts or sent to cake.
func (b *Bridge) dispatchControl(ctx context.Context, d *state.Data, s *scheduler) error {
	for _, name := range s.names {
		lane := d.Lanes[name]
		if lane == nil {
			continue
		}
		for lane.Active == nil && len(lane.Pending) > 0 && lane.Pending[0].Kind == state.JobNew {
			job := lane.Pending[0]
			lane.Pending = lane.Pending[1:]
			delete(d.Sessions, name)
			lane.Failed = nil
			b.clearMCPOwner(s, d, name, true)
			if manager, ok := b.Runner.(ownerRuntime); ok {
				if err := manager.Retire(ctx, name); err != nil {
					b.Logger.Printf("could not retire cake serve owner for project %s: %v", name, err)
				}
			}
			b.jobFeedback(job, "Started a fresh conversation.", nil)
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
}

func (s *scheduler) nextReady(d *state.Data) (string, bool) {
	names := s.names
	for offset := 0; offset < len(names); offset++ {
		idx := (s.next + offset) % len(names)
		name := names[idx]
		lane := d.Lanes[name]
		if lane == nil || lane.Active != nil {
			continue
		}
		if s.running[name] != nil {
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

func (b *Bridge) poll(ctx context.Context, offset int64, out chan<- batch, fatal chan<- error) {
	attempt := 0
	for ctx.Err() == nil {
		updates, err := b.Telegram.GetUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if telegram.ErrorCode(err) == 401 {
				fatalErr := fmt.Errorf("Telegram polling rejected credentials (401); check the bot token: %w", err)
				b.Logger.Printf("%v", fatalErr)
				select {
				case fatal <- fatalErr:
				case <-ctx.Done():
				}
				return
			}
			attempt++
			delay := pollDelay(err, attempt)
			switch telegram.ErrorCode(err) {
			case 409:
				b.Logger.Printf("Telegram polling conflict (409); another getUpdates consumer or webhook is active; retrying in %s", delay)
			case 429:
				b.Logger.Printf("Telegram polling rate-limited (429); retrying in %s", delay)
			default:
				b.Logger.Printf("Telegram polling failed: %v; retrying in %s", err, delay)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			continue
		}
		attempt = 0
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

func pollDelay(err error, attempt int) time.Duration {
	switch code := telegram.ErrorCode(err); {
	case code == 429:
		if seconds := telegram.RetryAfter(err); seconds > 0 {
			delay := time.Duration(seconds) * time.Second
			if delay > 5*time.Minute {
				return 5 * time.Minute
			}
			return delay
		}
		return 2 * time.Second
	case code == 409:
		return 30 * time.Second
	case code == 0 || code >= 500:
		return pollBackoff(attempt)
	default:
		return 5 * time.Second
	}
}

func pollBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	base := time.Second
	for i := 1; i < attempt && base < 30*time.Second; i++ {
		base *= 2
	}
	if base > 30*time.Second {
		base = 30 * time.Second
	}
	if quarter := int64(base / 4); quarter > 0 {
		base += time.Duration(mathrand.Int64N(quarter))
	}
	return base
}

func (b *Bridge) reply(chat int64, text string) {
	b.replyTo(chat, text, 0, "")
}

func (b *Bridge) enqueueReply(reply state.Reply) error {
	err := b.Store.Data.EnqueueReply(reply)
	if err != nil && b.Logger != nil {
		b.Logger.Printf("refusing Telegram reply: %v", err)
	}
	return err
}

func (b *Bridge) enqueueReplies(replies []state.Reply) error {
	err := b.Store.Data.EnqueueReplies(replies)
	if err != nil && b.Logger != nil {
		b.Logger.Printf("refusing Telegram replies: %v", err)
	}
	return err
}

// projectLabel returns the visible destination for a project-addressed reply.
// A single-project chat and the project's own topic omit it because there is
// no ambiguity; shared chat and cross-project contexts keep it.
func (b *Bridge) projectLabel(project string, threadID int64) string {
	if project == "" || len(b.Config.Projects) < 2 {
		return ""
	}
	if threadID > 0 && b.topicBot != "" && b.Store != nil && b.Store.Data.Topics[project] == threadID {
		return ""
	}
	return project + " · "
}

// replyTo queues chunked text with an optional source message and project. The
// project is recorded only after Telegram returns the sent message id. With
// several projects configured, the destination label keeps later messages
// recognizable even when the user has switched context.
func (b *Bridge) replyTo(chat int64, text string, replyToMessageID int64, project string) {
	b.queueInThread(chat, text, replyToMessageID, 0, project, nil, false)
}

func (b *Bridge) queueInThread(chat int64, text string, replyToMessageID, threadID int64, project string, buttons [][]state.Button, markdown bool) {
	prefix := b.projectLabel(project, threadID)
	parseMode := ""
	if b.Config.Telegram.Format == "html" {
		if markdown {
			text = telegram.MarkdownToHTML(text)
		} else {
			text = telegram.EscapeHTML(text)
		}
		prefix = telegram.EscapeHTML(prefix)
		parseMode = "HTML"
	}
	text = prefix + text
	var chunks []string
	if parseMode == "HTML" {
		chunks = telegram.SplitHTML(text)
	} else {
		chunks = telegram.Split(text)
	}
	replies := make([]state.Reply, 0, len(chunks))
	for i, chunk := range chunks {
		reply := state.Reply{
			ChatID:           chat,
			Text:             chunk,
			ParseMode:        parseMode,
			ThreadID:         threadID,
			ReplyToMessageID: replyToMessageID,
			Project:          project,
		}
		if i == 0 {
			reply.Buttons = buttons
		}
		replies = append(replies, reply)
	}
	b.enqueueReplies(replies)
}

func (b *Bridge) sendReply(ctx context.Context, reply state.Reply) ([]telegram.Message, error) {
	keyboard := make([][]telegram.InlineKeyboardButton, 0, len(reply.Buttons))
	for _, row := range reply.Buttons {
		buttons := make([]telegram.InlineKeyboardButton, 0, len(row))
		for _, button := range row {
			if button.Text == "" || (button.CallbackData == "" && button.URL == "") {
				continue
			}
			buttons = append(buttons, telegram.InlineKeyboardButton{Text: button.Text, CallbackData: button.CallbackData, URL: button.URL})
		}
		if len(buttons) > 0 {
			keyboard = append(keyboard, buttons)
		}
	}
	if reply.PinID > 0 {
		return nil, b.Telegram.Pin(ctx, reply.ChatID, reply.PinID)
	}
	if reply.ReceiptID > 0 && b.Telegram.React(ctx, reply.ChatID, reply.ReceiptID) == nil {
		return nil, nil
	}
	if reply.EditID > 0 {
		err := b.Telegram.Edit(ctx, reply.ChatID, reply.EditID, reply.Text, keyboard, reply.ParseMode)
		if err == nil {
			return []telegram.Message{{MessageID: reply.EditID}}, nil
		}
		// A deleted feedback message can be replaced at its original destination.
		if !telegram.MissingEdit(err) {
			return nil, err
		}
	}
	return b.Telegram.SendToThread(ctx, reply.ChatID, reply.Text, reply.ReplyToMessageID, reply.ThreadID, keyboard, reply.ParseMode)
}

func (b *Bridge) replyChat(chat int64) int64 {
	if chat == 0 {
		return b.Config.OwnerID
	}
	return chat
}

// reconcileProjects retires state for projects that are no longer configured
// and records the resolved path of every configured project. A project with
// unfinished work is never retired implicitly; its lane, legacy queue, or
// legacy active task must be cleared first. A configured project whose path
// changed is rejected because its saved conversation may belong to the old
// directory.
func (b *Bridge) reconcileProjects(d *state.Data) error {
	names := d.ProjectNames()
	sort.Strings(names)
	for _, name := range names {
		path, configured := b.Config.Projects[name]
		if configured {
			if old, ok := d.ProjectPaths[name]; ok && old != path {
				return fmt.Errorf("saved project %q moved from %s to %s; restore the saved path, or remove the alias and restart once before adding the new path", name, old, path)
			}
			continue
		}
		if err := d.RemoveProject(name); err != nil {
			return fmt.Errorf("saved project %q is no longer configured but still has %w; restore it in the configuration and use /stop %s in Telegram before removing it", name, err, name)
		}
		b.Logger.Printf("Retired saved state for project %q because it is no longer configured", name)
	}
	if d.DefaultLane != "" {
		if _, ok := b.Config.Projects[d.DefaultLane]; !ok {
			b.Logger.Printf("Default project %q is no longer configured; using %s", d.DefaultLane, b.Config.DefaultProject)
			d.DefaultLane = b.Config.DefaultProject
		}
	}
	if d.ProjectPaths == nil {
		d.ProjectPaths = make(map[string]string, len(b.Config.Projects))
	}
	for name, path := range b.Config.Projects {
		d.ProjectPaths[name] = path
	}
	return nil
}

func projectNames(projects map[string]string) []string {
	names := make([]string, 0, len(projects))
	for name := range projects {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

const (
	projectCallbackPrefix = "project:"
	projectCallbackLimit  = 64
	projectButtonsPerRow  = 2

	stopAllCallbackPrefix = "stop-all:"
	stopAllConfirmChoice  = "c"
	stopAllKeepChoice     = "k"
	stopAllTokenBytes     = 8
)

func projectPickerButtons(names []string) [][]state.Button {
	rows := make([][]state.Button, 0, (len(names)+1)/projectButtonsPerRow)
	for _, name := range names {
		data := projectKey(name)
		button := state.Button{Text: name, CallbackData: data}
		if len(rows) == 0 || len(rows[len(rows)-1]) == projectButtonsPerRow {
			rows = append(rows, []state.Button{button})
			continue
		}
		rows[len(rows)-1] = append(rows[len(rows)-1], button)
	}
	return rows
}

func newStopToken() (string, error) {
	var raw [stopAllTokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func stopAllCallback(data string) (choice, token string, ok bool) {
	rest, found := strings.CutPrefix(data, stopAllCallbackPrefix)
	if !found {
		return "", "", false
	}
	choice, token, found = strings.Cut(rest, ":")
	if !found || token == "" || (choice != stopAllConfirmChoice && choice != stopAllKeepChoice) {
		return "", "", false
	}
	return choice, token, true
}

// stopAllSignature binds a confirmation to the exact work shown. A changed
// active turn or queue invalidates the old buttons.
func stopAllSignature(d *state.Data, s *scheduler) string {
	h := sha256.New()
	for _, name := range s.names {
		lane := d.Lanes[name]
		_, running := s.running[name]
		fmt.Fprintf(h, "name=%q;running=%t;", name, running)
		if lane == nil {
			h.Write([]byte("lane=nil;"))
			continue
		}
		fmt.Fprintf(h, "active=%+v;pending=%+v;", lane.Active, lane.Pending)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func stopAllPrompt(d *state.Data, s *scheduler) (string, bool) {
	lines := []string{"Stop all projects?"}
	affected := 0
	for _, name := range s.names {
		lane := d.Lanes[name]
		if lane == nil {
			continue
		}
		status := laneStatus(lane)
		if status == "ready" {
			continue
		}
		affected++
		lines = append(lines, name+": "+status)
	}
	if affected == 0 {
		return "No active task or queued messages. Nothing to stop.", false
	}
	lines = append(lines, "This cancels active work and clears every queue. Completed work is not undone.")
	return strings.Join(lines, "\n"), true
}

func (b *Bridge) requestStopAll(m *telegram.Message, d *state.Data, s *scheduler) {
	s.stopAll = nil
	text, ok := stopAllPrompt(d, s)
	if !ok {
		b.replyTo(m.Chat.ID, text, m.MessageID, "")
		return
	}
	token, err := newStopToken()
	if err != nil {
		b.Logger.Printf("stop-all confirmation token failed: %v", err)
		b.replyTo(m.Chat.ID, "Could not prepare the confirmation. Nothing was stopped.", m.MessageID, "")
		return
	}
	s.stopAll = &stopAllConfirmation{token: token, snapshot: stopAllSignature(d, s)}
	buttons := [][]state.Button{{
		{Text: "Stop all projects", CallbackData: stopAllCallbackPrefix + stopAllConfirmChoice + ":" + token},
		{Text: "Keep working", CallbackData: stopAllCallbackPrefix + stopAllKeepChoice + ":" + token},
	}}
	b.respond(m, text, "", buttons)
}

func (b *Bridge) sendProjectPicker(m *telegram.Message, d *state.Data, s *scheduler) {
	if b.hasTopics() {
		b.topicDirectory(m, d, s)
		return
	}
	if len(s.names) == 1 {
		b.replyTo(m.Chat.ID, "Current project: "+d.DefaultLane+"\nProjects: "+strings.Join(s.names, ", "), m.MessageID, "")
		return
	}
	buttons := projectPickerButtons(s.names)
	text := "Current project: " + d.DefaultLane + "\nTap a project to switch. Queued work is unchanged."
	b.respond(m, text, "", buttons)
}

func callbackAllowed(cq *telegram.CallbackQuery, owner int64) bool {
	return cq != nil && cq.ID != "" && cq.From != nil && cq.From.ID == owner &&
		cq.Message != nil && cq.Message.Chat.Type == "private" && cq.Message.Chat.ID == owner
}

func (b *Bridge) handleCallback(ctx context.Context, cq *telegram.CallbackQuery, d *state.Data, s *scheduler) {
	if cq.Data == "resend-replies" {
		if b.resendFailedReplies(cq.Message, d) {
			b.answerCallback(ctx, cq.ID, "Resending failed replies.")
		} else {
			b.answerCallback(ctx, cq.ID, "Nothing to resend.")
		}
		return
	}
	if b.handleProjectAction(ctx, cq, d, s) {
		return
	}
	if strings.HasPrefix(cq.Data, mcpCallbackPrefix) {
		b.handleMCPCallback(ctx, cq, d, s)
		return
	}
	if strings.HasPrefix(cq.Data, stopAllCallbackPrefix) {
		choice, token, ok := stopAllCallback(cq.Data)
		if !ok {
			b.answerCallback(ctx, cq.ID, "Unknown confirmation action.")
			return
		}
		b.handleStopAllCallback(ctx, cq, d, s, choice, token)
		return
	}
	if !strings.HasPrefix(cq.Data, projectCallbackPrefix) && !strings.HasPrefix(cq.Data, "project#") {
		b.answerCallback(ctx, cq.ID, "Unknown picker action.")
		return
	}
	name := ""
	for _, n := range s.names {
		if projectKey(n) == cq.Data {
			name = n
			break
		}
	}
	if !projectConfigured(name, s.names) {
		b.answerCallback(ctx, cq.ID, "That project is no longer configured. Use /project.")
		return
	}
	if b.hasTopics() || cq.Message.MessageThreadID != 0 {
		if b.topicBot != "" && d.Topics[name] > 0 {
			b.topicDirectory(cq.Message, d, s)
			b.answerCallback(ctx, cq.ID, "Open the project from /project.")
		} else {
			b.answerCallback(ctx, cq.ID, "No topic is bound to "+name+". Open a new topic and send /bind "+name+".")
		}
		return
	}
	d.DefaultLane = name
	b.updateDirectory(d)
	b.replyTo(cq.Message.Chat.ID, "Default project set to "+b.Config.Projects[name]+". Queued work is unchanged.", cq.Message.MessageID, "")
	b.answerCallback(ctx, cq.ID, "Switched to "+name+".")
}

func (b *Bridge) handleStopAllCallback(ctx context.Context, cq *telegram.CallbackQuery, d *state.Data, s *scheduler, choice, token string) {
	pending := s.stopAll
	if pending == nil || pending.token != token {
		b.replyTo(cq.Message.Chat.ID, "That confirmation expired. Run /stop all again.", cq.Message.MessageID, "")
		b.answerCallback(ctx, cq.ID, "Confirmation expired.")
		return
	}
	s.stopAll = nil
	if choice == stopAllKeepChoice {
		b.replyTo(cq.Message.Chat.ID, "Kept working. Nothing was stopped.", cq.Message.MessageID, "")
		b.answerCallback(ctx, cq.ID, "Nothing was stopped.")
		return
	}
	if stopAllSignature(d, s) != pending.snapshot {
		b.replyTo(cq.Message.Chat.ID, "Work changed since the confirmation was shown. Nothing was stopped. Run /stop all again.", cq.Message.MessageID, "")
		b.answerCallback(ctx, cq.ID, "Work changed; nothing was stopped.")
		return
	}
	active := b.cancelAll(d, s)
	if active {
		b.replyTo(cq.Message.Chat.ID, "Cancellation requested for all lanes; queued messages were cleared. Completed work is not undone.", cq.Message.MessageID, "")
	} else {
		b.replyTo(cq.Message.Chat.ID, "No active task. All queues were cleared.", cq.Message.MessageID, "")
	}
	b.answerCallback(ctx, cq.ID, "Stop requested for all projects.")
}

func (b *Bridge) answerCallback(ctx context.Context, id, text string) {
	if id == "" {
		return
	}
	go func() {
		answerCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := b.Telegram.AnswerCallbackQuery(answerCtx, id, text); err != nil && answerCtx.Err() == nil {
			b.Logger.Printf("Telegram callback answer failed: %v", err)
		}
	}()
}

func projectConfigured(project string, projects []string) bool {
	for _, name := range projects {
		if name == project {
			return true
		}
	}
	return false
}

func fieldArg(fields []string) string {
	if len(fields) == 2 {
		return fields[1]
	}
	return ""
}

// resendFailedReplies re-enqueues failed or uncertain Telegram replies and
// reports whether any replies were admitted to the durable outbox.
func (b *Bridge) resendFailedReplies(m *telegram.Message, d *state.Data) bool {
	if len(d.FailedReplies) == 0 {
		b.respond(m, "No failed replies.", "", nil)
		return false
	}
	affected := map[string]string{}
	for _, r := range d.FailedReplies {
		name := r.Project
		if name == "" {
			name = "shared chat"
		}
		affected[name] = ""
	}
	if err := b.enqueueReplies(d.FailedReplies); err != nil {
		b.respond(m, "Could not resend failed replies: the durable outbox is full. Wait for pending delivery, then resend again.", "", nil)
		return false
	}
	d.FailedReplies = nil
	b.respond(m, "Resending Telegram replies for "+strings.Join(projectNames(affected), ", ")+". Uncertain deliveries may appear twice.", "", nil)
	return true
}

func (b *Bridge) handle(ctx context.Context, u telegram.Update, d *state.Data, s *scheduler) {
	m := u.Message
	text := strings.TrimSpace(m.Text)
	fields := strings.Fields(text)
	reply := func(text string) { b.respond(m, text, "", nil) }
	if len(fields) == 0 {
		if m.TopicCreated != nil {
			return
		}
		fileID, size, photo, unsupported := attachmentFile(m)
		if fileID != "" {
			file, err := b.saveAttachment(ctx, fileID, size, photo)
			if err != nil {
				reply(attachmentErrorMessage(err))
				return
			}
			var images []string
			if photo {
				images = []string{file}
			}
			b.routeInput(ctx, u, d, s, "", "", attachmentPrompt(file, m.Caption), []string{file}, images)
			return
		}
		if unsupported {
			reply("Voice, audio, video, stickers, and other media are not supported. Send a document or a photo, or type a task.")
			return
		}
		reply("Send a text message, a document, or a photo.")
		return
	}
	command := strings.SplitN(fields[0], "@", 2)[0]
	topic := b.topicProject(m.MessageThreadID)
	inGeneralTopics := topic == "" && m.MessageThreadID == 0 && b.hasTopics()
	switch command {
	case "/bind":
		b.bindTopic(m, d, s, fields)
		return
	case "/start":
		switch {
		case topic != "":
			reply("You’re in " + topic + ". Send a task.")
		case b.hasTopics():
			b.topicDirectory(m, d, s)
		case len(s.names) == 1:
			reply("You’re in " + d.DefaultLane + ". Send a task.")
		default:
			b.updateDirectory(d)
			b.sendProjectPicker(m, d, s)
		}
	case "/help":
		reply(helpText)
	case "/project", "/switch":
		if b.hasTopics() {
			b.topicDirectory(m, d, s)
			return
		}
		if len(fields) == 1 {
			b.sendProjectPicker(m, d, s)
			return
		}
		if len(fields) != 2 {
			reply("Usage: " + command + " [name]")
			return
		}
		b.routeInput(ctx, u, d, s, "/switch", fields[1], "", nil, nil)
	case "/to":
		if b.hasTopics() {
			if topic != "" {
				reply("Inside a project topic, tasks go to " + topic + ". Send the task directly.")
			} else {
				reply("Open a project topic to send a task.")
			}
			return
		}
		if len(fields) < 3 {
			reply("Usage: /to <project> <task>")
			return
		}
		task := oneOffPrompt(text, fields)
		b.routeInput(ctx, u, d, s, "", fields[1], task, nil, nil)
	case "/new", "/stop", "/cancel":
		isStop := command != "/new"
		if topic != "" {
			if len(fields) > 1 {
				if isStop && strings.EqualFold(fields[1], "all") {
					reply("Open General for controls that affect all projects.")
				} else {
					reply("Inside a project topic, " + command + " applies only to " + topic + ". Send it without a project argument.")
				}
				return
			}
			b.applyInput(ctx, m, u.UpdateID, d, s, command, topic, "", nil, nil, false)
			return
		}
		if inGeneralTopics {
			if isStop && len(fields) == 2 && strings.EqualFold(fields[1], "all") {
				b.requestStopAll(m, d, s)
				return
			}
			if isStop {
				reply("Open a project topic to stop that project, or use /stop all to stop every project.")
			} else {
				reply("Open a project topic to start a fresh conversation.")
			}
			return
		}
		if len(fields) > 2 {
			reply("Usage: " + command + " [project]")
			return
		}
		if strings.EqualFold(fieldArg(fields), "all") {
			if command == "/new" {
				reply("Usage: /new [project]")
				return
			}
			if m.MessageThreadID != 0 {
				reply("Open General for controls that affect all projects.")
				return
			}
			b.requestStopAll(m, d, s)
			return
		}
		b.routeInput(ctx, u, d, s, command, fieldArg(fields), "", nil, nil)
	case "/status", "/queue":
		if b.hasTopics() && len(fields) > 1 {
			if topic != "" {
				reply("Inside a project topic, " + command + " shows only " + topic + ". Send it without a project argument.")
			} else {
				reply(command + " does not take a project argument in General.")
			}
			return
		}
		b.showStatus(m, d, s, topic)
	case "/resend":
		b.resendFailedReplies(m, d)
	case "/mcp":
		b.handleMCPCommand(ctx, m, d, s, topic, text)
	default:
		if strings.HasPrefix(text, "/") {
			reply("Unknown command. Use /help.")
			return
		}
		b.routeInput(ctx, u, d, s, "", "", text, nil, nil)
	}
}

func (b *Bridge) applyInput(ctx context.Context, m *telegram.Message, updateID int64, d *state.Data, s *scheduler, command, target, prompt string, attachments, images []string, prefixStripped bool) {
	replyProject := func(text, project string) { b.respondToProject(m, text, project, nil) }
	lane := d.Lanes[target]
	switch command {
	case "":
		b.enqueueTask(d, s, m, updateID, target, prompt, attachments, images, "Task queued.", b.targetThread(target), prefixStripped)
	case "/switch":
		d.DefaultLane = target
		b.respond(m, "Default project set to "+b.Config.Projects[target]+". Queued work is unchanged.", "", nil)
		b.updateDirectory(d)
	case "/new":
		if lane.Active == nil && len(lane.Pending) == 0 {
			b.clearMCPOwner(s, d, target, true)
			if manager, ok := b.Runner.(ownerRuntime); ok {
				if err := manager.Retire(ctx, target); err != nil {
					b.Logger.Printf("could not retire cake serve owner for project %s: %v", target, err)
				}
			}
			delete(d.Sessions, target)
			lane.Failed = nil
			replyProject("Started a fresh conversation.", target)
			return
		}
		if len(lane.Pending) >= b.Config.Lanes.MaxPendingPerProject {
			replyProject(fmt.Sprintf("Queue is full (%d messages). Wait or use /stop %s.", b.Config.Lanes.MaxPendingPerProject, target), target)
			return
		}
		lane.Pending = append(lane.Pending, state.Job{
			UpdateIDs:        []int64{updateID},
			SourceMessageIDs: []int64{m.MessageID},
			ChatID:           m.Chat.ID,
			Project:          target,
			ThreadID:         b.targetThread(target),
			ReplyToMessageID: sourceReply(m, b.targetThread(target)),
			Kind:             state.JobNew,
		})
		replyProject("Queued /new after its pending work.", target)
	case "/stop", "/cancel":
		count := len(lane.Pending)
		active := b.cancelLane(d, s, target)
		if active {
			replyProject(fmt.Sprintf("Cancellation requested. Cleared %s. Completed work is not undone.", pendingLabel(count)), target)
		} else {
			replyProject(fmt.Sprintf("No active task. Cleared %s.", pendingLabel(count)), target)
		}

	}
}

func (b *Bridge) enqueueTask(d *state.Data, s *scheduler, m *telegram.Message, updateID int64, project, prompt string, attachments, images []string, ack string, threadID int64, prefixStripped bool) bool {
	lane := d.Lanes[project]
	if lane == nil {
		b.respond(m, "The selected project is unavailable. Use /project to select a configured project.", "", nil)
		return false
	}
	if prompt == "" {
		b.respondToProject(m, "Send a task after the project prefix.", project, nil)
		return false
	}
	if len(lane.Pending) >= b.Config.Lanes.MaxPendingPerProject {
		b.respondToProject(m, fmt.Sprintf("Queue is full (%d messages). Wait or use /stop %s.", b.Config.Lanes.MaxPendingPerProject, project), project, nil)
		return false
	}

	job := state.Job{
		UpdateIDs:        []int64{updateID},
		ChatID:           m.Chat.ID,
		Project:          project,
		Prompt:           prompt,
		PrefixStripped:   prefixStripped,
		Attachments:      attachments,
		Images:           images,
		ThreadID:         threadID,
		ReplyToMessageID: sourceReply(m, threadID),
	}
	if m.MessageID > 0 {
		job.SourceMessageIDs = []int64{m.MessageID}
	}
	lane.Pending = append(lane.Pending, job)
	b.queueReceipt(m, d, s, job, ack)
	return true
}

func (b *Bridge) handleEdited(u telegram.Update, d *state.Data, s *scheduler) {
	m := u.EditedMessage
	reply := func(text string) {
		b.respond(m, text, "", nil)
	}
	replyProject := func(text, project string) {
		b.respondToProject(m, text, project, nil)
	}
	text := strings.TrimSpace(m.Text)
	if text == "" {
		reply("Edited attachments are not supported. Send the file as a new message.")
		return
	}
	fields := strings.Fields(text)
	oneOff := strings.SplitN(fields[0], "@", 2)[0] == "/to" && len(fields) >= 3
	if strings.HasPrefix(text, "/") && !oneOff {
		reply("Edited commands are not supported. Send the command as a new message.")
		return
	}
	promptFor := func(name string, prefixStripped bool) string {
		if oneOff {
			dest := matches(s.names, fields[1])
			if len(dest) != 1 || dest[0] != name {
				return ""
			}
			return oneOffPrompt(text, fields)
		}
		return editedPrompt(text, name, b.Config.Routing, prefixStripped)
	}
	for _, name := range s.names {
		lane := d.Lanes[name]
		if lane == nil {
			continue
		}
		for i := range lane.Pending {
			job := &lane.Pending[i]
			if !jobHasMessage(*job, m.MessageID) {
				continue
			}
			if job.Kind != "" {
				replyProject("That queued command cannot be edited. Use /stop "+name+" to drop it.", name)
				return
			}
			prompt := promptFor(name, job.PrefixStripped)
			if prompt == "" {
				replyProject("Keep the original project and include the revised task.", name)
				return
			}
			job.Prompt = prompt
			replyProject("Updated the queued message.", name)
			return
		}
	}
	for _, name := range s.names {
		lane := d.Lanes[name]
		if lane == nil || lane.Active == nil || !jobHasMessage(*lane.Active, m.MessageID) {
			continue
		}
		prompt := promptFor(name, lane.Active.PrefixStripped)
		if prompt == "" {
			replyProject("Keep the original project and include the revised task.", name)
			return
		}
		b.enqueueTask(d, s, m, u.UpdateID, name, prompt, nil, nil, "Edited message queued.", lane.Active.ThreadID, lane.Active.PrefixStripped)
		return
	}
	reply("That message is no longer queued. Send it as a new message if needed.")
}

func editedPrompt(text, project string, routing config.Routing, prefixStripped bool) string {
	text = strings.TrimSpace(text)
	if prefixStripped && routing.Prefix {
		if alias, prompt, ok := strings.Cut(text, ":"); ok && strings.EqualFold(alias, project) {
			return strings.TrimSpace(prompt)
		}
	}
	return text
}

func jobHasMessage(job state.Job, messageID int64) bool {
	if messageID <= 0 {
		return false
	}
	if job.ReplyToMessageID == messageID {
		return true
	}
	for _, id := range job.SourceMessageIDs {
		if id == messageID {
			return true
		}
	}
	return false
}

func statusText(d *state.Data, s *scheduler) string {
	current := d.DefaultLane
	lines := []string{"Current project: " + current}
	currentSeen := false
	for _, name := range s.names {
		if name == current {
			lines = append(lines, statusLaneLine(name, d.Lanes[name], s.running[name]))
			currentSeen = true
			break
		}
	}
	if !currentSeen {
		lines = append(lines, statusLaneLine(current, d.Lanes[current], s.running[current]))
	}
	others := make([]string, 0, len(s.names))
	for _, name := range s.names {
		if name != current {
			others = append(others, statusLaneLine(name, d.Lanes[name], s.running[name]))
		}
	}
	if len(others) > 0 {
		lines = append(lines, "Other projects:")
		lines = append(lines, others...)
	}
	lines = append(lines, fmt.Sprintf("Failed or uncertain replies: %d", len(d.FailedReplies)))
	return strings.Join(lines, "\n")
}

func projectOverviewText(d *state.Data, s *scheduler) string {
	lines := make([]string, 0, len(s.names)+1)
	for _, name := range s.names {
		lines = append(lines, statusLaneLine(name, d.Lanes[name], s.running[name]))
	}
	lines = append(lines, fmt.Sprintf("Failed or uncertain replies: %d", len(d.FailedReplies)))
	return strings.Join(lines, "\n")
}

func (b *Bridge) topicOverview(d *state.Data, s *scheduler) string {
	text := projectOverviewText(d, s)
	for _, name := range s.names {
		if why := waitReason(d, s, name, b.Config.Lanes.MaxConcurrent); why != "" {
			text += "\n" + why
		}
	}
	return text + b.versionLine()
}

func (b *Bridge) versionLine() string {
	if strings.TrimSpace(b.Version) == "" {
		return ""
	}
	return "\ncake-bot: " + b.Version
}

func statusLaneLine(name string, lane *state.Lane, run *jobRun) string {
	line := name + ": " + laneStatus(lane)
	if lane != nil && len(lane.Pending) > 0 {
		line += ", next: " + statusPreview(lane.Pending[0].Label())
	}
	if run != nil {
		line += "\n  progress: " + liveProgress(run)
	}
	if lane != nil && lane.Failed != nil {
		line += "\n  failed: " + statusPreview(lane.Failed.Job.Label())
		if detail := statusPreview(sanitizeFailureNotice(lane.Failed.Error)); detail != "" {
			line += " (" + detail + ")"
		}
	}
	if lane != nil && lane.LastTurn != nil {
		if last := formatLastTurn(*lane.LastTurn); last != "" {
			line += "\n  last: " + last
		}
	}
	return line
}

func liveProgress(run *jobRun) string {
	elapsed := time.Duration(0)
	if !run.startedAt.IsZero() {
		elapsed = time.Since(run.startedAt)
	}
	text := "running for " + formatElapsed(elapsed)
	if run.lastTool != "" {
		text += ", last tool: " + run.lastTool
	}
	if run.compacting {
		text += ", compacting context"
		if run.compactionBefore > 0 {
			text += " (~" + formatTokens(run.compactionBefore) + " tokens before)"
		}
		if !run.compactionStart.IsZero() {
			text += " for " + formatElapsed(time.Since(run.compactionStart))
		}
	}
	return text
}

func formatElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Truncate(time.Second).String()
}

const statusPreviewRunes = 60

func statusPreview(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	runes := []rune(text)
	if len(runes) <= statusPreviewRunes {
		return text
	}
	return string(runes[:statusPreviewRunes-1]) + "…"
}

func laneStatus(lane *state.Lane) string {
	if lane == nil {
		return "unavailable"
	}
	parts := make([]string, 0, 2)
	if lane.Active != nil {
		parts = append(parts, "working")
	}
	if len(lane.Pending) > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting", len(lane.Pending)))
	}
	if len(parts) == 0 {
		return "ready"
	}
	return strings.Join(parts, ", ")
}

func (b *Bridge) environmentHint(err error) string {
	if b.EnvPath == "" || err == nil {
		return ""
	}
	message := err.Error()
	if !strings.Contains(message, "Environment variable '") || !strings.Contains(message, "is not set") {
		return ""
	}
	return fmt.Sprintf("Add the missing variable to %s, then restart cake-bot or its service.", b.EnvPath)
}

func (b *Bridge) cancelLane(d *state.Data, s *scheduler, name string) bool {
	active := false
	if run := s.running[name]; run != nil {
		run.canceling = true
		run.cancel()
		active = true
	}
	lane := d.Lanes[name]
	if lane != nil {
		lane.Pending = nil
		lane.Failed = nil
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
