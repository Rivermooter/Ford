package onebot

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	runeproto "github.com/Rivermooter/Rune/runeproto"
)

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// Adapter 是一个 QQ 号：等 OneBot 实现（NapCat、Lagrange 等）用反向 WebSocket（Universal）连上来，
// 收到的消息交给 Push（通常是 adapter.Client.Push），Send 把 Ford 要发的消息发到 QQ。
type Adapter struct {
	Account string
	SelfID  string // 为空则不检查
	Token   string // access_token，为空则不检查
	Conv    *Converter
	// Push 把一条收到的消息交给 Ford，存好才返回。
	Push func(ctx context.Context, m runeproto.Message) error
	// Download 按 file id 取 Ford 上的文件，发图片、语音、视频时用。
	Download func(ctx context.Context, id string) (io.ReadCloser, error)
	Logger   *slog.Logger

	mu   sync.Mutex
	cur  *obConn
	echo atomic.Int64
}

type obConn struct {
	ws      *websocket.Conn
	wmu     sync.Mutex
	pending sync.Map // echo -> chan apiResp
	cancel  context.CancelCauseFunc
	selfID  string
}

type apiResp struct {
	Status  string          `json:"status"`
	Retcode int             `json:"retcode"`
	Data    json.RawMessage `json:"data"`
	Message string          `json:"message"`
	Msg     string          `json:"msg"`
	Wording string          `json:"wording"`
	Echo    json.RawMessage `json:"echo"`
}

var errReplaced = errors.New("同一个号有新连接，旧连接断开")

func (a *Adapter) logger() *slog.Logger {
	if a.Logger != nil {
		return a.Logger
	}
	return slog.Default()
}

func (a *Adapter) authorized(r *http.Request) bool {
	if a.Token == "" {
		return true
	}
	got := r.URL.Query().Get("access_token")
	if h := r.Header.Get("Authorization"); h != "" {
		_, got, _ = strings.Cut(h, " ") // "Bearer xxx" 或 "Token xxx"
	}
	return subtle.ConstantTimeCompare([]byte(strings.TrimSpace(got)), []byte(a.Token)) == 1
}

// ServeHTTP 接受 OneBot 的反向 WebSocket 连接。
func (a *Adapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(r) {
		a.logger().Warn("OneBot 连接的 access_token 不对", "account", a.Account, "remote", r.RemoteAddr)
		http.Error(w, "access_token 不对", http.StatusUnauthorized)
		return
	}
	selfID := r.Header.Get("X-Self-ID")
	if a.SelfID != "" && selfID != "" && selfID != a.SelfID {
		a.logger().Warn("连上来的 QQ 号和配置不一致", "account", a.Account, "want", a.SelfID, "got", selfID)
		http.Error(w, "QQ 号不对", http.StatusForbidden)
		return
	}
	if role := r.Header.Get("X-Client-Role"); role != "" && !strings.EqualFold(role, "Universal") {
		http.Error(w, "只支持 Universal 连接（事件和 API 走同一条）", http.StatusBadRequest)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(64 << 20)

	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	c := &obConn{ws: ws, cancel: cancel, selfID: selfID}
	if c.selfID == "" {
		c.selfID = a.SelfID
	}

	a.mu.Lock()
	if a.cur != nil {
		a.cur.cancel(errReplaced)
	}
	a.cur = c
	a.mu.Unlock()
	a.logger().Info("QQ 号连上了", "account", a.Account, "self_id", c.selfID)
	defer func() {
		a.mu.Lock()
		if a.cur == c {
			a.cur = nil
		}
		a.mu.Unlock()
	}()

	// 事件排队按顺序处理（要下载图片、等 Ford 存好，可能慢），读循环不被卡住，API 的回复能及时收到
	queue := make(chan []byte, 1024)
	go a.process(ctx, c, queue)
	go c.keepalive(ctx)
	err = a.readLoop(ctx, c, queue)
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		err = cause
	}
	a.logger().Info("QQ 号断开了", "account", a.Account, "err", err)
}

// keepalive 每 30 秒发一次 WebSocket ping，对方 20 秒内不回就断开，等它重连。
func (c *obConn) keepalive(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := c.ws.Ping(pctx)
			cancel()
			if err != nil && ctx.Err() == nil {
				c.cancel(fmt.Errorf("OneBot 不回 ping: %w", err))
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func (a *Adapter) readLoop(ctx context.Context, c *obConn, queue chan<- []byte) error {
	for {
		_, b, err := c.ws.Read(ctx)
		if err != nil {
			return err
		}
		var probe struct {
			PostType *string         `json:"post_type"`
			Echo     json.RawMessage `json:"echo"`
		}
		if err := json.Unmarshal(b, &probe); err != nil {
			a.logger().Warn("OneBot 发来的不是 JSON", "account", a.Account)
			continue
		}
		if probe.PostType == nil {
			if len(probe.Echo) > 0 {
				var resp apiResp
				if json.Unmarshal(b, &resp) == nil {
					if ch, ok := c.pending.LoadAndDelete(echoKey(resp.Echo)); ok {
						ch.(chan apiResp) <- resp
					}
				}
			}
			continue
		}
		select {
		case queue <- b:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func echoKey(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

func (a *Adapter) process(ctx context.Context, c *obConn, queue <-chan []byte) {
	for {
		select {
		case b := <-queue:
			a.handleEvent(ctx, c, b)
		case <-ctx.Done():
			return
		}
	}
}

func (a *Adapter) handleEvent(ctx context.Context, c *obConn, b []byte) {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	var ev Event
	if err := dec.Decode(&ev); err != nil {
		a.logger().Warn("OneBot 事件解不开", "account", a.Account, "err", err)
		return
	}
	switch ev.PostType {
	case "meta_event":
		if ev.MetaEventType == "lifecycle" && ev.SelfID.String() != "" && c.selfID == "" {
			c.selfID = ev.SelfID.String()
		}
		return
	case "message":
	default:
		// notice、request、message_sent 等 v0.1 先不收
		a.logger().Debug("忽略 OneBot 事件", "account", a.Account, "post_type", ev.PostType, "notice_type", ev.NoticeType)
		return
	}
	if a.SelfID != "" && ev.SelfID.String() != "" && ev.SelfID.String() != a.SelfID {
		a.logger().Warn("事件里的 QQ 号和配置不一致，丢弃", "account", a.Account, "self_id", ev.SelfID.String())
		return
	}
	conv := *a.Conv
	if conv.SelfID == "" {
		conv.SelfID = c.selfID
	}
	m, ok, err := conv.Convert(ctx, b, ev)
	if err != nil {
		a.logger().Error("转换消息失败", "account", a.Account, "err", err)
		return
	}
	if !ok {
		return
	}
	if err := a.Push(ctx, m); err != nil {
		a.logger().Error("交给 Ford 失败", "account", a.Account, "message_id", m.MessageID, "err", err)
	}
}

// call 调一个 OneBot API，等它回复。
func (a *Adapter) call(ctx context.Context, action string, params any) (apiResp, error) {
	a.mu.Lock()
	c := a.cur
	a.mu.Unlock()
	if c == nil {
		return apiResp{}, runeproto.Errorf(runeproto.CodeOffline, "QQ 号 %s 的 OneBot 现在没连上来", a.Account)
	}
	echo := "ford-" + strconv.FormatInt(a.echo.Add(1), 10)
	ch := make(chan apiResp, 1)
	c.pending.Store(echo, ch)
	defer c.pending.Delete(echo)

	b, err := json.Marshal(map[string]any{"action": action, "params": params, "echo": echo})
	if err != nil {
		return apiResp{}, err
	}
	c.wmu.Lock()
	err = c.ws.Write(ctx, websocket.MessageText, b)
	c.wmu.Unlock()
	if err != nil {
		return apiResp{}, runeproto.Errorf(runeproto.CodeOffline, "发给 OneBot 失败: %v", err)
	}
	select {
	case r := <-ch:
		return r, nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return apiResp{}, runeproto.Errorf(runeproto.CodeTimeout, "等 OneBot 回复超时")
		}
		return apiResp{}, ctx.Err()
	}
}

// Send 实现 adapter.Sender：发群消息或私聊消息。
func (a *Adapter) Send(ctx context.Context, m runeproto.SendMessageParams) (string, error) {
	target, err := strconv.ParseInt(m.ChatID, 10, 64)
	if err != nil {
		return "", runeproto.Errorf(runeproto.CodeBadParams, "QQ 的 chat_id 应该是数字，收到 %q", m.ChatID)
	}
	segs, err := toSegments(m, a.Account, func(id string) ([]byte, error) {
		if a.Download == nil {
			return nil, errors.New("没有配置下载")
		}
		r, err := a.Download(ctx, id)
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return io.ReadAll(io.LimitReader(r, 64<<20))
	})
	if err != nil {
		return "", err
	}
	if len(segs) == 0 {
		return "", runeproto.Errorf(runeproto.CodeBadParams, "没有能发的内容")
	}
	var action string
	params := map[string]any{"message": segs}
	switch m.ChatType {
	case "group":
		action, params["group_id"] = "send_group_msg", target
	case "private":
		action, params["user_id"] = "send_private_msg", target
	default:
		return "", runeproto.Errorf(runeproto.CodeUnsupported, "QQ 这边只支持 group 和 private")
	}
	resp, err := a.call(ctx, action, params)
	if err != nil {
		return "", err
	}
	if resp.Retcode != 0 && resp.Retcode != 1 {
		return "", platformError(resp)
	}
	var data struct {
		MessageID json.Number `json:"message_id"`
	}
	_ = json.Unmarshal(resp.Data, &data)
	return data.MessageID.String(), nil
}

func platformError(r apiResp) error {
	msg := r.Wording
	if msg == "" {
		msg = r.Message
	}
	if msg == "" {
		msg = r.Msg
	}
	msg = fmt.Sprintf("OneBot 返回 %d %s", r.Retcode, msg)
	switch r.Retcode {
	case 1404:
		return runeproto.Errorf(runeproto.CodeUnsupported, "%s", msg)
	default:
		return runeproto.Errorf(runeproto.CodeRejected, "%s", msg)
	}
}
