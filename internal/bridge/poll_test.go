package bridge

import (
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/travisennis/cake-bot/internal/telegram"
)

func TestPollTreats401AsFatal(t *testing.T) {
	tg := &fakeTelegram{offsets: make(chan int64, 1), updatesErr: telegram.NewAPIError(401, 0)}
	b := &Bridge{Telegram: tg, Logger: log.New(io.Discard, "", 0)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fatal := make(chan error, 1)
	go b.poll(ctx, 0, make(chan batch), fatal)
	select {
	case err := <-fatal:
		if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "bot token") {
			t.Fatalf("fatal error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("poll did not report a 401 as fatal")
	}
}

func TestPollDelayClassification(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		attempt int
		min     time.Duration
		max     time.Duration
	}{
		{"rate limit retry_after", telegram.NewAPIError(429, 17), 4, 17 * time.Second, 17 * time.Second},
		{"rate limit fallback", telegram.NewAPIError(429, 0), 4, 2 * time.Second, 2 * time.Second},
		{"rate limit capped", telegram.NewAPIError(429, 9999), 4, 5 * time.Minute, 5 * time.Minute},
		{"polling conflict", telegram.NewAPIError(409, 0), 4, 30 * time.Second, 30 * time.Second},
		{"server error", telegram.NewAPIError(500, 0), 3, 4 * time.Second, 5 * time.Second},
		{"transport error", errors.New("connection reset"), 1, time.Second, 1250 * time.Millisecond},
		{"other client error", telegram.NewAPIError(400, 0), 4, 5 * time.Second, 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := pollDelay(tc.err, tc.attempt)
			if got < tc.min || got > tc.max {
				t.Fatalf("delay = %s, want [%s, %s]", got, tc.min, tc.max)
			}
		})
	}
}
