package hub

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	runeproto "github.com/Rivermooter/Rune/runeproto"

	"github.com/Rivermooter/Ford/internal/ulid"
	"github.com/Rivermooter/Ford/store"
)

// 正在执行的动作，按 bot+echo 记着，防止同一个 echo 同时执行两次。
var running sync.Map // key -> chan struct{}

// Do 执行一个动作，返回要回给 bot 的 result 帧。
// echo 是幂等键：24 小时内同一个 bot 用同一个 echo 再发，直接返回上次的结果。
// 可以重试的失败不记下来，重发时会真的再做一次。
func (h *Hub) Do(ctx context.Context, botName, echo, action string, params json.RawMessage) runeproto.Frame {
	if echo == "" || action == "search_messages" {
		return h.do(ctx, botName, echo, action, params)
	}
	key := botName + "\x00" + echo
	for {
		done := make(chan struct{})
		prev, loaded := running.LoadOrStore(key, done)
		if !loaded {
			break
		}
		select {
		case <-prev.(chan struct{}):
		case <-ctx.Done():
			return resultFrame(echo, nil, Errorf(CodeInternal, "连接已断开"))
		}
	}
	defer func() {
		if ch, ok := running.LoadAndDelete(key); ok {
			close(ch.(chan struct{}))
		}
	}()

	if saved, err := h.Store.ActionResult(ctx, botName, echo); err != nil {
		return resultFrame(echo, nil, AsError(err))
	} else if saved != nil {
		var f runeproto.Frame
		if json.Unmarshal(saved, &f) == nil {
			return f
		}
	}
	f := h.do(ctx, botName, echo, action, params)
	if f.OK || !runeproto.Retryable(f.Code) {
		b, _ := json.Marshal(f)
		if err := h.Store.SaveAction(context.WithoutCancel(ctx), botName, echo, b); err != nil {
			h.Logger.Error("记动作结果失败", "bot", botName, "echo", echo, "err", err)
		}
	}
	return f
}

func resultFrame(echo string, data any, err *Error) runeproto.Frame {
	if err != nil {
		return runeproto.ResultFrame(echo, nil, err)
	}
	return runeproto.ResultFrame(echo, data, nil)
}

func (h *Hub) do(ctx context.Context, botName, echo, action string, params json.RawMessage) runeproto.Frame {
	h.mu.Lock()
	b := h.bots[botName]
	h.mu.Unlock()
	if b == nil {
		return resultFrame(echo, nil, Errorf(CodeForbidden, "不认识的 bot"))
	}
	var (
		data any
		err  error
	)
	switch action {
	case "search_messages":
		var p store.SearchParams
		if err = decode(params, &p); err == nil {
			data, err = h.searchMessages(ctx, b, p)
		}
	case runeproto.ActionSendMessage:
		var p runeproto.SendMessageParams
		if err = decode(params, &p); err == nil {
			data, err = h.sendMessage(ctx, b, p)
		}
	case runeproto.ActionGetMessage:
		var p runeproto.GetMessageParams
		if err = decode(params, &p); err == nil {
			data, err = h.getMessage(ctx, b, p)
		}
	case runeproto.ActionGetHistory:
		var p runeproto.GetHistoryParams
		if err = decode(params, &p); err == nil {
			data, err = h.getHistory(ctx, b, p)
		}
	case runeproto.ActionUploadFile, runeproto.ActionGetFile:
		err = Errorf(CodeUnknownAction, "%s 走 HTTP：POST /v1/files、GET /v1/files/{id}", action)
	default:
		err = Errorf(CodeUnknownAction, "不认识的动作 %q", action)
	}
	if err != nil {
		e := AsError(err)
		if e.Code == CodeInternal {
			h.Logger.Error("动作出错", "bot", botName, "action", action, "err", err)
		}
		return resultFrame(echo, nil, e)
	}
	return resultFrame(echo, data, nil)
}

func (h *Hub) searchMessages(ctx context.Context, b *bot, p store.SearchParams) (any, error) {
	if p.Platform == "" || p.Account == "" || p.ChatType == "" || p.ChatID == "" {
		return nil, Errorf(CodeBadParams, "必须指定完整会话地址")
	}
	if !b.allows(chatAddr{p.Platform, p.Account, p.ChatType, p.ChatID, p.ChatParent}) {
		return nil, Errorf(CodeForbidden, "不允许查询这个会话")
	}
	if p.Since < 0 || p.Until < 0 || (p.Until != 0 && p.Since >= p.Until) || p.Limit < 0 || len(p.Query) > 1024 || len(strings.Fields(p.Query)) > 16 || strings.ContainsRune(p.Query, 0) {
		return nil, Errorf(CodeBadParams, "时间、条数或关键词不合法")
	}
	if p.Limit == 0 {
		p.Limit = 20
	}
	p.Limit = min(p.Limit, 100)
	return h.Store.Search(ctx, p)
}

func decode(raw json.RawMessage, v any) error {
	if len(raw) == 0 {
		return Errorf(CodeBadParams, "缺少 params")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return Errorf(CodeBadParams, "params 解不开: %v", err)
	}
	return nil
}

func (h *Hub) sendMessage(ctx context.Context, b *bot, p runeproto.SendMessageParams) (any, error) {
	if p.Platform == "" || p.Account == "" || p.ChatType == "" || p.ChatID == "" {
		return nil, Errorf(CodeBadParams, "platform、account、chat_type、chat_id 都要填")
	}
	if len(p.Parts) == 0 {
		return nil, Errorf(CodeBadParams, "parts 不能为空")
	}
	p.ReplyToMessageID = "" // 只认 Ford 自己查出来的
	if p.ChatParent == "" {
		// bot 没带上一层空间时，按这个聊天以前的消息补上
		if parent, err := h.Store.ChatParent(ctx, p.Platform, p.Account, p.ChatType, p.ChatID); err == nil {
			p.ChatParent = parent
		}
	}
	if !b.allows(chatAddr{p.Platform, p.Account, p.ChatType, p.ChatID, p.ChatParent}) {
		return nil, Errorf(CodeForbidden, "路由不让这个 bot 往 %s:%s 发消息", p.ChatType, p.ChatID)
	}
	if p.ReplyTo != "" {
		ref, err := h.Store.Message(ctx, p.ReplyTo)
		if errors.Is(err, store.ErrNotFound) {
			return nil, Errorf(CodeNotFound, "要回复的消息 %s 不存在", p.ReplyTo)
		} else if err != nil {
			return nil, err
		}
		if ref.Platform != p.Platform || ref.Account != p.Account || ref.ChatID != p.ChatID {
			return nil, Errorf(CodeBadParams, "要回复的消息不在这个聊天里")
		}
		p.ReplyToMessageID = ref.MessageID
	}
	out := OutMessage{SendMessageParams: p, Files: map[string]store.FileRecord{}}
	for i, part := range p.Parts {
		switch part.Type {
		case runeproto.PartText, runeproto.PartMention, runeproto.PartFace:
		case runeproto.PartImage, runeproto.PartVoice, runeproto.PartVideo, runeproto.PartFile:
			if part.File == nil || part.File.ID == "" {
				return nil, Errorf(CodeBadParams, "第 %d 段是 %s，要带 file.id（先 POST /v1/files 上传）", i+1, part.Type)
			}
			rec, err := h.canReadFile(ctx, b.name, part.File.ID)
			if err != nil {
				return nil, err
			}
			out.Files[rec.ID] = rec
			p.Parts[i].File = &rec.File // 发给平台、存库时都带上完整的文件信息
		default:
			return nil, Errorf(CodeBadParams, "第 %d 段的类型 %q 不能发", i+1, part.Type)
		}
	}
	s := h.sender(p.Platform, p.Account)
	if s == nil {
		return nil, Errorf(CodeOffline, "%s 号 %s 现在没连着 Ford", p.Platform, p.Account)
	}
	sctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	platformID, err := s.Send(sctx, out)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, Errorf(CodeTimeout, "等平台回复超时")
		}
		return nil, err
	}

	// 把发出去的这条也存下来，get_history 能看到 bot 自己说过的话
	m := runeproto.Message{
		ID: ulid.New(), Type: runeproto.TypeMessageCreated, Time: time.Now().UnixMilli(),
		Platform: p.Platform, Account: p.Account, ChatType: p.ChatType, ChatID: p.ChatID, ChatParent: p.ChatParent,
		SenderID: p.Account, SenderName: b.name, MessageID: platformID, ReplyTo: p.ReplyTo, ReplyToMessageID: p.ReplyToMessageID,
		Parts: p.Parts, Text: RenderText(p.Parts),
	}
	for _, part := range p.Parts {
		if part.Type == runeproto.PartMention {
			m.Mentions = append(m.Mentions, part.UserID)
		}
	}
	if _, _, err := h.Store.AddMessage(context.WithoutCancel(ctx), m, true, nil); err != nil {
		h.Logger.Error("记发出的消息失败", "err", err)
	}
	h.Logger.Info("发出消息", "bot", b.name, "account", p.Account, "chat", p.ChatType+":"+p.ChatID, "message_id", platformID)
	return runeproto.SendMessageResult{ID: m.ID, MessageID: platformID}, nil
}

func (h *Hub) getMessage(ctx context.Context, b *bot, p runeproto.GetMessageParams) (any, error) {
	if p.ID == "" {
		return nil, Errorf(CodeBadParams, "要填 id")
	}
	m, err := h.Store.Message(ctx, p.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, Errorf(CodeNotFound, "消息 %s 不存在", p.ID)
	} else if err != nil {
		return nil, err
	}
	if !b.allows(addrOf(m)) {
		return nil, Errorf(CodeForbidden, "这条消息所在的聊天不归这个 bot")
	}
	return m.ForBot(0), nil
}

func (h *Hub) getHistory(ctx context.Context, b *bot, p runeproto.GetHistoryParams) (any, error) {
	if p.ChatID == "" {
		return nil, Errorf(CodeBadParams, "要填 chat_id")
	}
	if p.Limit <= 0 {
		p.Limit = 20
	}
	p.Limit = min(p.Limit, 100)
	chats, err := h.Store.ChatsByID(ctx, p.ChatID)
	if err != nil {
		return nil, err
	}
	var allowed []store.Chat
	for _, c := range chats {
		if b.allows(chatAddr{c.Platform, c.Account, c.ChatType, c.ChatID, c.ChatParent}) {
			allowed = append(allowed, c)
		}
	}
	if len(allowed) == 0 {
		return []runeproto.Message{}, nil
	}
	msgs, err := h.Store.History(ctx, allowed, p.BeforeID, p.Limit)
	if err != nil {
		return nil, err
	}
	out := make([]runeproto.Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, m.ForBot(0))
	}
	return out, nil
}

// canReadFile 判断 bot 能不能用这个文件：自己上传的，或者推给过它的消息里的。
func (h *Hub) canReadFile(ctx context.Context, botName, id string) (store.FileRecord, error) {
	rec, err := h.Store.File(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return rec, Errorf(CodeNotFound, "文件 %s 不存在", id)
	} else if err != nil {
		return rec, err
	}
	if rec.Owner == botName {
		return rec, nil
	}
	if rec.MsgID != "" {
		ok, err := h.Store.BotSawMessage(ctx, botName, rec.MsgID)
		if err != nil {
			return rec, err
		}
		if ok {
			return rec, nil
		}
		// 补推期过了的老消息：看路由还让不让看那个聊天
		if m, err := h.Store.Message(ctx, rec.MsgID); err == nil {
			h.mu.Lock()
			b := h.bots[botName]
			h.mu.Unlock()
			if b != nil && b.allows(addrOf(m)) {
				return rec, nil
			}
		}
	}
	return rec, Errorf(CodeForbidden, "这个 bot 不能用文件 %s", id)
}

// bearer 从 Authorization 头里取 token。
func bearer(v string) string {
	if t, ok := strings.CutPrefix(v, "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	return ""
}
