package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// tgAPI is the Bot API base URL; tests point it at a fake server.
var tgAPI = "https://api.telegram.org"

// TG is a minimal Telegram Bot API client: only the calls this bot uses.
// The token and proxy can be changed at runtime from the panel (Configure);
// in-flight calls with the old settings are cancelled.
type TG struct {
	mu     sync.RWMutex
	token  string
	hc     *http.Client
	ctx    context.Context
	cancel context.CancelFunc
	gen    int
}

// Configure swaps the token and proxy; an empty token turns the bot off.
func (t *TG) Configure(token, proxy string) error {
	hc, err := proxyClient(proxy, 70*time.Second)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.mu.Lock()
	if t.cancel != nil {
		t.cancel()
	}
	t.token, t.hc, t.ctx, t.cancel = token, hc, ctx, cancel
	t.gen++
	t.mu.Unlock()
	return nil
}

func (t *TG) conf() (string, *http.Client, context.Context) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.token, t.hc, t.ctx
}

// On reports whether a token is set.
func (t *TG) On() bool { tok, _, _ := t.conf(); return tok != "" }

// Gen changes on every Configure, so the poll loop knows to restart.
func (t *TG) Gen() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.gen
}

func (t *TG) newReq(method string, body io.Reader) (*http.Request, *http.Client, error) {
	tok, hc, ctx := t.conf()
	if tok == "" {
		return nil, nil, errors.New("telegram bot token is not set")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", tgAPI+"/bot"+tok+"/"+method, body)
	return req, hc, err
}

type TGUser struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

type TGChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type PhotoSize struct {
	FileID   string `json:"file_id"`
	FileSize int    `json:"file_size"`
}

type Document struct {
	FileID   string `json:"file_id"`
	MimeType string `json:"mime_type"`
}

type Message struct {
	MessageID int64       `json:"message_id"`
	From      *TGUser     `json:"from"`
	Chat      TGChat      `json:"chat"`
	Text      string      `json:"text"`
	Caption   string      `json:"caption"`
	Photo     []PhotoSize `json:"photo"`
	Document  *Document   `json:"document"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	From    TGUser   `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
}

type Btn struct {
	Text  string `json:"text"`
	Data  string `json:"callback_data,omitempty"`
	URL   string `json:"url,omitempty"`
	Style string `json:"style,omitempty"` // primary (blue) | success (green) | danger (red)
	Icon  string `json:"icon_custom_emoji_id,omitempty"`
}

type InlineKB struct {
	InlineKeyboard [][]Btn `json:"inline_keyboard"`
}

func ikb(rows ...[]Btn) *InlineKB { return &InlineKB{InlineKeyboard: rows} }
func cb(text, data string) Btn    { return Btn{Text: text, Data: data} }
func cbs(text, data, style string) Btn {
	return Btn{Text: text, Data: data, Style: style}
}
func ub(text, u string) Btn { return Btn{Text: text, URL: u} }

type tgResp struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Result      json.RawMessage `json:"result"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

type TGError struct {
	Code int
	Desc string
}

func (e *TGError) Error() string { return fmt.Sprintf("telegram %d: %s", e.Code, e.Desc) }

func (t *TG) do(hc *http.Client, method string, req *http.Request, out any) error {
	resp, err := hc.Do(req)
	if err != nil { // Go puts the URL, and with it the bot token, into the error
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("telegram %s: %w", method, err)
	}
	defer resp.Body.Close()
	var r tgResp
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return fmt.Errorf("telegram %s: %w", method, err)
	}
	if !r.OK {
		if r.Parameters.RetryAfter > 0 && r.Parameters.RetryAfter < 30 {
			time.Sleep(time.Duration(r.Parameters.RetryAfter) * time.Second)
		}
		return &TGError{Code: r.ErrorCode, Desc: r.Description}
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

func (t *TG) Call(method string, params map[string]any, out any) error {
	err := t.call1(method, params, out)
	var te *TGError
	if errors.As(err, &te) && te.Code == 429 { // do() already waited retry_after
		err = t.call1(method, params, out)
	}
	return err
}

func (t *TG) call1(method string, params map[string]any, out any) error {
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req, hc, err := t.newReq(method, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return t.do(hc, method, req, out)
}

func (t *TG) GetMe() (*TGUser, error) {
	var u TGUser
	err := t.Call("getMe", map[string]any{}, &u)
	return &u, err
}

func (t *TG) GetUpdates(offset int64, timeout int) ([]Update, error) {
	var ups []Update
	err := t.Call("getUpdates", map[string]any{
		"offset": offset, "timeout": timeout, "allowed_updates": []string{"message", "callback_query"},
	}, &ups)
	return ups, err
}

func (t *TG) Send(chat int64, text string, markup any) (*Message, error) {
	p := map[string]any{"chat_id": chat, "text": text, "parse_mode": "HTML", "disable_web_page_preview": true}
	if !nilMarkup(markup) {
		p["reply_markup"] = markup
	}
	var m Message
	err := t.Call("sendMessage", p, &m)
	// Admin-written texts may contain a stray < or &; deliver them as plain text
	// rather than not at all.
	var te *TGError
	if errors.As(err, &te) && te.Code == 400 && strings.Contains(te.Desc, "can't parse entities") {
		delete(p, "parse_mode")
		err = t.Call("sendMessage", p, &m)
	}
	return &m, err
}

func (t *TG) Edit(chat, msgID int64, text string, markup *InlineKB) error {
	p := map[string]any{"chat_id": chat, "message_id": msgID, "text": text, "parse_mode": "HTML", "disable_web_page_preview": true}
	if !nilMarkup(markup) {
		p["reply_markup"] = markup
	}
	err := t.Call("editMessageText", p, nil)
	var te *TGError
	if errors.As(err, &te) && te.Code == 400 && bytes.Contains([]byte(te.Desc), []byte("not modified")) {
		return nil
	}
	return err
}

func (t *TG) EditMarkup(chat, msgID int64, markup *InlineKB) error {
	p := map[string]any{"chat_id": chat, "message_id": msgID}
	if !nilMarkup(markup) {
		p["reply_markup"] = markup
	} else {
		p["reply_markup"] = InlineKB{InlineKeyboard: [][]Btn{}}
	}
	return t.Call("editMessageReplyMarkup", p, nil)
}

func (t *TG) EditCaption(chat, msgID int64, caption string) error {
	return t.Call("editMessageCaption", map[string]any{
		"chat_id": chat, "message_id": msgID, "caption": caption, "parse_mode": "HTML",
		"reply_markup": InlineKB{InlineKeyboard: [][]Btn{}},
	}, nil)
}

func (t *TG) Answer(id, text string, alert bool) {
	_ = t.Call("answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text, "show_alert": alert}, nil)
}

// SendFile uploads a receipt. kind: photo | doc.
func (t *TG) SendFile(chat int64, kind, name string, data []byte, caption string, markup any) (*Message, error) {
	method, field := "sendPhoto", "photo"
	if kind == "doc" {
		method, field = "sendDocument", "document"
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("chat_id", strconv.FormatInt(chat, 10))
	_ = w.WriteField("caption", caption)
	_ = w.WriteField("parse_mode", "HTML")
	if !nilMarkup(markup) {
		b, _ := json.Marshal(markup)
		_ = w.WriteField("reply_markup", string(b))
	}
	fw, err := w.CreateFormFile(field, name)
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	req, hc, err := t.newReq(method, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	var m Message
	return &m, t.do(hc, method, req, &m)
}

func (t *TG) SetCommands(cmds [][2]string) error {
	var list []map[string]string
	for _, c := range cmds {
		list = append(list, map[string]string{"command": c[0], "description": c[1]})
	}
	return t.Call("setMyCommands", map[string]any{"commands": list}, nil)
}

// nilMarkup is true for a missing keyboard, including a typed nil pointer
// (Telegram rejects "reply_markup": null).
func nilMarkup(m any) bool {
	switch v := m.(type) {
	case nil:
		return true
	case *InlineKB:
		return v == nil
	}
	return false
}
