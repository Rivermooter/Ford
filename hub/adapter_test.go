package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Rivermooter/Rune/adapter"
	runeproto "github.com/Rivermooter/Rune/runeproto"

	"github.com/Rivermooter/Ford/config"
	"github.com/Rivermooter/Ford/files"
	"github.com/Rivermooter/Ford/hub"
	"github.com/Rivermooter/Ford/store"
)

// 一个接入端（用 Rune 的 adapter 包）连上真的 Ford，bot 也连上来：
// 收消息、去重、权限、文件、发消息、错误码、离线。平台那一头用假的 Sender 代替。
func TestAdapterEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	dir := t.TempDir()
	st, err := store.Open(dir + "/ford.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	fd := &files.Dir{Root: dir + "/files", Store: st}
	h, _ := hub.New(&config.Config{}, st, fd, nil)
	h.AddBot("meeting", "token-meeting-123", []config.Route{{Platform: "qq", Chats: []string{"group:*"}}})
	if err := h.AddAdapter("qq", "token-adapter-qq", "qq", []string{"main"}); err != nil {
		t.Fatal(err)
	}
	ford := httptest.NewServer(h.Handler())
	defer ford.Close()
	adapterURL := "ws" + strings.TrimPrefix(ford.URL, "http") + "/v1/adapter"

	// token 不对、管不了的号：Run 直接返回 ErrAuth
	bad := &adapter.Client{URL: adapterURL, Token: "wrong-token-x", Platform: "qq"}
	if err := bad.Run(ctx); !errors.Is(err, adapter.ErrAuth) {
		t.Fatalf("token 不对应该返回 ErrAuth，得到 %v", err)
	}
	bad = &adapter.Client{URL: adapterURL, Token: "token-adapter-qq", Platform: "qq", Accounts: []string{"other"}}
	if err := bad.Run(ctx); !errors.Is(err, adapter.ErrAuth) {
		t.Fatalf("别的号应该返回 ErrAuth，得到 %v", err)
	}

	// 平台那一头：记下要发的消息，把要发的文件取回来
	type sent struct {
		p    runeproto.SendMessageParams
		file []byte
	}
	sentc := make(chan sent, 4)
	var client *adapter.Client
	client = &adapter.Client{URL: adapterURL, Token: "token-adapter-qq", Platform: "qq",
		Sender: adapter.SenderFunc(func(ctx context.Context, p runeproto.SendMessageParams) (string, error) {
			var b []byte
			for _, part := range p.Parts {
				if part.File != nil {
					r, err := client.Download(ctx, part.File.ID)
					if err != nil {
						return "", runeproto.Errorf(runeproto.CodeNotFound, "%v", err)
					}
					b, _ = io.ReadAll(r)
					r.Close()
				}
			}
			sentc <- sent{p, b}
			if p.ChatID == "999" {
				return "", runeproto.Errorf(runeproto.CodeRejected, "被禁言")
			}
			return "555", nil
		})}
	actx, stopAdapter := context.WithCancel(ctx)
	adapterDone := make(chan struct{})
	go func() { client.Run(actx); close(adapterDone) }()
	for len(client.AcceptedAccounts()) == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("接入端没连上 Ford")
		case <-time.After(20 * time.Millisecond):
		}
	}

	// 接入端推两条，第二条引用第一条、带一张它上传的图
	var img bytes.Buffer
	png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 4, 5)))
	f, err := client.Upload(ctx, "image", "a.png", "image/png", bytes.NewReader(img.Bytes()))
	if err != nil || f.Width != 4 || f.Height != 5 {
		t.Fatalf("接入端上传: %+v %v", f, err)
	}
	r1, err := client.Push(ctx, runeproto.Message{Account: "main", ChatType: "group", ChatID: "100", MessageID: "111",
		SenderID: "10001", SenderName: "明", Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "第一条"}}})
	if err != nil || r1.Duplicate {
		t.Fatalf("推第一条: %+v %v", r1, err)
	}
	r2, err := client.Push(ctx, runeproto.Message{Account: "main", ChatType: "group", ChatID: "100", MessageID: "112",
		SenderID: "10001", ReplyToMessageID: "111", Raw: json.RawMessage(`{"post_type":"message"}`),
		Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "看这张图"}, {Type: runeproto.PartImage, File: &f}}})
	if err != nil {
		t.Fatal(err)
	}

	// bot 收到：reply_to 换成 Ford 的 id，不带 raw
	bot, ready := dial(t, ford, "token-meeting-123", 0)
	if ready.Op != runeproto.OpReady {
		t.Fatalf("想要 ready: %+v", ready)
	}
	first, second := bot.event(), bot.event()
	if first.ID != r1.ID || first.Platform != "qq" || first.Text != "第一条" {
		t.Fatalf("第一条不对: %+v", first)
	}
	if second.ID != r2.ID || second.ReplyTo != first.ID || second.Raw != nil || second.Parts[1].File.ID != f.ID {
		t.Fatalf("第二条不对: %+v", second)
	}
	if stored, _ := st.Message(ctx, second.ID); stored.ReplyToMessageID != "111" || len(stored.Raw) == 0 {
		t.Fatalf("库里应该留着平台的引用 id 和原始事件: %+v", stored)
	}

	// 重推同一条：Ford 认出来，不再存
	again, err := client.Push(ctx, runeproto.Message{Account: "main", ChatType: "group", ChatID: "100", MessageID: "111", SenderID: "10001"})
	if err != nil || !again.Duplicate || again.ID != first.ID {
		t.Fatalf("重推应该返回原来的 id: %+v %v", again, err)
	}
	// 推别的号、推别人的文件都不行；没交给它的文件也取不到
	if _, err := client.Push(ctx, runeproto.Message{Account: "other", ChatType: "group", ChatID: "100", MessageID: "x1"}); runeproto.AsError(err).Code != hub.CodeForbidden {
		t.Fatalf("别的号应该被拒: %v", err)
	}
	botFile := uploadAsBot(t, ford.URL, "token-meeting-123")
	if _, err := client.Push(ctx, runeproto.Message{Account: "main", ChatType: "group", ChatID: "100", MessageID: "x2",
		Parts: []runeproto.Part{{Type: runeproto.PartImage, File: &runeproto.File{ID: botFile}}}}); runeproto.AsError(err).Code != hub.CodeForbidden {
		t.Fatalf("不是接入端上传的文件应该被拒: %v", err)
	}
	if _, err := client.Download(ctx, botFile); err == nil {
		t.Fatal("接入端不该取到 bot 自己的文件")
	}

	// bot 回复，带一张它自己传的图：接入端拿到平台消息 id 和完整的 file，能取到文件
	res := bot.action("r1", runeproto.ActionSendMessage, runeproto.SendMessageParams{
		Platform: "qq", Account: "main", ChatType: "group", ChatID: "100", ReplyTo: second.ID,
		Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "收到"}, {Type: runeproto.PartImage, File: &runeproto.File{ID: botFile}}},
	})
	var out runeproto.SendMessageResult
	json.Unmarshal(res.Data, &out)
	if !res.OK || out.MessageID != "555" {
		t.Fatalf("发送结果不对: %+v %s", res, res.Data)
	}
	s := <-sentc
	if s.p.ReplyToMessageID != "112" || s.p.Parts[1].File.Mime != "image/png" || len(s.file) == 0 {
		t.Fatalf("交给接入端的参数不对: %+v (文件 %d 字节)", s.p, len(s.file))
	}

	// 平台拒绝：错误码原样回给 bot
	res = bot.action("r2", runeproto.ActionSendMessage, runeproto.SendMessageParams{
		Platform: "qq", Account: "main", ChatType: "group", ChatID: "999", Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "x"}},
	})
	<-sentc
	if res.OK || res.Code != hub.CodeRejected || !strings.Contains(res.ErrorMsg, "被禁言") {
		t.Fatalf("拒绝没传回来: %+v", res)
	}

	// 接入端断开：Ford 直接回离线
	stopAdapter()
	<-adapterDone
	time.Sleep(100 * time.Millisecond)
	res = bot.action("r3", runeproto.ActionSendMessage, runeproto.SendMessageParams{
		Platform: "qq", Account: "main", ChatType: "group", ChatID: "100", Parts: []runeproto.Part{{Type: runeproto.PartText, Text: "z"}},
	})
	if res.OK || res.Code != hub.CodeOffline {
		t.Fatalf("接入端断开后应该是离线: %+v", res)
	}
}

// uploadAsBot 以 bot 的身份传一张图，返回文件 id。
func uploadAsBot(t *testing.T, base, token string) string {
	t.Helper()
	var img bytes.Buffer
	png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 4, 5)))
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("kind", "image")
	w, _ := mw.CreateFormFile("file", "a.png")
	w.Write(img.Bytes())
	mw.Close()
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/files", &body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Data runeproto.File `json:"data"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if out.Data.ID == "" {
		t.Fatalf("上传失败: %s", resp.Status)
	}
	return out.Data.ID
}
