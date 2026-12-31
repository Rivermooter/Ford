package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	runeproto "github.com/Rivermooter/Rune/runeproto"

	"github.com/Rivermooter/Ford/store"
)

// adapterCfg 是配置里的一个接入端：哪个平台、可以管哪些号。
type adapterCfg struct {
	name     string
	token    string
	platform string
	accounts []string
}

// owner 是这个接入端上传的文件在库里记的上传者。bot 的名字里不能有冒号，所以不会撞。
func (a *adapterCfg) owner() string { return "adapter:" + a.name }

// adapterConn 是一个接入端的 WebSocket 连接。
type adapterConn struct {
	cfg      *adapterCfg
	accounts []string // 这次连接认下的号
	ws       *websocket.Conn
	cancel   context.CancelCauseFunc
	wmu      sync.Mutex
	pending  sync.Map // echo -> chan runeproto.Frame
	echo     atomic.Int64

	gmu     sync.Mutex
	granted map[string]time.Time // 发给它的消息里带的文件，到期前它可以下载
}

// AddAdapter 加一个接入端。测试和嵌入使用时可以不走配置文件。
func (h *Hub) AddAdapter(name, token, platform string, accounts []string) error {
	if len(token) < 8 {
		return fmt.Errorf("接入端 %s 的 token 太短，至少 8 个字符", name)
	}
	if platform == "" || len(accounts) == 0 {
		return fmt.Errorf("接入端 %s 要写 platform 和 accounts", name)
	}
	h.mu.Lock()
	h.adapters[name] = &adapterCfg{name: name, token: token, platform: platform, accounts: slices.Clone(accounts)}
	h.mu.Unlock()
	return nil
}

func (h *Hub) adapterByToken(token string) *adapterCfg {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range h.adapters {
		if subtle.ConstantTimeCompare([]byte(a.token), []byte(token)) == 1 {
			return a
		}
	}
	return nil
}

func (c *adapterConn) write(ctx context.Context, f runeproto.Frame) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	wctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return c.ws.Write(wctx, websocket.MessageText, b)
}

// ServeAdapter 处理接入端的 WebSocket（/v1/adapter）。
//
//  1. 接入端发 hello：token、platform、accounts（它要管的号，不写就是配置里的全部）。
//  2. Ford 回 ready，accounts 是认下的号。
//  3. 接入端推 event（带 echo），Ford 存好后回 result，data 里是 Ford 的 id。
//  4. bot 要发消息时，Ford 发 action（send_message），接入端发完回 result，data 里是平台的 message_id。
func (h *Hub) ServeAdapter(w http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(16 << 20)
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)

	hctx, hcancel := context.WithTimeout(ctx, 15*time.Second)
	hello, err := readFrame(hctx, ws)
	hcancel()
	if err != nil || hello.Op != runeproto.OpHello {
		ws.Close(websocket.StatusPolicyViolation, "第一帧要是 hello")
		return
	}
	cfg := h.adapterByToken(hello.Token)
	if cfg == nil {
		h.Logger.Warn("接入端的 token 不对", "remote", r.RemoteAddr)
		ws.Close(4001, "token 不对")
		return
	}
	if hello.Platform != "" && hello.Platform != cfg.platform {
		ws.Close(4003, fmt.Sprintf("这个接入端配置的平台是 %s，不是 %s", cfg.platform, hello.Platform))
		return
	}
	accounts := cfg.accounts
	if len(hello.Accounts) > 0 {
		for _, a := range hello.Accounts {
			if !slices.Contains(cfg.accounts, a) {
				ws.Close(4003, fmt.Sprintf("号 %q 不归这个接入端管", a))
				return
			}
		}
		accounts = hello.Accounts
	}

	c := &adapterConn{cfg: cfg, accounts: accounts, ws: ws, cancel: cancel, granted: map[string]time.Time{}}
	h.mu.Lock()
	if old := h.aconns[cfg.name]; old != nil {
		old.cancel(errKicked)
	}
	h.aconns[cfg.name] = c
	h.mu.Unlock()
	for _, a := range accounts {
		h.Register(cfg.platform, a, &remoteSender{h: h, c: c})
	}
	defer func() {
		h.mu.Lock()
		if h.aconns[cfg.name] == c {
			delete(h.aconns, cfg.name)
			for _, a := range accounts {
				if s, ok := h.senders[cfg.platform+"/"+a].(*remoteSender); ok && s.c == c {
					delete(h.senders, cfg.platform+"/"+a)
				}
			}
		}
		h.mu.Unlock()
	}()

	if err := c.write(ctx, runeproto.Frame{Op: runeproto.OpReady, Version: runeproto.Version,
		Platform: cfg.platform, Accounts: accounts}); err != nil {
		return
	}
	h.Logger.Info("接入端连上了", "adapter", cfg.name, "platform", cfg.platform, "accounts", accounts, "version", hello.Version)

	go c.pinger(ctx)
	err = h.adapterReadLoop(ctx, c)
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		err = cause
	}
	if errors.Is(err, errKicked) {
		ws.Close(4002, "同一个接入端有新连接")
	}
	h.Logger.Info("接入端断开了", "adapter", cfg.name, "err", err)
}

func (c *adapterConn) pinger(ctx context.Context) {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			if err := c.write(ctx, runeproto.Frame{Op: runeproto.OpPing}); err != nil {
				c.cancel(fmt.Errorf("发 ping 失败: %w", err))
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func (h *Hub) adapterReadLoop(ctx context.Context, c *adapterConn) error {
	for {
		rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		f, err := readFrame(rctx, c.ws)
		cancel()
		if err != nil {
			return err
		}
		switch f.Op {
		case runeproto.OpEvent:
			// 按顺序一条条存，存库很快；媒体接入端已经先传好了
			res := h.ingestFromAdapter(ctx, c, f)
			if err := c.write(ctx, res); err != nil {
				return err
			}
		case runeproto.OpResult:
			if ch, ok := c.pending.LoadAndDelete(f.Echo); ok {
				ch.(chan runeproto.Frame) <- f
			}
		case runeproto.OpPing:
			if err := c.write(ctx, runeproto.Frame{Op: runeproto.OpPong}); err != nil {
				return err
			}
		case runeproto.OpPong:
		default:
			h.Logger.Debug("忽略接入端发来的帧", "adapter", c.cfg.name, "op", f.Op)
		}
	}
}

// ingestFromAdapter 检查接入端推来的消息，存进去，返回 result 帧。
func (h *Hub) ingestFromAdapter(ctx context.Context, c *adapterConn, f runeproto.Frame) runeproto.Frame {
	var m runeproto.Message
	if err := json.Unmarshal(f.Data, &m); err != nil {
		return runeproto.ResultFrame(f.Echo, nil, Errorf(CodeBadParams, "消息解不开: %v", err))
	}
	if m.Platform == "" {
		m.Platform = c.cfg.platform
	}
	switch {
	case m.Platform != c.cfg.platform:
		return runeproto.ResultFrame(f.Echo, nil, Errorf(CodeForbidden, "这个接入端只能推 %s 的消息", c.cfg.platform))
	case !slices.Contains(c.accounts, m.Account):
		return runeproto.ResultFrame(f.Echo, nil, Errorf(CodeForbidden, "号 %q 不归这个接入端管", m.Account))
	case m.ChatType == "" || m.ChatID == "" || m.MessageID == "":
		return runeproto.ResultFrame(f.Echo, nil, Errorf(CodeBadParams, "chat_type、chat_id、message_id 都要填"))
	case m.Type != "" && m.Type != runeproto.TypeMessageCreated:
		return runeproto.ResultFrame(f.Echo, nil, Errorf(CodeBadParams, "现在只收 message.created"))
	}
	m.ID, m.Seq, m.ReplyTo = "", 0, ""
	// 消息里的文件必须是这个接入端自己传上来、还没挂到别的消息上的，免得借机把别人的文件塞给 bot
	for i, p := range m.Parts {
		if p.File == nil {
			continue
		}
		rec, err := h.Store.File(ctx, p.File.ID)
		if err != nil || rec.Owner != c.cfg.owner() {
			return runeproto.ResultFrame(f.Echo, nil, Errorf(CodeForbidden, "第 %d 段的文件 %s 不是这个接入端上传的", i+1, p.File.ID))
		}
		file := rec.File
		file.Transcript = firstNonEmpty(file.Transcript, p.File.Transcript) // 平台自带的语音转写，接入端会填
		file.Caption = firstNonEmpty(file.Caption, p.File.Caption)
		m.Parts[i].File = &file
	}
	saved, dup, err := h.Ingest(ctx, m)
	if err != nil {
		h.Logger.Error("存接入端的消息失败", "adapter", c.cfg.name, "err", err)
		return runeproto.ResultFrame(f.Echo, nil, Errorf(CodeInternal, "存消息失败"))
	}
	return runeproto.ResultFrame(f.Echo, runeproto.IngestResult{ID: saved.ID, Duplicate: dup}, nil)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// grant 让接入端在接下来 10 分钟里可以下载这些文件，发消息时要用。
func (c *adapterConn) grant(ids []string) {
	c.gmu.Lock()
	defer c.gmu.Unlock()
	now := time.Now()
	for id, exp := range c.granted {
		if now.After(exp) {
			delete(c.granted, id)
		}
	}
	for _, id := range ids {
		c.granted[id] = now.Add(10 * time.Minute)
	}
}

func (c *adapterConn) canRead(id string) bool {
	c.gmu.Lock()
	defer c.gmu.Unlock()
	exp, ok := c.granted[id]
	return ok && time.Now().Before(exp)
}

// remoteSender 把发消息转给接入端去做。
type remoteSender struct {
	h *Hub
	c *adapterConn
}

func (s *remoteSender) Send(ctx context.Context, m OutMessage) (string, error) {
	var ids []string
	for id := range m.Files {
		ids = append(ids, id)
	}
	s.c.grant(ids)
	echo := "ford-" + strconv.FormatInt(s.c.echo.Add(1), 10)
	ch := make(chan runeproto.Frame, 1)
	s.c.pending.Store(echo, ch)
	defer s.c.pending.Delete(echo)
	f, err := runeproto.ActionFrame(echo, runeproto.ActionSendMessage, m.SendMessageParams)
	if err != nil {
		return "", err
	}
	if err := s.c.write(ctx, f); err != nil {
		return "", Errorf(CodeOffline, "发给接入端 %s 失败: %v", s.c.cfg.name, err)
	}
	select {
	case res := <-ch:
		if !res.OK {
			return "", &Error{Code: res.Code, Msg: res.ErrorMsg}
		}
		var r runeproto.SendMessageResult
		if err := json.Unmarshal(res.Data, &r); err != nil || r.MessageID == "" {
			return "", Errorf(CodeInternal, "接入端 %s 回的结果里没有 message_id", s.c.cfg.name)
		}
		return r.MessageID, nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", Errorf(CodeTimeout, "等接入端 %s 回复超时", s.c.cfg.name)
		}
		return "", ctx.Err()
	}
}

// principal 是 HTTP 文件接口的调用方：一个 bot 或一个接入端。
type principal struct {
	bot     string
	adapter *adapterCfg
}

func (p principal) owner() string {
	if p.adapter != nil {
		return p.adapter.owner()
	}
	return p.bot
}

func (h *Hub) principalByToken(token string) (principal, bool) {
	if token == "" {
		return principal{}, false
	}
	if name := h.BotByToken(token); name != "" {
		return principal{bot: name}, true
	}
	if a := h.adapterByToken(token); a != nil {
		return principal{adapter: a}, true
	}
	return principal{}, false
}

// adapterCanReadFile：接入端能下载自己传的文件，以及 Ford 让它发的消息里带的文件。
func (h *Hub) adapterCanReadFile(ctx context.Context, a *adapterCfg, id string) (store.FileRecord, error) {
	rec, err := h.Store.File(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return rec, Errorf(CodeNotFound, "文件 %s 不存在", id)
	} else if err != nil {
		return rec, err
	}
	if rec.Owner == a.owner() {
		return rec, nil
	}
	h.mu.Lock()
	c := h.aconns[a.name]
	h.mu.Unlock()
	if c != nil && c.canRead(id) {
		return rec, nil
	}
	return rec, Errorf(CodeForbidden, "这个接入端不能取文件 %s", id)
}
