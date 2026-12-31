package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	runeproto "github.com/Rivermooter/Rune/runeproto"

	"github.com/Rivermooter/Ford/config"
	"github.com/Rivermooter/Ford/files"
	"github.com/Rivermooter/Ford/hub"
	"github.com/Rivermooter/Ford/store"
)

const token = "token-meeting-123"

type fakeSender struct {
	mu   sync.Mutex
	sent []hub.OutMessage
	err  error
}

func (f *fakeSender) Send(_ context.Context, m hub.OutMessage) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return "", f.err
	}
	f.sent = append(f.sent, m)
	return "qq_" + string(rune('0'+len(f.sent))), nil
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func setup(t *testing.T) (*hub.Hub, *httptest.Server, *fakeSender) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir + "/ford.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fd := &files.Dir{Root: dir + "/files", Store: st}
	h, err := hub.New(&config.Config{}, st, fd, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.AddBot("meeting", token, []config.Route{{Accounts: []string{"qq-main"}, Chats: []string{"group:100", "private:*"}}}); err != nil {
		t.Fatal(err)
	}
	if err := h.AddBot("other", "token-other-456", []config.Route{{Chats: []string{"group:200"}}}); err != nil {
		t.Fatal(err)
	}
	s := &fakeSender{}
	h.Register("qq", "qq-main", s)
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(srv.Close)
	return h, srv, s
}

func msg(chatType, chatID, text, platformID string) runeproto.Message {
	return runeproto.Message{
		Platform: "qq", Account: "qq-main", ChatType: chatType, ChatID: chatID,
		SenderID: "10001", SenderName: "小明", MessageID: platformID,
		Parts: []runeproto.Part{{Type: runeproto.PartText, Text: text}},
	}
}

type botConn struct {
	t  *testing.T
	ws *websocket.Conn
}

func dial(t *testing.T, srv *httptest.Server, tok string, last int64) (*botConn, runeproto.Frame) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	b := &botConn{t: t, ws: ws}
	b.send(runeproto.Frame{Op: runeproto.OpHello, Token: tok, LastSeq: last})
	return b, b.recv()
}

func (b *botConn) send(f runeproto.Frame) {
	data, _ := json.Marshal(f)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.ws.Write(ctx, websocket.MessageText, data); err != nil {
		b.t.Fatal(err)
	}
}

func (b *botConn) recv() runeproto.Frame {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		_, data, err := b.ws.Read(ctx)
		if err != nil {
			b.t.Fatal(err)
		}
		var f runeproto.Frame
		if err := json.Unmarshal(data, &f); err != nil {
			b.t.Fatal(err)
		}
		if f.Op == runeproto.OpPing {
			continue
		}
		return f
	}
}

func (b *botConn) event() runeproto.Message {
	b.t.Helper()
	f := b.recv()
	if f.Op != runeproto.OpEvent {
		b.t.Fatalf("想要 event，收到 %+v", f)
	}
	var m runeproto.Message
	if err := json.Unmarshal(f.Data, &m); err != nil {
		b.t.Fatal(err)
	}
	if m.Seq != f.Seq {
		b.t.Fatalf("帧和消息里的 seq 不一致: %d %d", f.Seq, m.Seq)
	}
	return m
}

func (b *botConn) action(echo, action string, params any) runeproto.Frame {
	b.t.Helper()
	f, err := runeproto.ActionFrame(echo, action, params)
	if err != nil {
		b.t.Fatal(err)
	}
	b.send(f)
	r := b.recv()
	if r.Op != runeproto.OpResult || r.Echo != echo {
		b.t.Fatalf("想要 %s 的 result，收到 %+v", echo, r)
	}
	return r
}

func TestRoutingReplayAndActions(t *testing.T) {
	ctx := context.Background()
	h, srv, sender := setup(t)

	// 连上之前来的消息也要补推
	first, _, _ := h.Ingest(ctx, msg("group", "100", "早上好", "p1"))
	h.Ingest(ctx, msg("group", "999", "别的群", "p2")) // 不在路由里
	h.Ingest(ctx, msg("group", "100", "早上好", "p1")) // 重复上报

	bot, ready := dial(t, srv, token, 0)
	if ready.Op != runeproto.OpReady || ready.FromSeq != 1 || ready.Resync {
		t.Fatalf("ready 不对: %+v", ready)
	}
	m := bot.event()
	if m.Seq != 1 || m.ID != first.ID || m.Text != "早上好" || m.Raw != nil {
		t.Fatalf("第一条事件不对: %+v", m)
	}
	bot.send(runeproto.Frame{Op: runeproto.OpAck, Seq: 1})

	// 连着的时候来的新消息马上推
	h.Ingest(ctx, msg("private", "10001", "私聊", "p3"))
	if m := bot.event(); m.Seq != 2 || m.ChatType != "private" {
		t.Fatalf("第二条事件不对: %+v", m)
	}

	// 发消息，带回复
	params := runeproto.SendMessageParams{Platform: "qq", Account: "qq-main", ChatType: "group", ChatID: "100",
		ReplyTo: first.ID, Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "收到"}}}
	r := bot.action("turn-1", runeproto.ActionSendMessage, params)
	if !r.OK {
		t.Fatalf("发消息失败: %+v", r)
	}
	var res runeproto.SendMessageResult
	json.Unmarshal(r.Data, &res)
	if res.MessageID != "qq_1" || res.ID == "" {
		t.Fatalf("返回值不对: %+v", res)
	}
	if sender.sent[0].ReplyToMessageID != "p1" {
		t.Fatalf("回复没换成平台 id: %+v", sender.sent[0])
	}

	// 同一个 echo 重发：不再真的发
	r2 := bot.action("turn-1", runeproto.ActionSendMessage, params)
	if !r2.OK || string(r2.Data) != string(r.Data) || sender.count() != 1 {
		t.Fatalf("幂等没生效: %+v count=%d", r2, sender.count())
	}

	// 路由外的聊天不让发
	bad := params
	bad.ChatID, bad.ReplyTo = "999", ""
	if r := bot.action("turn-2", runeproto.ActionSendMessage, bad); r.OK || r.Code != hub.CodeForbidden {
		t.Fatalf("应该被拒: %+v", r)
	}

	// get_message 和 get_history：历史里也有 bot 自己发的
	r = bot.action("q1", runeproto.ActionGetMessage, runeproto.GetMessageParams{ID: first.ID})
	if !r.OK {
		t.Fatalf("get_message 失败: %+v", r)
	}
	r = bot.action("q2", runeproto.ActionGetHistory, runeproto.GetHistoryParams{ChatID: "100"})
	var hist []runeproto.Message
	json.Unmarshal(r.Data, &hist)
	if len(hist) != 2 || hist[0].Text != "早上好" || hist[1].Text != "收到" || hist[1].SenderID != "qq-main" {
		t.Fatalf("历史不对: %+v", hist)
	}
	r = bot.action("q3", runeproto.ActionGetHistory, runeproto.GetHistoryParams{ChatID: "999"})
	if string(r.Data) != "[]" {
		t.Fatalf("路由外的聊天不该看到历史: %s", r.Data)
	}

	// 平台没连着：可以重试的错，而且不记幂等
	h.Register("qq", "qq-main", nil)
	p3 := params
	p3.ReplyTo = ""
	if r := bot.action("turn-3", runeproto.ActionSendMessage, p3); r.Code != hub.CodeOffline || !runeproto.Retryable(r.Code) {
		t.Fatalf("应该是离线: %+v", r)
	}
	h.Register("qq", "qq-main", sender)
	if r := bot.action("turn-3", runeproto.ActionSendMessage, p3); !r.OK {
		t.Fatalf("重连后重发应该成功: %+v", r)
	}
}

func TestReconnectReplay(t *testing.T) {
	ctx := context.Background()
	h, srv, _ := setup(t)
	for i, text := range []string{"一", "二", "三"} {
		h.Ingest(ctx, msg("group", "100", text, "p"+string(rune('0'+i))))
	}
	bot, _ := dial(t, srv, token, 0)
	bot.event()
	bot.send(runeproto.Frame{Op: runeproto.OpAck, Seq: 1})
	bot.event()
	bot.ws.CloseNow()

	// 只 ack 到 1，重连报 last_seq=1，从 2 开始补
	bot2, ready := dial(t, srv, token, 1)
	if ready.FromSeq != 2 || ready.Resync {
		t.Fatalf("ready 不对: %+v", ready)
	}
	if m := bot2.event(); m.Seq != 2 || m.Text != "二" {
		t.Fatalf("补推不对: %+v", m)
	}
	if m := bot2.event(); m.Seq != 3 || m.Text != "三" {
		t.Fatalf("补推不对: %+v", m)
	}

	// bot 记得的比 Ford 还多（Ford 换过库）：要 resync
	_, ready = dial(t, srv, token, 50)
	if !ready.Resync || ready.FromSeq != 1 {
		t.Fatalf("应该 resync: %+v", ready)
	}
}

func TestBadToken(t *testing.T) {
	_, srv, _ := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/v1/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	b, _ := json.Marshal(runeproto.Frame{Op: runeproto.OpHello, Token: "wrong-token"})
	ws.Write(ctx, websocket.MessageText, b)
	_, _, err = ws.Read(ctx)
	if websocket.CloseStatus(err) != 4001 {
		t.Fatalf("应该用 4001 断开，实际 %v", err)
	}
}

func TestFiles(t *testing.T) {
	ctx := context.Background()
	h, srv, sender := setup(t)

	// 上传一张 PNG
	var pngBuf bytes.Buffer
	png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 2, 3)))
	pngData := pngBuf.Bytes()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("kind", "image")
	fw, _ := mw.CreateFormFile("file", "chart.png")
	fw.Write(pngData)
	mw.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/files", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var up struct {
		OK   bool           `json:"ok"`
		Data runeproto.File `json:"data"`
	}
	json.NewDecoder(resp.Body).Decode(&up)
	resp.Body.Close()
	if !up.OK || up.Data.Mime != "image/png" || up.Data.Width != 2 || up.Data.Height != 3 || up.Data.Name != "chart.png" {
		t.Fatalf("上传结果不对: %+v", up)
	}

	get := func(tok, id string) (int, []byte) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/files/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	if code, b := get(token, up.Data.ID); code != 200 || !bytes.Equal(b, pngData) {
		t.Fatalf("自己上传的文件取不回: %d", code)
	}
	if code, _ := get("token-other-456", up.Data.ID); code != http.StatusForbidden {
		t.Fatalf("别的 bot 不该取到: %d", code)
	}
	if code, _ := get("nope-nope-nope", up.Data.ID); code != http.StatusUnauthorized {
		t.Fatalf("没 token 应该 401: %d", code)
	}

	// 用上传的文件发消息
	bot, _ := dial(t, srv, token, 0)
	r := bot.action("img-1", runeproto.ActionSendMessage, runeproto.SendMessageParams{
		Platform: "qq", Account: "qq-main", ChatType: "group", ChatID: "100",
		Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "图表"}, {Type: runeproto.PartImage, File: &runeproto.File{ID: up.Data.ID}}},
	})
	if !r.OK || sender.sent[0].Files[up.Data.ID].Path == "" {
		t.Fatalf("带图的消息没发出去: %+v", r)
	}

	// 平台收到的文件：推给过谁，谁就能取
	f, err := h.Files.Save(ctx, strings.NewReader("hello"), files.Meta{Kind: "file", Name: "a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	m := msg("group", "100", "", "pf")
	m.Parts = []runeproto.Part{{Type: runeproto.PartFile, File: &f}}
	h.Ingest(ctx, m)
	if ev := bot.event(); ev.Text != "[文件: a.txt]" {
		t.Fatalf("文件消息的文字不对: %q", ev.Text)
	}
	if code, b := get(token, f.ID); code != 200 || string(b) != "hello" {
		t.Fatalf("收到的文件取不回: %d %q", code, b)
	}
	if code, _ := get("token-other-456", f.ID); code != http.StatusForbidden {
		t.Fatalf("路由外的 bot 不该取到: %d", code)
	}
}

func TestRenderText(t *testing.T) {
	parts := []runeproto.Part{
		{Type: runeproto.PartMention, UserID: "bot", Text: "@会议助手"},
		{Type: runeproto.PartText, Text: " 看下这张图"},
		{Type: runeproto.PartImage, File: &runeproto.File{ID: "f1"}},
		{Type: runeproto.PartVoice, File: &runeproto.File{ID: "f2", Transcript: "明天下午三点开会"}},
	}
	if got := hub.RenderText(parts); got != "@会议助手 看下这张图 [图片] [语音: 明天下午三点开会]" {
		t.Fatalf("文字不对: %q", got)
	}
}

// thread 聊天和 chat_parent：路由按上一层空间过滤，发消息时 Ford 补上 chat_parent。
func TestThreadAndParent(t *testing.T) {
	ctx := context.Background()
	h, srv, _ := setup(t)
	if err := h.AddBot("guild", "token-guild-789", []config.Route{{Platform: "discord", Parents: []string{"g1"}}}); err != nil {
		t.Fatal(err)
	}
	ds := &fakeSender{}
	h.Register("discord", "dc", ds)
	m := runeproto.Message{Platform: "discord", Account: "dc", ChatType: runeproto.ChatThread, ChatID: "t42",
		ChatParent: "g1", SenderID: "u1", MessageID: "d1", Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "帖子里"}}}
	h.Ingest(ctx, m)
	m.ChatParent, m.ChatID, m.MessageID = "g2", "t43", "d2"
	h.Ingest(ctx, m) // 别的服务器，不该推

	bot, _ := dial(t, srv, "token-guild-789", 0)
	ev := bot.event()
	if ev.ChatType != "thread" || ev.ChatParent != "g1" || ev.ChatID != "t42" {
		t.Fatalf("事件不对: %+v", ev)
	}
	// 不带 chat_parent 发回帖子里：Ford 按记录补上，路由放行
	r := bot.action("t-1", runeproto.ActionSendMessage, runeproto.SendMessageParams{Platform: "discord", Account: "dc",
		ChatType: "thread", ChatID: "t42", ReplyTo: ev.ID, Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "好"}}})
	if !r.OK || len(ds.sent) != 1 || ds.sent[0].ChatParent != "g1" || ds.sent[0].ReplyToMessageID != "d1" {
		t.Fatalf("发到帖子不对: %+v %+v", r, ds.sent)
	}
	// 别的服务器的帖子不让发
	r = bot.action("t-2", runeproto.ActionSendMessage, runeproto.SendMessageParams{Platform: "discord", Account: "dc",
		ChatType: "thread", ChatID: "t43", Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "好"}}})
	if r.OK || r.Code != hub.CodeForbidden {
		t.Fatalf("别的服务器应该被拒: %+v", r)
	}
}
