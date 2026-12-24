package feishu

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/opendray/opendray-v2/internal/channel"
)

type feishuServer struct {
	mu    sync.Mutex
	calls map[string][]map[string]any
	srv   *httptest.Server
}

func newFeishuServer() *feishuServer {
	s := &feishuServer{calls: make(map[string][]map[string]any)}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

func (s *feishuServer) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	defer r.Body.Close()
	var payload map[string]any
	if len(body) > 0 {
		_ = json.Unmarshal(body, &payload)
	}
	if payload == nil {
		payload = map[string]any{}
	}
	payload["_path"] = r.URL.Path + "?" + r.URL.RawQuery
	payload["_auth"] = r.Header.Get("Authorization")
	s.mu.Lock()
	s.calls[r.URL.Path] = append(s.calls[r.URL.Path], payload)
	s.mu.Unlock()

	switch r.URL.Path {
	case "/open-apis/auth/v3/tenant_access_token/internal":
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code":                0,
			"msg":                 "ok",
			"tenant_access_token": "t-abc-123",
			"expire":              7200,
		})
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok"})
	}
}

func (s *feishuServer) close() { s.srv.Close() }
func (s *feishuServer) callsFor(p string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, len(s.calls[p]))
	copy(out, s.calls[p])
	return out
}

func patchAPI(t *testing.T, base string) {
	t.Helper()
	prev := apiBaseOverride
	apiBaseOverride = base
	t.Cleanup(func() { apiBaseOverride = prev })
}

func TestNew_RequiresCredentials(t *testing.T) {
	if _, err := New("ch_x", json.RawMessage(`{}`), nil); err == nil {
		t.Fatal("expected error for missing app_id/app_secret")
	}
}

func TestSend_TextToChat(t *testing.T) {
	srv := newFeishuServer()
	defer srv.close()
	patchAPI(t, srv.srv.URL)

	c, err := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S","chat_id":"oc_abc"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(context.Background(), channel.ChannelMessage{Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	calls := srv.callsFor("/open-apis/im/v1/messages")
	if len(calls) != 1 {
		t.Fatalf("got %d sends", len(calls))
	}
	got := calls[0]
	if got["receive_id"] != "oc_abc" || got["msg_type"] != "text" {
		t.Errorf("payload = %v", got)
	}
	if !strings.Contains(got["content"].(string), "\"text\":\"hi\"") {
		t.Errorf("content = %v", got["content"])
	}
	if !strings.HasPrefix(got["_auth"].(string), "Bearer t-abc-123") {
		t.Errorf("auth = %v", got["_auth"])
	}
}

func TestSend_RepliesViaReplyEndpoint(t *testing.T) {
	srv := newFeishuServer()
	defer srv.close()
	patchAPI(t, srv.srv.URL)

	c, _ := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S","chat_id":"oc_abc"}`), nil)
	err := c.Send(context.Background(), channel.ChannelMessage{
		Text:     "ack",
		ReplyCtx: ReplyCtx{ChatID: "oc_abc", MessageID: "om_xyz"},
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := srv.callsFor("/open-apis/im/v1/messages/om_xyz/reply")
	if len(calls) != 1 {
		t.Fatalf("expected reply call, got %v", calls)
	}
}

func TestSendCard_RendersInteractiveCard(t *testing.T) {
	srv := newFeishuServer()
	defer srv.close()
	patchAPI(t, srv.srv.URL)

	c, _ := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S","chat_id":"oc_abc"}`), nil)
	cs := c.(channel.CardSender)
	card := &channel.Card{
		Header: &channel.CardHeader{Title: "Idle", Color: "yellow"},
		Elements: []channel.CardElement{
			channel.CardMarkdown{Content: "Session abc went idle."},
			channel.CardActions{Buttons: [][]channel.ButtonOption{{
				{Text: "Resume", Value: "cmd:/resume", Style: "primary"},
				{Text: "End", Value: "cmd:/cancel", Style: "danger"},
			}}},
		},
	}
	if err := cs.SendCard(context.Background(), channel.ChannelMessage{}, card); err != nil {
		t.Fatal(err)
	}
	got := srv.callsFor("/open-apis/im/v1/messages")[0]
	if got["msg_type"] != "interactive" {
		t.Fatalf("msg_type = %v", got["msg_type"])
	}
	var card2 map[string]any
	_ = json.Unmarshal([]byte(got["content"].(string)), &card2)
	if card2["schema"] != "2.0" {
		t.Errorf("schema = %v", card2["schema"])
	}
	header, _ := card2["header"].(map[string]any)
	if header == nil || header["template"] != "yellow" {
		t.Errorf("header = %v", header)
	}
	body, _ := card2["body"].(map[string]any)
	elements, _ := body["elements"].([]any)
	if len(elements) < 2 {
		t.Fatalf("elements = %v", elements)
	}
	if cardContainsTag(t, card2, "action") {
		t.Fatalf("card contains removed Card JSON 2.0 action tag: %v", elements)
	}
	row, ok := elements[1].(map[string]any)
	if !ok || row["tag"] != "column_set" {
		t.Fatalf("button row = %v, want column_set", elements[1])
	}
	cols, _ := row["columns"].([]any)
	if len(cols) != 2 {
		t.Fatalf("columns = %v", cols)
	}
	col, _ := cols[0].(map[string]any)
	btns, _ := col["elements"].([]any)
	btn, _ := btns[0].(map[string]any)
	if btn["tag"] != "button" || btn["type"] != "primary" {
		t.Fatalf("button = %v", btn)
	}
	behaviors, _ := btn["behaviors"].([]any)
	if len(behaviors) != 1 {
		t.Fatalf("behaviors = %v", behaviors)
	}
	behavior, _ := behaviors[0].(map[string]any)
	value, _ := behavior["value"].(map[string]any)
	if behavior["type"] != "callback" || value["action"] != "cmd:/resume" {
		t.Fatalf("callback behavior = %v", behavior)
	}
}

func cardContainsTag(t *testing.T, card map[string]any, tag string) bool {
	t.Helper()
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	var walk func(any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case map[string]any:
			if x["tag"] == tag {
				return true
			}
			for _, child := range x {
				if walk(child) {
					return true
				}
			}
		case []any:
			for _, child := range x {
				if walk(child) {
					return true
				}
			}
		}
		return false
	}
	return walk(decoded)
}

func TestRenderCard_SelectIsDirectComponent(t *testing.T) {
	card := &channel.Card{Elements: []channel.CardElement{
		channel.CardSelect{Placeholder: "Pick one", Options: []channel.CardSelectOption{{Text: "One", Value: "1"}}, CallbackPrefix: "sel:"},
	}}
	out := renderCard(card)
	if cardContainsTag(t, out, "action") {
		t.Fatal("select card contains removed action tag")
	}
	elements := out["body"].(map[string]any)["elements"].([]map[string]any)
	if len(elements) != 1 || elements[0]["tag"] != "select_static" {
		t.Fatalf("elements = %v", elements)
	}
	behaviors, _ := elements[0]["behaviors"].([]map[string]any)
	if len(behaviors) != 1 || behaviors[0]["type"] != "callback" {
		t.Fatalf("behaviors = %v", behaviors)
	}
}

func TestSendCard_FallsBackToTextWhenCardRejected(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		defer r.Body.Close()
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "tenant_access_token": "t-abc", "expire": 7200})
			return
		}
		var payload map[string]any
		_ = json.Unmarshal(body, &payload)
		mu.Lock()
		requests = append(requests, payload)
		mu.Unlock()
		if payload["msg_type"] == "interactive" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":230099,"msg":"cards of schema V2 no longer support this capability; unsupported tag action"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "ok"})
	}))
	defer srv.Close()
	patchAPI(t, srv.URL)

	c, err := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S","chat_id":"oc_abc"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	card := &channel.Card{Elements: []channel.CardElement{
		channel.CardMarkdown{Content: "Choose a session"},
		channel.CardActions{Buttons: [][]channel.ButtonOption{{{Text: "Talk to", Value: "cmd:/select s1", Style: "primary"}}}},
	}}
	if err := c.(channel.CardSender).SendCard(context.Background(), channel.ChannelMessage{}, card); err != nil {
		t.Fatalf("SendCard fallback failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2 (interactive then text)", len(requests))
	}
	if requests[0]["msg_type"] != "interactive" || requests[1]["msg_type"] != "text" {
		t.Fatalf("msg types = %v, %v", requests[0]["msg_type"], requests[1]["msg_type"])
	}
	content, _ := requests[1]["content"].(string)
	if !strings.Contains(content, "Choose a session") || !strings.Contains(content, "[Talk to]") {
		t.Fatalf("fallback content = %q", content)
	}
}

func TestHandleWebhook_URLVerification(t *testing.T) {
	c, _ := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S","verification_token":"vt"}`), nil)
	fc := c.(*Feishu)
	body := []byte(`{"type":"url_verification","challenge":"chal-1","token":"vt"}`)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/channels/ch_x/webhook", bytes.NewReader(body))
	w := httptest.NewRecorder()
	fc.HandleWebhook(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["challenge"] != "chal-1" {
		t.Errorf("challenge = %v", resp)
	}
}

func TestHandleWebhook_RejectsBadToken(t *testing.T) {
	c, _ := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S","verification_token":"vt"}`), nil)
	fc := c.(*Feishu)
	body := []byte(`{"type":"url_verification","challenge":"x","token":"WRONG"}`)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/channels/ch_x/webhook", bytes.NewReader(body))
	w := httptest.NewRecorder()
	fc.HandleWebhook(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestHandleWebhook_DispatchesMessageEvent(t *testing.T) {
	c, _ := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S"}`), nil)
	fc := c.(*Feishu)
	var (
		mu       sync.Mutex
		received []channel.ChannelMessage
	)
	if err := fc.Start(context.Background(), func(_ context.Context, msg channel.ChannelMessage) error {
		mu.Lock()
		received = append(received, msg)
		mu.Unlock()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	envelope := map[string]any{
		"schema": "2.0",
		"header": map[string]any{
			"event_type": "im.message.receive_v1",
		},
		"event": map[string]any{
			"sender": map[string]any{
				"sender_id": map[string]any{"open_id": "ou_alice", "user_id": "u_alice"},
			},
			"message": map[string]any{
				"message_id":   "om_123",
				"chat_id":      "oc_abc",
				"chat_type":    "p2p",
				"message_type": "text",
				"content":      "{\"text\":\"hello opendray\"}",
				"create_time":  "1700000000",
			},
		},
	}
	raw, _ := json.Marshal(envelope)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/channels/ch_x/webhook", bytes.NewReader(raw))
	w := httptest.NewRecorder()
	fc.HandleWebhook(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("got %d inbound, want 1", len(received))
	}
	got := received[0]
	if got.Text != "hello opendray" || got.ConversationID != "oc_abc" || got.Author != "ou_alice" {
		t.Errorf("inbound = %+v", got)
	}
	rc, ok := got.ReplyCtx.(ReplyCtx)
	if !ok || rc.ChatID != "oc_abc" || rc.MessageID != "om_123" {
		t.Errorf("ReplyCtx = %+v", got.ReplyCtx)
	}
}

func encryptWebhookTest(t *testing.T, encryptKey string, plain []byte) string {
	t.Helper()
	key := sha256.Sum256([]byte(encryptKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	iv := bytes.Repeat([]byte{0x42}, aes.BlockSize)
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append(append([]byte{}, plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(append(iv, out...))
}

func TestHandleWebhook_EncryptedURLVerification(t *testing.T) {
	const ek = "test-encrypt-key"
	c, _ := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S","verification_token":"vt","encrypt_key":"test-encrypt-key"}`), nil)
	fc := c.(*Feishu)
	enc := encryptWebhookTest(t, ek, []byte(`{"type":"url_verification","challenge":"chal-enc","token":"vt"}`))
	body, _ := json.Marshal(map[string]string{"encrypt": enc})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/channels/ch_x/webhook", bytes.NewReader(body))
	w := httptest.NewRecorder()
	fc.HandleWebhook(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, w.Body.String())
	}
	if resp["challenge"] != "chal-enc" {
		t.Errorf("challenge = %q", resp["challenge"])
	}
}

func TestHandleWebhook_EncryptedMessageEvent(t *testing.T) {
	const ek = "test-encrypt-key"
	c, _ := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S","verification_token":"vt","encrypt_key":"test-encrypt-key"}`), nil)
	fc := c.(*Feishu)
	var (
		mu       sync.Mutex
		received []channel.ChannelMessage
	)
	if err := fc.Start(context.Background(), func(_ context.Context, msg channel.ChannelMessage) error {
		mu.Lock()
		received = append(received, msg)
		mu.Unlock()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	plain, _ := json.Marshal(map[string]any{
		"schema": "2.0",
		"header": map[string]any{"token": "vt", "event_type": "im.message.receive_v1"},
		"event": map[string]any{
			"sender":  map[string]any{"sender_id": map[string]any{"open_id": "ou_alice"}},
			"message": map[string]any{"message_id": "om_1", "chat_id": "oc_1", "message_type": "text", "content": "{\"text\":\"encrypted hello\"}"},
		},
	})
	body, _ := json.Marshal(map[string]string{"encrypt": encryptWebhookTest(t, ek, plain)})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/channels/ch_x/webhook", bytes.NewReader(body))
	w := httptest.NewRecorder()
	fc.HandleWebhook(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 || received[0].Text != "encrypted hello" {
		t.Fatalf("received = %+v", received)
	}
}

func TestHandleWebhook_EncryptedWithoutKeyRejected(t *testing.T) {
	c, _ := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S"}`), nil)
	fc := c.(*Feishu)
	body, _ := json.Marshal(map[string]string{"encrypt": "not-base64!"})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/channels/ch_x/webhook", bytes.NewReader(body))
	w := httptest.NewRecorder()
	fc.HandleWebhook(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestNew_APIBase(t *testing.T) {
	c, err := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S","api_base":"https://open.larksuite.com/"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	fc := c.(*Feishu)
	if got := fc.apiURL("/open-apis/im/v1/messages"); got != "https://open.larksuite.com/open-apis/im/v1/messages" {
		t.Errorf("apiURL = %q", got)
	}
}

func TestNew_APIBaseRejectsUnsafeConfig(t *testing.T) {
	for _, raw := range []string{
		`{"app_id":"A","app_secret":"S","api_base":"http://open.feishu.cn"}`,
		`{"app_id":"A","app_secret":"S","api_base":"https://example.com"}`,
		`{"app_id":"A","app_secret":"S","api_base":"https://open.feishu.cn/proxy"}`,
		`{"app_id":"A","app_secret":"S","api_base":"https://user:pass@open.feishu.cn"}`,
	} {
		if _, err := New("ch_x", json.RawMessage(raw), nil); err == nil {
			t.Errorf("expected api_base rejection for %s", raw)
		}
	}
}

func TestNew_APIBaseEnvOverride(t *testing.T) {
	t.Setenv("OPENDRAY_FEISHU_API_BASE", "http://127.0.0.1:9999/")
	c, err := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.(*Feishu).apiURL("/open-apis/x"); got != "http://127.0.0.1:9999/open-apis/x" {
		t.Errorf("apiURL = %q", got)
	}
}

func TestHandleWebhook_EncryptedBadCiphertext(t *testing.T) {
	c, _ := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S","encrypt_key":"test-encrypt-key"}`), nil)
	body := []byte(`{"encrypt":"bm90LWEtdmFsaWQtY2lwaGVydGV4dA=="}`)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/channels/ch_x/webhook", bytes.NewReader(body))
	w := httptest.NewRecorder()
	c.(*Feishu).HandleWebhook(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", w.Code)
	}
}

func TestCapabilities(t *testing.T) {
	c, _ := New("ch_x", json.RawMessage(`{"app_id":"A","app_secret":"S"}`), nil)
	caps := channel.Capabilities(c)
	want := map[channel.Capability]bool{
		channel.CapText:           true,
		channel.CapCard:           true,
		channel.CapButtons:        true,
		channel.CapReplyToMessage: true,
	}
	got := map[channel.Capability]bool{}
	for _, k := range caps {
		got[k] = true
	}
	for k := range want {
		if !got[k] {
			t.Errorf("missing %s", k)
		}
	}
}
