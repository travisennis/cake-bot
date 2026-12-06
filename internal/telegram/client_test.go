package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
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
	c.logger = log.New(io.Discard, "", 0)
	c.minInterval = 0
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
		if r.URL.Path != "/botsecret-token/getUpdates" || p.Offset != 42 || p.Timeout != 30 || len(p.AllowedUpdates) != 3 || p.AllowedUpdates[0] != "message" || p.AllowedUpdates[1] != "edited_message" || p.AllowedUpdates[2] != "callback_query" {
			t.Errorf("request: %s %+v", r.URL.Path, p)
		}
		fmt.Fprint(w, `{"ok":true,"result":[{"update_id":43,"message":{"message_id":2,"from":{"id":7},"chat":{"id":8,"type":"private"},"text":"hello"}}]}`)
	})
	u, err := c.GetUpdates(context.Background(), 42)
	if err != nil || len(u) != 1 || u[0].Message.From.ID != 7 || u[0].Message.Chat.Type != "private" {
		t.Fatalf("%+v %v", u, err)
	}
}

func TestGetUpdatesRoutingMetadata(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true,"result":[{"update_id":43,"message":{"message_id":2,"from":{"id":7},"chat":{"id":8,"type":"private"},"text":"hello","reply_to_message":{"message_id":9},"message_thread_id":12,"is_topic_message":true,"unknown":"ignored"},"edited_message":{"message_id":3}}]}`)
	})
	u, err := c.GetUpdates(context.Background(), 0)
	if err != nil || len(u) != 1 || u[0].Message == nil || u[0].Message.ReplyToMessage == nil {
		t.Fatalf("%+v %v", u, err)
	}
	if u[0].Message.ReplyToMessage.MessageID != 9 || u[0].Message.MessageThreadID != 12 || !u[0].Message.IsTopicMessage || u[0].EditedMessage == nil || u[0].EditedMessage.MessageID != 3 {
		t.Fatalf("%+v", u[0])
	}
}

func TestGetUpdatesCallbackQuery(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true,"result":[{"update_id":44,"callback_query":{"id":"cb-1","from":{"id":7},"message":{"message_id":9,"chat":{"id":7,"type":"private"}},"data":"project:b"}}]}`)
	})
	u, err := c.GetUpdates(context.Background(), 0)
	if err != nil || len(u) != 1 || u[0].CallbackQuery == nil {
		t.Fatalf("%+v %v", u, err)
	}
	cq := u[0].CallbackQuery
	if cq.ID != "cb-1" || cq.From == nil || cq.From.ID != 7 || cq.Message == nil || cq.Message.MessageID != 9 || cq.Data != "project:b" {
		t.Fatalf("callback query = %+v", cq)
	}
}

func TestMessageDecodesAttachments(t *testing.T) {
	var u Update
	if err := json.Unmarshal([]byte(`{"update_id":1,"message":{"message_id":2,"chat":{"id":3,"type":"private"},"caption":"look","document":{"file_id":"doc","file_name":"report.pdf","file_size":12},"photo":[{"file_id":"small","width":10,"height":10,"file_size":3},{"file_id":"large","width":100,"height":80,"file_size":9}],"voice":{"file_id":"voice"}}}`), &u); err != nil {
		t.Fatal(err)
	}
	m := u.Message
	if m.Caption != "look" || m.Document == nil || m.Document.FileID != "doc" || m.Document.FileName != "report.pdf" || m.Document.FileSize != 12 || len(m.Photo) != 2 || m.Photo[1].FileID != "large" || m.Voice == nil {
		t.Fatalf("message = %+v", m)
	}
}

func TestGetFileAndDownloadFile(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/botsecret-token/getFile":
			var p map[string]string
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
				t.Error(err)
			}
			if p["file_id"] != "file-1" {
				t.Errorf("file_id = %q", p["file_id"])
			}
			fmt.Fprint(w, `{"ok":true,"result":{"file_id":"file-1","file_size":5,"file_path":"documents/report.pdf"}}`)
		case "/file/botsecret-token/documents/report.pdf":
			fmt.Fprint(w, "hello")
		default:
			t.Errorf("path = %s", r.URL.Path)
		}
	})
	file, err := c.GetFile(context.Background(), "file-1")
	if err != nil || file.FilePath != "documents/report.pdf" || file.FileSize != 5 {
		t.Fatalf("file=%+v err=%v", file, err)
	}
	var out bytes.Buffer
	if err := c.DownloadFile(context.Background(), file.FilePath, &out, 10); err != nil || out.String() != "hello" {
		t.Fatalf("download=%q err=%v", out.String(), err)
	}
}

func TestDownloadFileEnforcesLimitWithoutLeakingToken(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		_, _ = w.Write([]byte("0123456789"))
	})
	var out bytes.Buffer
	err := c.DownloadFile(context.Background(), "documents/report.pdf", &out, 4)
	if !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "secret-token") || strings.Contains(err.Error(), "http") {
		t.Fatalf("error leaked the download URL: %v", err)
	}
	if out.Len() > 5 {
		t.Fatalf("wrote %d bytes past the limit", out.Len())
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

func TestSetMyCommands(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Commands []BotCommand `json:"commands"`
			Scope    struct {
				Type   string `json:"type"`
				ChatID int64  `json:"chat_id"`
			} `json:"scope"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/botsecret-token/setMyCommands" {
			t.Errorf("path: %s", r.URL.Path)
		}
		if p.Scope.Type != "chat" || p.Scope.ChatID != 123 {
			t.Errorf("scope: %+v", p.Scope)
		}
		if len(p.Commands) != 2 || p.Commands[0].Command != "project" || p.Commands[0].Description != "Switch project" || p.Commands[1].Command != "help" {
			t.Errorf("commands: %+v", p.Commands)
		}
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	})
	if err := c.SetMyCommands(context.Background(), 123, []BotCommand{{Command: "project", Description: "Switch project"}, {Command: "help", Description: "Show help"}}); err != nil {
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
		if _, ok := p["reply_parameters"]; ok {
			t.Error("reply parameters set without a source")
		}
		if p["chat_id"] != float64(9) || p["link_preview_options"].(map[string]any)["is_disabled"] != true {
			t.Errorf("payload: %v", p)
		}
		chunk := p["text"].(string)
		if len(utf16.Encode([]rune(chunk))) > 4096 {
			t.Error("oversize")
		}
		got = append(got, chunk)
		fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d}}`, len(got))
	})
	want := strings.Repeat("😀", 2047) + "abc" + strings.Repeat("x", 4096)
	sent, err := c.SendMessage(context.Background(), 9, want, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || strings.Join(got, "") != want {
		t.Fatalf("chunks %d", len(got))
	}
	if len(sent) != 3 || sent[0].MessageID != 1 || sent[2].MessageID != 3 {
		t.Fatalf("sent = %+v", sent)
	}
}

func TestSendToThreadHTMLParseFallback(t *testing.T) {
	var payloads []map[string]any
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		payloads = append(payloads, p)
		if len(payloads) == 1 {
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities: Unsupported start tag"}`)
			return
		}
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":7}}`)
	})
	sent, err := c.SendToThread(context.Background(), 9, "<b>hello</b>", 0, 0, nil, "HTML")
	if err != nil || len(sent) != 1 || sent[0].MessageID != 7 {
		t.Fatalf("sent=%+v err=%v", sent, err)
	}
	if len(payloads) != 2 {
		t.Fatalf("calls = %d, want 2", len(payloads))
	}
	if payloads[0]["parse_mode"] != "HTML" || payloads[0]["text"] != "<b>hello</b>" {
		t.Fatalf("first payload = %+v", payloads[0])
	}
	if _, ok := payloads[1]["parse_mode"]; ok || payloads[1]["text"] != "hello" {
		t.Fatalf("fallback payload = %+v", payloads[1])
	}
}

func TestEditHTMLParseFallback(t *testing.T) {
	var payloads []map[string]any
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		payloads = append(payloads, p)
		if len(payloads) == 1 {
			fmt.Fprint(w, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities: Unexpected end tag"}`)
			return
		}
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	})
	if err := c.Edit(context.Background(), 9, 4, "<b>hello", nil, "HTML"); err != nil {
		t.Fatal(err)
	}
	if len(payloads) != 2 {
		t.Fatalf("calls = %d, want 2", len(payloads))
	}
	if payloads[0]["parse_mode"] != "HTML" {
		t.Fatalf("first payload = %+v", payloads[0])
	}
	if _, ok := payloads[1]["parse_mode"]; ok || payloads[1]["text"] != "hello" {
		t.Fatalf("fallback payload = %+v", payloads[1])
	}
}

func TestSendChatAction(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			ChatID   int64  `json:"chat_id"`
			Action   string `json:"action"`
			ThreadID int64  `json:"message_thread_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/botsecret-token/sendChatAction" || p.ChatID != 9 || p.ThreadID != 42 || p.Action != "typing" {
			t.Errorf("request: %s %+v", r.URL.Path, p)
		}
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	})
	if err := c.SendChatAction(context.Background(), 9, 42, "typing"); err != nil {
		t.Fatal(err)
	}
}

func TestSendMessageWithKeyboard(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			ChatID      int64 `json:"chat_id"`
			ReplyMarkup struct {
				InlineKeyboard [][]struct {
					Text         string `json:"text"`
					CallbackData string `json:"callback_data"`
				} `json:"inline_keyboard"`
			} `json:"reply_markup"`
			ReplyParameters struct {
				MessageID int64 `json:"message_id"`
			} `json:"reply_parameters"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/botsecret-token/sendMessage" || p.ChatID != 9 || p.ReplyParameters.MessageID != 42 {
			t.Errorf("request: %s %+v", r.URL.Path, p)
		}
		if len(p.ReplyMarkup.InlineKeyboard) != 2 || len(p.ReplyMarkup.InlineKeyboard[0]) != 1 || p.ReplyMarkup.InlineKeyboard[0][0].Text != "a" || p.ReplyMarkup.InlineKeyboard[0][0].CallbackData != "project:a" || p.ReplyMarkup.InlineKeyboard[1][0].Text != "b" {
			t.Errorf("reply markup: %+v", p.ReplyMarkup)
		}
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":55}}`)
	})
	sent, err := c.SendMessageWithKeyboard(context.Background(), 9, "choose", 42, [][]InlineKeyboardButton{
		{{Text: "a", CallbackData: "project:a"}},
		{{Text: "b", CallbackData: "project:b"}},
	})
	if err != nil || len(sent) != 1 || sent[0].MessageID != 55 {
		t.Fatalf("sent=%+v err=%v", sent, err)
	}
}

func TestAnswerCallbackQuery(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			CallbackQueryID string `json:"callback_query_id"`
			Text            string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/botsecret-token/answerCallbackQuery" || p.CallbackQueryID != "cb-1" || p.Text != "Switched to a." {
			t.Errorf("request: %s %+v", r.URL.Path, p)
		}
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	})
	if err := c.AnswerCallbackQuery(context.Background(), "cb-1", "Switched to a."); err != nil {
		t.Fatal(err)
	}
}

func TestSendMessageReplyParameters(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			ReplyParameters struct {
				MessageID                int64 `json:"message_id"`
				AllowSendingWithoutReply bool  `json:"allow_sending_without_reply"`
			} `json:"reply_parameters"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Error(err)
		}
		if p.ReplyParameters.MessageID != 42 || !p.ReplyParameters.AllowSendingWithoutReply {
			t.Errorf("reply_parameters = %+v", p.ReplyParameters)
		}
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":55}}`)
	})
	sent, err := c.SendMessage(context.Background(), 9, "answer", 42)
	if err != nil || len(sent) != 1 || sent[0].MessageID != 55 {
		t.Fatalf("sent=%+v err=%v", sent, err)
	}
}

func TestSendRejectsMissingMessageID(t *testing.T) {
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"ok":true,"result":{}}`)
	})
	if _, err := c.SendMessage(context.Background(), 1, "hi", 0); err == nil {
		t.Fatal("accepted sendMessage response without an id")
	}
}

func TestAPIErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		code       int
		retryAfter int
	}{
		{401, 0},
		{409, 0},
		{429, 17},
		{500, 0},
	} {
		t.Run(fmt.Sprintf("%d", tc.code), func(t *testing.T) {
			c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				fmt.Fprintf(w, `{"ok":false,"error_code":%d,"description":"secret-token","parameters":{"retry_after":%d}}`, tc.code, tc.retryAfter)
			})
			_, err := c.GetUpdates(context.Background(), 0)
			if err == nil || strings.Contains(err.Error(), "secret-token") {
				t.Fatal(err)
			}
			if got := ErrorCode(err); got != tc.code {
				t.Fatalf("code = %d, want %d", got, tc.code)
			}
			if got := RetryAfter(err); got != tc.retryAfter {
				t.Fatalf("retry after = %d, want %d", got, tc.retryAfter)
			}
		})
	}
}

func TestPacePerChat(t *testing.T) {
	c := New("secret-token")
	c.minInterval = 40 * time.Millisecond
	ctx := context.Background()
	if err := c.pace(ctx, 1); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := c.pace(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 30*time.Millisecond {
		t.Fatalf("same-chat pacing waited only %s", elapsed)
	}
	if err := c.pace(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if c.nextSend[2].IsZero() {
		t.Fatal("different chat did not receive its own pacing slot")
	}
}

func TestPaceHonorsContext(t *testing.T) {
	c := New("secret-token")
	c.minInterval = time.Second
	if err := c.pace(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := c.pace(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("pace error = %v", err)
	}
}

func TestRateLimitAppliesToEditReactPin(t *testing.T) {
	calls := map[string]int{}
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/botsecret-token/")
		calls[method]++
		if calls[method] == 1 {
			w.WriteHeader(429)
			fmt.Fprint(w, `{"ok":false,"error_code":429,"parameters":{"retry_after":0}}`)
			return
		}
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	})
	ctx := context.Background()
	if err := c.Edit(ctx, 9, 4, "hello", nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.React(ctx, 9, 4); err != nil {
		t.Fatal(err)
	}
	if err := c.Pin(ctx, 9, 4); err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"editMessageText", "setMessageReaction", "pinChatMessage"} {
		if calls[method] != 2 {
			t.Fatalf("%s calls = %d, want 2", method, calls[method])
		}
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
	if _, err := c.SendMessage(ctx, 1, "hi", 0); !errors.Is(err, context.DeadlineExceeded) || calls != 1 {
		t.Fatalf("%v calls=%d", err, calls)
	}
	if _, err := c.SendMessage(context.Background(), 1, "hi", 0); err == nil || calls != 4 {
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
	_, err := c.SendMessage(context.Background(), 1, "hi", 0)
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

func TestProjectTopicAndFeedbackRequests(t *testing.T) {
	var methods []string
	c := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		method := strings.TrimPrefix(r.URL.Path, "/botsecret-token/")
		methods = append(methods, method)
		var body struct {
			Chat     int64                          `json:"chat_id"`
			Thread   int64                          `json:"message_thread_id"`
			Message  int64                          `json:"message_id"`
			Name     string                         `json:"name"`
			Markup   InlineKeyboardMarkup           `json:"reply_markup"`
			Reaction []struct{ Type, Emoji string } `json:"reaction"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Chat != 3 {
			t.Errorf("chat %+v", body)
		}
		result := "true"
		switch method {
		case "createForumTopic":
			if body.Name != "cake" {
				t.Error(body.Name)
			}
			result = `{"message_thread_id":77}`
		case "sendMessage":
			if body.Thread != 77 || body.Markup.InlineKeyboard[0][0].URL != "https://t.me/fixture_bot/77" {
				t.Error(body)
			}
			result = `{"message_id":12}`
		case "editMessageText":
			if body.Message != 12 || body.Markup.InlineKeyboard[0][0].CallbackData != "picker" {
				t.Error(body)
			}
		case "pinChatMessage":
			if body.Message != 12 {
				t.Error(body)
			}
		case "setMessageReaction":
			if body.Message != 9 || len(body.Reaction) != 1 || body.Reaction[0].Emoji != "👍" || body.Reaction[0].Type != "emoji" {
				t.Error(body)
			}
		default:
			t.Errorf("unexpected API method %s", method)
		}
		fmt.Fprintf(w, `{"ok":true,"result":%s}`, result)
	})
	ctx := context.Background()
	id, err := c.CreateTopic(ctx, 3, "cake")
	if err != nil || id != 77 {
		t.Fatal(id, err)
	}
	sent, err := c.SendToThread(ctx, 3, "open", 0, id, [][]InlineKeyboardButton{{{Text: "cake", URL: "https://t.me/fixture_bot/77"}}}, "")
	if err != nil || len(sent) != 1 || sent[0].MessageID != 12 {
		t.Fatal(sent, err)
	}
	if err := c.Edit(ctx, 3, 12, "Current project", [][]InlineKeyboardButton{{{Text: "Switch", CallbackData: "picker"}}}, ""); err != nil {
		t.Fatal(err)
	}
	if err := c.Pin(ctx, 3, 12); err != nil {
		t.Fatal(err)
	}
	if err := c.React(ctx, 3, 9); err != nil {
		t.Fatal(err)
	}
	if strings.Join(methods, ",") != "createForumTopic,sendMessage,editMessageText,pinChatMessage,setMessageReaction" {
		t.Fatal(methods)
	}
}
