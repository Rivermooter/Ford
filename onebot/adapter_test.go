package onebot_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	runeproto "github.com/Rivermooter/Rune/runeproto"

	"github.com/Rivermooter/Ford/config"
	"github.com/Rivermooter/Ford/files"
	"github.com/Rivermooter/Ford/hub"
	"github.com/Rivermooter/Ford/onebot"
	"github.com/Rivermooter/Ford/store"
)

func read(t *testing.T, ctx context.Context, ws *websocket.Conn, v any) {
	t.Helper()
	for {
		_, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var probe struct {
			Op string `json:"op"`
		}
		json.Unmarshal(b, &probe)
		if probe.Op == "ping" {
			continue
		}
		if err := json.Unmarshal(b, v); err != nil {
			t.Fatal(err)
		}
		return
	}
}

func write(t *testing.T, ctx context.Context, ws *websocket.Conn, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := ws.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func TestOneBotRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// 假装是 QQ 的图片服务器
	var img bytes.Buffer
	png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 4, 5)))
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(img.Bytes()) }))
	defer imgSrv.Close()

	dir := t.TempDir()
	st, err := store.Open(dir + "/ford.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	fd := &files.Dir{Root: dir + "/files", Store: st}
	h, _ := hub.New(&config.Config{}, st, fd, nil)
	h.AddBot("meeting", "token-meeting-123", []config.Route{{Platform: "qq", Chats: []string{"group:*"}}})

	mux := http.NewServeMux()
	mux.Handle("/", h.Handler())
	mux.Handle("/onebot/main", &onebot.Adapter{
		Account: "main", SelfID: "20000", Token: "ob-secret", Hub: h,
		Conv: &onebot.Converter{Account: "main", SelfID: "20000", Files: fd, Store: st},
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")

	// token 不对连不上
	if _, _, err := websocket.Dial(ctx, wsURL+"/onebot/main", nil); err == nil {
		t.Fatal("没带 access_token 也连上了")
	}

	// QQ 这一头连上来（反向 WebSocket）
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer ob-secret")
	hdr.Set("X-Self-ID", "20000")
	hdr.Set("X-Client-Role", "Universal")
	qq, _, err := websocket.Dial(ctx, wsURL+"/onebot/main", &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		t.Fatal(err)
	}
	defer qq.CloseNow()
	write(t, ctx, qq, map[string]any{"time": 1767100000, "self_id": 20000, "post_type": "meta_event", "meta_event_type": "lifecycle", "sub_type": "connect"})

	// 先发一条，后面回复它
	write(t, ctx, qq, map[string]any{
		"time": 1767100001, "self_id": 20000, "post_type": "message", "message_type": "group", "sub_type": "normal",
		"message_id": 111, "group_id": 100, "user_id": 10001,
		"message": []any{map[string]any{"type": "text", "data": map[string]any{"text": "第一条"}}},
		"sender":  map[string]any{"nickname": "小明", "card": "明"},
	})
	write(t, ctx, qq, map[string]any{
		"time": 1767100002, "self_id": 20000, "post_type": "message", "message_type": "group", "sub_type": "normal",
		"message_id": 112, "group_id": 100, "user_id": 10001,
		"message": []any{
			map[string]any{"type": "reply", "data": map[string]any{"id": "111"}},
			map[string]any{"type": "at", "data": map[string]any{"qq": "20000"}},
			map[string]any{"type": "text", "data": map[string]any{"text": " 看这张图"}},
			map[string]any{"type": "image", "data": map[string]any{"file": "abc.image", "url": imgSrv.URL + "/abc.png?rkey=secret"}},
			map[string]any{"type": "poke", "data": map[string]any{}},
		},
		"sender": map[string]any{"nickname": "小明"},
	})

	// bot 连上来收
	bot, _, err := websocket.Dial(ctx, wsURL+"/v1/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bot.CloseNow()
	write(t, ctx, bot, runeproto.Frame{Op: runeproto.OpHello, Token: "token-meeting-123"})
	var f runeproto.Frame
	f = runeproto.Frame{}
	read(t, ctx, bot, &f)
	if f.Op != runeproto.OpReady {
		t.Fatalf("想要 ready: %+v", f)
	}
	var first, second runeproto.Message
	f = runeproto.Frame{}
	read(t, ctx, bot, &f)
	json.Unmarshal(f.Data, &first)
	f = runeproto.Frame{}
	read(t, ctx, bot, &f)
	json.Unmarshal(f.Data, &second)
	if first.SenderName != "明" || first.Text != "第一条" || first.ChatID != "100" || first.MessageID != "111" {
		t.Fatalf("第一条不对: %+v", first)
	}
	if second.ReplyTo != first.ID || !second.MentionedMe || len(second.Parts) != 4 {
		t.Fatalf("第二条不对: %+v", second)
	}
	if p := second.Parts[0]; p.Type != runeproto.PartMention || p.UserID != "main" {
		t.Fatalf("@ 自己没换成账号名: %+v", p)
	}
	if p := second.Parts[2]; p.Type != runeproto.PartImage || p.File == nil || p.File.Width != 4 || p.File.Height != 5 {
		t.Fatalf("图片没存下来: %+v", p)
	}
	if second.Parts[3].Text != "[戳一戳]" || second.Text != "@20000 看这张图 [图片] [戳一戳]" {
		t.Fatalf("文字不对: %q", second.Text)
	}
	if second.Raw != nil {
		t.Fatal("推给 bot 的消息不该带 raw")
	}

	// bot 回复，带一张它收到的图
	act, _ := runeproto.ActionFrame("r1", runeproto.ActionSendMessage, runeproto.SendMessageParams{
		Platform: "qq", Account: "main", ChatType: "group", ChatID: "100", ReplyTo: second.ID,
		Parts: []runeproto.Part{
			{Type: runeproto.PartMention, UserID: "10001"},
			{Type: runeproto.PartText, Text: " 收到"},
			{Type: runeproto.PartImage, File: &runeproto.File{ID: second.Parts[2].File.ID}},
		},
	})
	write(t, ctx, bot, act)

	// QQ 这一头收到 send_group_msg
	var call struct {
		Action string `json:"action"`
		Params struct {
			GroupID int64            `json:"group_id"`
			Message []onebot.Segment `json:"message"`
		} `json:"params"`
		Echo string `json:"echo"`
	}
	read(t, ctx, qq, &call)
	if call.Action != "send_group_msg" || call.Params.GroupID != 100 || len(call.Params.Message) != 4 {
		t.Fatalf("调用不对: %+v", call)
	}
	segs := call.Params.Message
	if segs[0].Type != "reply" || segs[0].Str("id") != "112" || segs[1].Str("qq") != "10001" ||
		segs[3].Type != "image" || !strings.HasPrefix(segs[3].Str("file"), "base64://") {
		t.Fatalf("消息段不对: %+v", segs)
	}
	write(t, ctx, qq, map[string]any{"status": "ok", "retcode": 0, "data": map[string]any{"message_id": 555}, "echo": call.Echo})

	f = runeproto.Frame{}
	read(t, ctx, bot, &f)
	var res runeproto.SendMessageResult
	json.Unmarshal(f.Data, &res)
	if f.Op != runeproto.OpResult || !f.OK || res.MessageID != "555" {
		t.Fatalf("发送结果不对: %+v %s", f, f.Data)
	}

	// 平台拒绝
	act, _ = runeproto.ActionFrame("r2", runeproto.ActionSendMessage, runeproto.SendMessageParams{
		Platform: "qq", Account: "main", ChatType: "group", ChatID: "100", Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "x"}},
	})
	write(t, ctx, bot, act)
	read(t, ctx, qq, &call)
	write(t, ctx, qq, map[string]any{"status": "failed", "retcode": 100, "wording": "被禁言", "echo": call.Echo})
	f = runeproto.Frame{}
	read(t, ctx, bot, &f)
	if f.OK || f.Code != hub.CodeRejected || !strings.Contains(f.ErrorMsg, "被禁言") {
		t.Fatalf("拒绝没传回来: %+v", f)
	}

	// QQ 断开后发消息：离线
	qq.Close(websocket.StatusNormalClosure, "")
	time.Sleep(200 * time.Millisecond)
	act, _ = runeproto.ActionFrame("r3", runeproto.ActionSendMessage, runeproto.SendMessageParams{
		Platform: "qq", Account: "main", ChatType: "group", ChatID: "100", Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "y"}},
	})
	write(t, ctx, bot, act)
	f = runeproto.Frame{}
	read(t, ctx, bot, &f)
	if f.OK || f.Code != hub.CodeOffline {
		t.Fatalf("应该是离线: %+v", f)
	}
}
