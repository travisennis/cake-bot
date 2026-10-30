package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func fixture(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	c := New("secret-token")
	c.baseURL = s.URL
	c.http = s.Client()
	return c
}

func TestGetUpdates(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Offset         int64
			Timeout        int
			AllowedUpdates []string `json:"allowed_updates"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/botsecret-token/getUpdates" || p.Offset != 42 || p.Timeout != 30 || len(p.AllowedUpdates) != 1 {
			t.Errorf("request: %s %+v", r.URL.Path, p)
		}
		fmt.Fprint(w, `{"ok":true,"result":[{"update_id":43,"message":{"message_id":2,"from":{"id":7},"chat":{"id":8,"type":"private"},"text":"hello"}}]}`)
	})
	u, err := c.GetUpdates(context.Background(), 42)
	if err != nil || len(u) != 1 || u[0].Message.From.ID != 7 || u[0].Message.Chat.Type != "private" {
		t.Fatalf("%+v %v", u, err)
	}
}

func TestGetMe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		topics bool
		allows bool
	}{
		{"enabled", true, true},
		{"disabled", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/botsecret-token/getMe" {
					t.Errorf("request: %s %s", r.Method, r.URL.Path)
				}
				fmt.Fprintf(w, `{"ok":true,"result":{"id":7,"username":"cake_bot","has_topics_enabled":%t,"allows_users_to_create_topics":%t}}`, tc.topics, tc.allows)
			})
			info, err := c.GetMe(context.Background())
			if err != nil || info.ID != 7 || info.Username != "cake_bot" || info.HasTopicsEnabled != tc.topics || info.AllowsUsersToCreateTopics != tc.allows {
				t.Fatalf("info=%+v err=%v", info, err)
			}
		})
	}
}

func TestGetMeRejectsInvalidResultWithoutToken(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true,"result":"secret-token"}`)
	})
	_, err := c.GetMe(context.Background())
	if err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Fatal(err)
	}
}

func TestGetMeHonorsContext(t *testing.T) {
	release := make(chan struct{})
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
	})
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.GetMe(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestSendChunksPlainText(t *testing.T) {
	var got []string
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		if _, ok := p["parse_mode"]; ok {
			t.Error("parse mode set")
		}
		if p["chat_id"] != float64(9) || p["link_preview_options"].(map[string]any)["is_disabled"] != true {
			t.Errorf("payload: %v", p)
		}
		chunk := p["text"].(string)
		if len(utf16.Encode([]rune(chunk))) > 4096 {
			t.Error("oversize")
		}
		got = append(got, chunk)
		fmt.Fprint(w, `{"ok":true,"result":{}}`)
	})
	want := strings.Repeat("😀", 2047) + "abc" + strings.Repeat("x", 4096)
	if err := c.SendMessage(context.Background(), 9, want); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || strings.Join(got, "") != want {
		t.Fatalf("chunks %d", len(got))
	}
}

func TestRateLimitCancellationAndBound(t *testing.T) {
	calls := 0
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(429)
		fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := c.SendMessage(ctx, 1, "hi"); !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("%v calls=%d", err, calls)
	}
	if err := c.SendMessage(context.Background(), 1, "hi"); err == nil || calls != 4 {
		t.Fatalf("%v calls=%d", err, calls)
	}
}

type brokenTransport struct{ calls int }

func (b *brokenTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	b.calls++
	return nil, fmt.Errorf("failure %s", r.URL)
}
func TestTransportErrorSanitizedAndNeverRetried(t *testing.T) {
	c := New("secret-token")
	b := &brokenTransport{}
	c.http = &http.Client{Transport: b}
	err := c.SendMessage(context.Background(), 1, "hi")
	if err == nil || strings.Contains(err.Error(), "secret-token") || b.calls != 1 {
		t.Fatalf("%v calls=%d", err, b.calls)
	}
}

func TestAPIErrorsSanitized(t *testing.T) {
	for _, body := range []string{`{"ok":false,"error_code":400,"description":"secret-token"}`, `secret-token`} {
		c := fixture(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) })
		_, err := c.GetUpdates(context.Background(), 0)
		if err == nil || strings.Contains(err.Error(), "secret-token") {
			t.Fatal(err)
		}
	}
}
