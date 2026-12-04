package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

const (
	// ChoiceTTL bounds how long an unanswered destination picker remains valid.
	ChoiceTTL = 24 * time.Hour
	// ChoiceLimit bounds the number of pending destination pickers.
	ChoiceLimit = 100
	// FailedReplyLimit bounds the number of explicitly retryable replies.
	FailedReplyLimit = 200
	// FailedReplyByteLimit bounds their serialized size.
	FailedReplyByteLimit = 1 << 20
	// OutboxLimit bounds pending deliveries.
	OutboxLimit = 1000
	// OutboxByteLimit bounds the serialized size of pending deliveries.
	OutboxByteLimit = 4 << 20
)

// ErrOutboxFull reports that admitting a reply would exceed a durable outbox
// cap. The caller must not evict an existing pending reply to make room.
var ErrOutboxFull = errors.New("state outbox is full")

// Prune enforces the bounded collections that may discard terminal or stale
// work. It never touches lanes, active jobs, failed-task recovery state, or
// pending deliveries.
func (d *Data) Prune(now time.Time) {
	d.TrimChoices(now)
	d.TrimFailedReplies()
	d.TrimReplyIndex()
}

// TrimChoices expires old destination pickers and keeps the newest
// ChoiceLimit when the count exceeds the cap.
func (d *Data) TrimChoices(now time.Time) {
	if len(d.Choices) == 0 {
		return
	}
	type entry struct {
		token  string
		choice Choice
	}
	kept := make([]entry, 0, len(d.Choices))
	for token, choice := range d.Choices {
		if choice.CreatedAt <= 0 || now.Sub(time.Unix(choice.CreatedAt, 0)) > ChoiceTTL {
			delete(d.Choices, token)
			continue
		}
		kept = append(kept, entry{token: token, choice: choice})
	}
	if len(kept) <= ChoiceLimit {
		return
	}
	sort.Slice(kept, func(i, j int) bool {
		if kept[i].choice.CreatedAt != kept[j].choice.CreatedAt {
			return kept[i].choice.CreatedAt < kept[j].choice.CreatedAt
		}
		return kept[i].token < kept[j].token
	})
	for _, old := range kept[:len(kept)-ChoiceLimit] {
		delete(d.Choices, old.token)
	}
}

// TrimFailedReplies drops the oldest failed or uncertain replies until both
// caps hold.
func (d *Data) TrimFailedReplies() {
	if len(d.FailedReplies) == 0 {
		return
	}
	total := 0
	for _, reply := range d.FailedReplies {
		total += replyBytes(reply)
	}
	drop := 0
	for drop < len(d.FailedReplies) && (len(d.FailedReplies)-drop > FailedReplyLimit || total > FailedReplyByteLimit) {
		total -= replyBytes(d.FailedReplies[drop])
		drop++
	}
	if drop == 0 {
		return
	}
	d.FailedReplies = append([]Reply(nil), d.FailedReplies[drop:]...)
}

// EnqueueReply admits one reply without evicting pending work.
func (d *Data) EnqueueReply(reply Reply) error {
	return d.EnqueueReplies([]Reply{reply})
}

// EnqueueReplies atomically admits replies or returns ErrOutboxFull. It never
// drops an existing pending reply.
func (d *Data) EnqueueReplies(replies []Reply) error {
	if len(replies) == 0 {
		return nil
	}
	usedCount := len(d.Outbox)
	usedBytes := 0
	for _, reply := range d.Outbox {
		usedBytes += replyBytes(reply)
	}
	addBytes := 0
	for _, reply := range replies {
		addBytes += replyBytes(reply)
	}
	if usedCount+len(replies) > OutboxLimit || usedBytes+addBytes > OutboxByteLimit {
		return fmt.Errorf("%w: refusing reply batch of %d (%d bytes); outbox has %d/%d replies and %d/%d bytes; wait for delivery before adding more", ErrOutboxFull, len(replies), addBytes, usedCount, OutboxLimit, usedBytes, OutboxByteLimit)
	}
	d.Outbox = append(d.Outbox, replies...)
	return nil
}

// replyBytes measures the persisted form, including routing metadata and
// inline buttons.
func replyBytes(reply Reply) int {
	raw, err := json.Marshal(reply)
	if err != nil {
		return len(reply.Text)
	}
	return len(raw)
}
