// Package telegram provides the small Bot API surface used by the bridge.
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
	"net/url"
	"strings"
	"sync"
	"time"
)

type User struct {
	ID int64 `json:"id"`
}
type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}
type Message struct {
	TopicCreated    *struct{}   `json:"forum_topic_created,omitempty"`
	MessageID       int64       `json:"message_id"`
	From            *User       `json:"from"`
	Chat            Chat        `json:"chat"`
	Text            string      `json:"text"`
	Caption         string      `json:"caption,omitempty"`
	Document        *Document   `json:"document,omitempty"`
	Photo           []PhotoSize `json:"photo,omitempty"`
	Audio           *Media      `json:"audio,omitempty"`
	Voice           *Media      `json:"voice,omitempty"`
	Video           *Media      `json:"video,omitempty"`
	VideoNote       *Media      `json:"video_note,omitempty"`
	Sticker         *Media      `json:"sticker,omitempty"`
	Animation       *Media      `json:"animation,omitempty"`
	ReplyToMessage  *Message    `json:"reply_to_message,omitempty"`
	MessageThreadID int64       `json:"message_thread_id,omitempty"`
	IsTopicMessage  bool        `json:"is_topic_message,omitempty"`
}

// Document is one Telegram document attachment.
type Document struct {
	FileID   string `json:"file_id"`
	FileName string `json:"file_name,omitempty"`
	MimeType string `json:"mime_type,omitempty"`
	FileSize int64  `json:"file_size,omitempty"`
}

// PhotoSize is one rendition in a Telegram photo attachment.
type PhotoSize struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id,omitempty"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	FileSize     int64  `json:"file_size,omitempty"`
}

// Media is the shared subset used to recognize unsupported attachment types.
type Media struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size,omitempty"`
}

// File is a getFile response. FilePath is remote and must not be logged with
// the bot token.
type File struct {
	FileID   string `json:"file_id"`
	FileSize int64  `json:"file_size,omitempty"`
	FilePath string `json:"file_path"`
}
type CallbackQuery struct {
	ID      string   `json:"id"`
	From    *User    `json:"from"`
	Message *Message `json:"message,omitempty"`
	Data    string   `json:"data"`
}
type InlineKeyboardButton struct {
	URL          string `json:"url,omitempty"`
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
}
type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineKeyboardButton `json:"inline_keyboard"`
}
type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	EditedMessage *Message       `json:"edited_message,omitempty"`
	CallbackQuery *CallbackQuery `json:"callback_query,omitempty"`
}

// BotInfo is the subset of getMe used by the bridge and -check-bot.
type BotInfo struct {
	ID                        int64  `json:"id"`
	Username                  string `json:"username"`
	HasTopicsEnabled          bool   `json:"has_topics_enabled"`
	AllowsUsersToCreateTopics bool   `json:"allows_users_to_create_topics"`
}

// BotCommand is one entry in Telegram's command menu. Command omits the
// leading slash and must be lowercase; Telegram validates both fields.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

type botCommandScopeChat struct {
	Type   string `json:"type"`
	ChatID int64  `json:"chat_id"`
}

type Client struct {
	token       string
	baseURL     string
	http        *http.Client
	logger      *log.Logger
	minInterval time.Duration
	limiterMu   sync.Mutex
	nextSend    map[int64]time.Time
}

const defaultSendInterval = 50 * time.Millisecond

func New(token string) *Client {
	return &Client{
		token:       token,
		baseURL:     "https://api.telegram.org",
		http:        &http.Client{Timeout: 45 * time.Second},
		logger:      log.Default(),
		minInterval: defaultSendInterval,
		nextSend:    make(map[int64]time.Time),
	}
}

type response struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

type replyParameters struct {
	MessageID                int64 `json:"message_id"`
	AllowSendingWithoutReply bool  `json:"allow_sending_without_reply"`
}

// apiError deliberately omits Telegram's arbitrary description and request URL.
type apiError struct {
	code, retryAfter                      int
	missingThread, missingEdit, unchanged bool
	parse                                 bool
}

func (e *apiError) Error() string { return fmt.Sprintf("Telegram API error (%d)", e.code) }

func (c *Client) call(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, errors.New("encode Telegram request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/bot"+c.token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("create Telegram request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("Telegram HTTP request failed")
	}
	defer resp.Body.Close()
	var envelope response
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&envelope); err != nil {
		return nil, errors.New("invalid Telegram response")
	}
	if !envelope.OK || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := envelope.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return nil, &apiError{
			code:          code,
			retryAfter:    envelope.Parameters.RetryAfter,
			missingThread: strings.Contains(envelope.Description, "message thread not found") || strings.Contains(envelope.Description, "TOPIC_DELETED"),
			missingEdit:   strings.Contains(envelope.Description, "message to edit not found"),
			unchanged:     strings.Contains(envelope.Description, "message is not modified"),
			parse:         strings.Contains(envelope.Description, "can't parse entities") || strings.Contains(envelope.Description, "unsupported start tag") || strings.Contains(envelope.Description, "unexpected end tag") || strings.Contains(envelope.Description, "can't find end tag"),
		}
	}
	return envelope.Result, nil
}

// ErrorCode returns Telegram's API error code, or zero for other errors.
func ErrorCode(err error) int {
	var api *apiError
	if errors.As(err, &api) {
		return api.code
	}
	return 0
}

// RetryAfter returns Telegram's retry_after seconds, or zero when absent.
func RetryAfter(err error) int {
	var api *apiError
	if errors.As(err, &api) {
		return api.retryAfter
	}
	return 0
}

// NewAPIError constructs a sanitized Telegram API error for adapters and tests.
func NewAPIError(code, retryAfter int) error {
	return &apiError{code: code, retryAfter: retryAfter}
}

func (c *Client) callRetry(ctx context.Context, method string, payload any) (json.RawMessage, error) {
	for attempt := 0; ; attempt++ {
		result, err := c.call(ctx, method, payload)
		if err == nil {
			return result, nil
		}
		var api *apiError
		if !errors.As(err, &api) || api.code != 429 || attempt >= 2 {
			return nil, err
		}
		delay := time.Duration(api.retryAfter) * time.Second
		if delay <= 0 {
			delay = time.Second
		}
		if delay > 5*time.Minute {
			delay = 5 * time.Minute
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *Client) pace(ctx context.Context, chatID int64) error {
	if c.minInterval <= 0 {
		return nil
	}
	now := time.Now()
	c.limiterMu.Lock()
	if c.nextSend == nil {
		c.nextSend = make(map[int64]time.Time)
	}
	next := c.nextSend[chatID]
	if next.Before(now) {
		next = now
	}
	c.nextSend[chatID] = next.Add(c.minInterval)
	c.limiterMu.Unlock()
	if delay := next.Sub(now); delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

func (c *Client) GetUpdates(ctx context.Context, offset int64) ([]Update, error) {
	result, err := c.call(ctx, "getUpdates", struct {
		Offset         int64    `json:"offset"`
		Timeout        int      `json:"timeout"`
		AllowedUpdates []string `json:"allowed_updates"`
	}{offset, 30, []string{"message", "edited_message", "callback_query"}})
	if err != nil {
		return nil, err
	}
	var updates []Update
	if err := json.Unmarshal(result, &updates); err != nil {
		return nil, errors.New("invalid Telegram updates")
	}
	return updates, nil
}

// GetMe returns the bot identity and the topic capabilities used by the bridge.
func (c *Client) GetMe(ctx context.Context) (BotInfo, error) {
	result, err := c.call(ctx, "getMe", struct{}{})
	if err != nil {
		return BotInfo{}, err
	}
	var info BotInfo
	if err := json.Unmarshal(result, &info); err != nil {
		return BotInfo{}, errors.New("invalid Telegram getMe response")
	}
	return info, nil
}

// ErrFileTooLarge reports a download that exceeds the caller's byte limit.
var ErrFileTooLarge = errors.New("Telegram file exceeds the size limit")

// GetFile resolves a Telegram file id to its remote path and size.
func (c *Client) GetFile(ctx context.Context, fileID string) (File, error) {
	if fileID == "" {
		return File{}, errors.New("empty Telegram file id")
	}
	result, err := c.call(ctx, "getFile", map[string]any{"file_id": fileID})
	if err != nil {
		return File{}, err
	}
	var file File
	if err := json.Unmarshal(result, &file); err != nil || file.FilePath == "" {
		return File{}, errors.New("invalid Telegram getFile response")
	}
	return file, nil
}

// DownloadFile streams one Telegram file into w without exceeding limit. The
// token-bearing download URL is never returned in an error or written to a log.
func (c *Client) DownloadFile(ctx context.Context, filePath string, w io.Writer, limit int64) error {
	if filePath == "" || w == nil {
		return errors.New("invalid Telegram file download")
	}
	if limit <= 0 {
		limit = 10 << 20
	}
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return errors.New("invalid Telegram base URL")
	}
	remote := url.URL{
		Scheme: base.Scheme,
		Host:   base.Host,
		Path:   strings.TrimSuffix(base.Path, "/") + "/file/bot" + c.token + "/" + strings.TrimPrefix(filePath, "/"),
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, remote.String(), nil)
	if err != nil {
		return errors.New("create Telegram file request")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Telegram file download failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Telegram file download failed (%d)", resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return ErrFileTooLarge
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return errors.New("Telegram file download failed")
	}
	if n > limit {
		return ErrFileTooLarge
	}
	return nil
}

// SetMyCommands replaces the command menu visible in one private chat. The
// menu is scoped to chatID so only the bridge owner sees it.
func (c *Client) SetMyCommands(ctx context.Context, chatID int64, commands []BotCommand) error {
	if chatID <= 0 {
		return errors.New("invalid Telegram chat id")
	}
	_, err := c.call(ctx, "setMyCommands", struct {
		Commands []BotCommand        `json:"commands"`
		Scope    botCommandScopeChat `json:"scope"`
	}{commands, botCommandScopeChat{Type: "chat", ChatID: chatID}})
	return err
}

// SendChatAction reports activity without sending a message. A positive
// threadID targets one forum topic.
func (c *Client) SendChatAction(ctx context.Context, chatID, threadID int64, action string) error {
	if chatID <= 0 {
		return errors.New("invalid Telegram chat id")
	}
	_, err := c.call(ctx, "sendChatAction", struct {
		ChatID   int64  `json:"chat_id"`
		Action   string `json:"action"`
		ThreadID int64  `json:"message_thread_id,omitempty"`
	}{chatID, action, threadID})
	return err
}

// SendMessage sends text in Telegram-sized chunks and returns the delivered
// messages. replyToMessageID, when positive, threads the first and subsequent
// chunks to that message.
func (c *Client) SendMessage(ctx context.Context, chatID int64, text string, replyToMessageID int64) ([]Message, error) {
	return c.sendMessage(ctx, chatID, text, replyToMessageID, 0, nil, "")
}

// SendMessageWithKeyboard is SendMessage with one inline keyboard attached to
// the first chunk.
func (c *Client) SendMessageWithKeyboard(ctx context.Context, chatID int64, text string, replyToMessageID int64, keyboard [][]InlineKeyboardButton) ([]Message, error) {
	if len(keyboard) == 0 {
		return c.SendMessage(ctx, chatID, text, replyToMessageID)
	}
	return c.SendToThread(ctx, chatID, text, replyToMessageID, 0, keyboard, "")
}

func (c *Client) SendToThread(ctx context.Context, chatID int64, text string, replyID, threadID int64, keyboard [][]InlineKeyboardButton, parseMode string) ([]Message, error) {
	var markup *InlineKeyboardMarkup
	if len(keyboard) > 0 {
		markup = &InlineKeyboardMarkup{InlineKeyboard: keyboard}
	}
	return c.sendMessage(ctx, chatID, text, replyID, threadID, markup, parseMode)
}

func (c *Client) sendMessage(ctx context.Context, chatID int64, text string, replyToMessageID, threadID int64, markup *InlineKeyboardMarkup, parseMode string) ([]Message, error) {
	var chunks []string
	if parseMode == "HTML" {
		chunks = SplitHTML(text)
	} else {
		chunks = Split(text)
	}
	var sent []Message
	for i, chunk := range chunks {
		if err := c.pace(ctx, chatID); err != nil {
			return sent, err
		}
		var reply *replyParameters
		if replyToMessageID > 0 {
			reply = &replyParameters{MessageID: replyToMessageID, AllowSendingWithoutReply: true}
		}
		var chunkMarkup *InlineKeyboardMarkup
		if i == 0 {
			chunkMarkup = markup
		}
		payload := struct {
			ChatID             int64  `json:"chat_id"`
			Text               string `json:"text"`
			ParseMode          string `json:"parse_mode,omitempty"`
			LinkPreviewOptions struct {
				IsDisabled bool `json:"is_disabled"`
			} `json:"link_preview_options"`
			ThreadID        int64                 `json:"message_thread_id,omitempty"`
			ReplyParameters *replyParameters      `json:"reply_parameters,omitempty"`
			ReplyMarkup     *InlineKeyboardMarkup `json:"reply_markup,omitempty"`
		}{chatID, chunk, parseMode, struct {
			IsDisabled bool `json:"is_disabled"`
		}{true}, threadID, reply, chunkMarkup}
		result, err := c.callRetry(ctx, "sendMessage", payload)
		if err != nil && parseMode == "HTML" && ParseError(err) {
			c.logger.Printf("Telegram rejected HTML formatting; resending chunk as plain text")
			payload.Text = StripHTML(chunk)
			payload.ParseMode = ""
			result, err = c.callRetry(ctx, "sendMessage", payload)
		}
		if err != nil {
			return sent, err
		}
		var message Message
		if err := json.Unmarshal(result, &message); err != nil || message.MessageID <= 0 {
			return sent, errors.New("invalid Telegram message response")
		}
		sent = append(sent, message)
	}
	return sent, nil
}

// AnswerCallbackQuery stops the client-side loading state for a callback.
func (c *Client) AnswerCallbackQuery(ctx context.Context, callbackQueryID, text string) error {
	if callbackQueryID == "" {
		return errors.New("empty callback query id")
	}
	_, err := c.call(ctx, "answerCallbackQuery", struct {
		CallbackQueryID string `json:"callback_query_id"`
		Text            string `json:"text,omitempty"`
	}{callbackQueryID, text})
	return err
}

// Split divides text at Telegram's 4096 UTF-16 unit limit without breaking runes.
// Supplementary runes need two units. Empty input produces no chunks.
func Split(text string) []string {
	var result []string
	var b strings.Builder
	units := 0
	for _, r := range text {
		n := 1
		if r > 0xffff {
			n = 2
		}
		if units+n > 4096 {
			result = append(result, b.String())
			b.Reset()
			units = 0
		}
		b.WriteRune(r)
		units += n
	}
	if b.Len() > 0 {
		result = append(result, b.String())
	}
	return result
}

func (c *Client) CreateTopic(ctx context.Context, chat int64, name string) (int64, error) {
	result, err := c.call(ctx, "createForumTopic", map[string]any{"chat_id": chat, "name": name})
	if err != nil {
		return 0, err
	}
	var topic struct {
		ID int64 `json:"message_thread_id"`
	}
	if json.Unmarshal(result, &topic) != nil || topic.ID <= 0 {
		return 0, errors.New("invalid Telegram topic response")
	}
	return topic.ID, nil
}

func (c *Client) React(ctx context.Context, chat, message int64) error {
	if err := c.pace(ctx, chat); err != nil {
		return err
	}
	_, err := c.callRetry(ctx, "setMessageReaction", map[string]any{"chat_id": chat, "message_id": message, "reaction": []map[string]string{{"type": "emoji", "emoji": "👍"}}})
	return err
}

func (c *Client) Edit(ctx context.Context, chat, message int64, text string, keyboard [][]InlineKeyboardButton, parseMode string) error {
	if err := c.pace(ctx, chat); err != nil {
		return err
	}
	payload := map[string]any{"chat_id": chat, "message_id": message, "text": text, "reply_markup": InlineKeyboardMarkup{InlineKeyboard: keyboard}}
	if parseMode != "" {
		payload["parse_mode"] = parseMode
	}
	err := c.callEdit(ctx, payload)
	if err != nil && parseMode == "HTML" && ParseError(err) {
		c.logger.Printf("Telegram rejected HTML formatting; resending edit as plain text")
		if err := c.pace(ctx, chat); err != nil {
			return err
		}
		payload["text"] = StripHTML(text)
		delete(payload, "parse_mode")
		err = c.callEdit(ctx, payload)
	}
	return err
}

func (c *Client) callEdit(ctx context.Context, payload map[string]any) error {
	_, err := c.callRetry(ctx, "editMessageText", payload)
	var api *apiError
	if errors.As(err, &api) && api.unchanged {
		return nil
	}
	return err
}

func (c *Client) Pin(ctx context.Context, chat, message int64) error {
	if err := c.pace(ctx, chat); err != nil {
		return err
	}
	_, err := c.callRetry(ctx, "pinChatMessage", map[string]any{"chat_id": chat, "message_id": message, "disable_notification": true})
	return err
}

// ParseError reports a Telegram HTML parse failure that can be retried as
// plain text.
func ParseError(err error) bool {
	var api *apiError
	return errors.As(err, &api) && api.parse
}

// MissingEdit reports a deleted feedback message that can be replaced.
func MissingEdit(err error) bool {
	var api *apiError
	return errors.As(err, &api) && api.missingEdit
}

func ThreadMissing(err error) bool {
	var api *apiError
	return errors.As(err, &api) && api.missingThread
}
