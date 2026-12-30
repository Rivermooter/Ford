package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	runeproto "github.com/Rivermooter/Rune/runeproto"
)

// conn 是一个 bot 的 WebSocket 连接。同一个 bot 新连上来时，旧连接会被踢掉。
type conn struct {
	bot    *bot
	ws     *websocket.Conn
	cancel context.CancelCauseFunc
	wmu    sync.Mutex
	acked  chan struct{} // 收到 ack 时通知推送循环
}

func (c *conn) write(ctx context.Context, f runeproto.Frame) error {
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

func readFrame(ctx context.Context, ws *websocket.Conn) (runeproto.Frame, error) {
	var f runeproto.Frame
	_, b, err := ws.Read(ctx)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("帧不是合法的 JSON: %w", err)
	}
	return f, nil
}

var errKicked = errors.New("同一个 bot 有新连接，旧连接断开")

// ServeWS 处理 bot 的 WebSocket（/v1/ws）。
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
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
	b := h.botByToken(hello.Token)
	if b == nil {
		h.Logger.Warn("bot 的 token 不对", "remote", r.RemoteAddr)
		ws.Close(4001, "token 不对")
		return
	}

	c := &conn{bot: b, ws: ws, cancel: cancel, acked: make(chan struct{}, 1)}
	h.mu.Lock()
	if old := h.conns[b.name]; old != nil {
		old.cancel(errKicked)
	}
	h.conns[b.name] = c
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		if h.conns[b.name] == c {
			delete(h.conns, b.name)
		}
		h.mu.Unlock()
	}()

	from, resync, err := h.startSeq(ctx, b.name, hello.LastSeq)
	if err != nil {
		h.Logger.Error("算补推起点失败", "bot", b.name, "err", err)
		ws.Close(websocket.StatusInternalError, "Ford 出错")
		return
	}
	if err := c.write(ctx, runeproto.Frame{Op: runeproto.OpReady, FromSeq: from, Resync: resync}); err != nil {
		return
	}
	h.Logger.Info("bot 连上了", "bot", b.name, "last_seq", hello.LastSeq, "from_seq", from, "resync", resync)

	go h.push(ctx, c, from)
	go c.pinger(ctx)
	err = h.readLoop(ctx, c)
	if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
		err = cause
	}
	if errors.Is(err, errKicked) {
		ws.Close(4002, "同一个 bot 有新连接")
	}
	h.Logger.Info("bot 断开了", "bot", b.name, "err", err)
}

// startSeq 根据 bot 报上的 last_seq 算从哪条开始推，以及要不要让 bot 重新同步。
func (h *Hub) startSeq(ctx context.Context, bot string, last int64) (from int64, resync bool, err error) {
	first, next, err := h.Store.SeqRange(ctx, bot)
	if err != nil {
		return 0, false, err
	}
	switch {
	case last >= next:
		// bot 记得的比 Ford 发过的还多：Ford 的库换过了，让 bot 重来
		return firstOr(first, next), true, nil
	case first > 0 && last+1 < first:
		// 断开太久，中间有事件已经过了保留期
		return first, true, nil
	default:
		return last + 1, false, nil
	}
}

func firstOr(first, next int64) int64 {
	if first > 0 {
		return first
	}
	return next
}

func (h *Hub) window() int64 {
	if h.ReplayWindow > 0 {
		return h.ReplayWindow
	}
	return 256
}

// push 从 from 开始按顺序推事件；没有新事件就等通知，推得太快就等 ack。
func (h *Hub) push(ctx context.Context, c *conn, from int64) {
	next := from
	for {
		acked, err := h.Store.Acked(ctx, c.bot.name)
		if err != nil {
			c.cancel(err)
			return
		}
		room := h.window() - (next - 1 - acked)
		if room <= 0 {
			select {
			case <-c.acked:
				continue
			case <-time.After(30 * time.Second):
				continue
			case <-ctx.Done():
				return
			}
		}
		events, err := h.Store.Events(ctx, c.bot.name, next, int(min(room, 100)))
		if err != nil {
			if ctx.Err() == nil {
				c.cancel(fmt.Errorf("读事件失败: %w", err))
			}
			return
		}
		for _, e := range events {
			f, err := runeproto.EventFrame(e.Message.ForBot(e.Seq))
			if err != nil {
				c.cancel(err)
				return
			}
			f.Seq = e.Seq
			if err := c.write(ctx, f); err != nil {
				c.cancel(fmt.Errorf("推事件失败: %w", err))
				return
			}
			next = e.Seq + 1
		}
		if len(events) > 0 {
			continue
		}
		select {
		case <-c.bot.notify:
		case <-time.After(30 * time.Second): // 兜底：万一漏了通知
		case <-ctx.Done():
			return
		}
	}
}

func (c *conn) pinger(ctx context.Context) {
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

func (h *Hub) readLoop(ctx context.Context, c *conn) error {
	sem := make(chan struct{}, 16) // 同一个 bot 最多同时做 16 个动作
	for {
		rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		f, err := readFrame(rctx, c.ws)
		cancel()
		if err != nil {
			return err
		}
		switch f.Op {
		case runeproto.OpAck:
			if err := h.Store.Ack(ctx, c.bot.name, f.Seq); err != nil {
				return err
			}
			select {
			case c.acked <- struct{}{}:
			default:
			}
		case runeproto.OpPing:
			if err := c.write(ctx, runeproto.Frame{Op: runeproto.OpPong}); err != nil {
				return err
			}
		case runeproto.OpPong:
		case runeproto.OpAction:
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
			go func() {
				defer func() { <-sem }()
				res := h.Do(ctx, c.bot.name, f.Echo, f.Action, f.Params)
				if err := c.write(ctx, res); err != nil {
					c.cancel(fmt.Errorf("回结果失败: %w", err))
				}
			}()
		default:
			h.Logger.Debug("忽略不认识的帧", "bot", c.bot.name, "op", f.Op)
		}
	}
}
