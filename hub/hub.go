// Package hub 是 Ford 的中间层：收平台消息、按路由分给 bot、存库、补推，执行 bot 发来的动作。
package hub

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	runeproto "github.com/Rivermooter/Rune/runeproto"

	"github.com/Rivermooter/Ford/config"
	"github.com/Rivermooter/Ford/files"
	"github.com/Rivermooter/Ford/internal/ulid"
	"github.com/Rivermooter/Ford/store"
)

// OutMessage 是交给平台去发的一条消息，Ford 已经替平台查好了引用和文件。
type OutMessage struct {
	runeproto.SendMessageParams
	// ReplyToPlatformID 是被回复的那条在平台上的消息 id；没有回复时为空。
	ReplyToPlatformID string
	// Files 是 parts 里引用到的文件，按 id 索引。
	Files map[string]store.FileRecord
}

// Sender 是一个平台账号的发消息能力，由各平台的适配器实现。
type Sender interface {
	// Send 发一条消息，返回平台的消息 id。失败时最好返回 *Error，带上合适的错误码。
	Send(ctx context.Context, m OutMessage) (string, error)
}

// Hub 是 Ford 的核心。
type Hub struct {
	Store  *store.Store
	Files  *files.Dir
	Logger *slog.Logger

	// ReplayWindow 是一个 bot 最多有多少条推了还没确认，默认 256。
	ReplayWindow int64

	mu      sync.Mutex
	bots    map[string]*bot
	senders map[string]Sender
	conns   map[string]*conn
}

type bot struct {
	name   string
	token  string
	routes []route
	notify chan struct{}
}

type route struct {
	platform string
	accounts map[string]bool // 空表示所有号
	chats    []chatPattern   // 空表示所有聊天
}

type chatPattern struct{ chatType, chatID string }

// New 按配置建一个 Hub。bot 的 token 从环境变量里取。
func New(cfg *config.Config, st *store.Store, fd *files.Dir, logger *slog.Logger) (*Hub, error) {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Hub{Store: st, Files: fd, Logger: logger, bots: map[string]*bot{},
		senders: map[string]Sender{}, conns: map[string]*conn{}}
	tokens := map[string]string{}
	for _, b := range cfg.Bots {
		tok, err := config.Token(b.TokenEnv)
		if err != nil {
			return nil, fmt.Errorf("bot %s: %w", b.Name, err)
		}
		if other, dup := tokens[tok]; dup {
			return nil, fmt.Errorf("bot %s 和 %s 用了同一个 token", b.Name, other)
		}
		tokens[tok] = b.Name
		if err := h.AddBot(b.Name, tok, b.Routes); err != nil {
			return nil, err
		}
	}
	return h, nil
}

// AddBot 加一个 bot。测试和嵌入使用时可以不走配置文件。
func (h *Hub) AddBot(name, token string, routes []config.Route) error {
	if len(token) < 8 {
		return fmt.Errorf("bot %s 的 token 太短，至少 8 个字符", name)
	}
	b := &bot{name: name, token: token, notify: make(chan struct{}, 1)}
	for _, r := range routes {
		rt := route{platform: r.Platform}
		if len(r.Accounts) > 0 {
			rt.accounts = map[string]bool{}
			for _, a := range r.Accounts {
				rt.accounts[a] = true
			}
		}
		for _, c := range r.Chats {
			t, id, err := config.ParseChat(c)
			if err != nil {
				return fmt.Errorf("bot %s: %w", name, err)
			}
			rt.chats = append(rt.chats, chatPattern{t, id})
		}
		b.routes = append(b.routes, rt)
	}
	h.mu.Lock()
	h.bots[name] = b
	h.mu.Unlock()
	return nil
}

// Register 登记一个平台账号的发消息能力；适配器连上时调用，断开时传 nil。
func (h *Hub) Register(platform, account string, s Sender) {
	h.mu.Lock()
	defer h.mu.Unlock()
	key := platform + "/" + account
	if s == nil {
		delete(h.senders, key)
	} else {
		h.senders[key] = s
	}
}

func (h *Hub) sender(platform, account string) Sender {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.senders[platform+"/"+account]
}

func (b *bot) allows(platform, account, chatType, chatID string) bool {
	for _, r := range b.routes {
		if r.platform != "" && r.platform != platform {
			continue
		}
		if r.accounts != nil && !r.accounts[account] {
			continue
		}
		if len(r.chats) == 0 {
			return true
		}
		for _, c := range r.chats {
			if (c.chatType == "*" || c.chatType == chatType) && (c.chatID == "*" || c.chatID == chatID) {
				return true
			}
		}
	}
	return false
}

func (h *Hub) botByToken(token string) *bot {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, b := range h.bots {
		if subtle.ConstantTimeCompare([]byte(b.token), []byte(token)) == 1 {
			return b
		}
	}
	return nil
}

// BotByToken 返回 token 对应的 bot 名字，不认识时返回空。
func (h *Hub) BotByToken(token string) string {
	if b := h.botByToken(token); b != nil {
		return b.name
	}
	return ""
}

// Ingest 收下一条平台消息：补上 id 和时间、存库、分给路由命中的 bot 并通知推送。
// 重复的平台消息直接忽略。
func (h *Hub) Ingest(ctx context.Context, m runeproto.Message) (runeproto.Message, error) {
	if m.ID == "" {
		m.ID = ulid.New()
	}
	if m.Type == "" {
		m.Type = runeproto.TypeMessageCreated
	}
	if m.Time == 0 {
		m.Time = time.Now().UnixMilli()
	}
	if m.Parts == nil {
		m.Parts = []runeproto.Part{}
	}
	if m.Text == "" {
		m.Text = RenderText(m.Parts)
	}
	h.mu.Lock()
	var targets []*bot
	var names []string
	for _, b := range h.bots {
		if b.allows(m.Platform, m.Account, m.ChatType, m.ChatID) {
			targets = append(targets, b)
			names = append(names, b.name)
		}
	}
	h.mu.Unlock()
	isNew, _, err := h.Store.AddMessage(ctx, m, false, names)
	if err != nil {
		return m, err
	}
	if !isNew {
		h.Logger.Debug("重复的平台消息，忽略", "platform", m.Platform, "message_id", m.MessageID)
		return m, nil
	}
	for _, b := range targets {
		select {
		case b.notify <- struct{}{}:
		default:
		}
	}
	h.Logger.Info("收到消息", "platform", m.Platform, "account", m.Account, "chat", m.ChatType+":"+m.ChatID,
		"sender", m.SenderID, "bots", strings.Join(names, ","))
	return m, nil
}

// Prune 定期清理过期数据，直到 ctx 结束。
func (h *Hub) Prune(ctx context.Context, replay, keep time.Duration, removeFile func(string) error) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		paths, err := h.Store.Prune(ctx, replay, keep)
		if err != nil {
			h.Logger.Error("清理过期数据失败", "err", err)
		}
		for _, p := range paths {
			if err := removeFile(p); err != nil {
				h.Logger.Warn("删文件失败", "path", p, "err", err)
			}
		}
		if len(paths) > 0 {
			h.Logger.Info("清理了过期文件", "count", len(paths))
		}
		select {
		case <-t.C:
		case <-ctx.Done():
			return
		}
	}
}
