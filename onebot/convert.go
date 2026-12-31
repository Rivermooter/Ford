package onebot

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	runeproto "github.com/Rivermooter/Rune/runeproto"

	"github.com/Rivermooter/Ford/adapter"
)

// Platform 是 Rune 里 QQ 的平台名。
const Platform = "qq"

// Event 是 OneBot v11 上报的事件里用得到的字段。
type Event struct {
	Time        int64           `json:"time"`
	SelfID      json.Number     `json:"self_id"`
	PostType    string          `json:"post_type"`
	MessageType string          `json:"message_type"`
	SubType     string          `json:"sub_type"`
	MessageID   json.Number     `json:"message_id"`
	UserID      json.Number     `json:"user_id"`
	GroupID     json.Number     `json:"group_id"`
	Message     json.RawMessage `json:"message"`
	RawMessage  string          `json:"raw_message"`
	Sender      struct {
		Nickname string `json:"nickname"`
		Card     string `json:"card"`
	} `json:"sender"`
	MetaEventType string `json:"meta_event_type"`
	NoticeType    string `json:"notice_type"`
}

// UploadFunc 把一个文件传给 Ford，返回 Rune 的 file 对象。adapter.Client.Upload 就是一个。
type UploadFunc func(ctx context.Context, kind, name, mime string, r io.Reader) (runeproto.File, error)

// Converter 把 OneBot 消息事件换成 Rune 消息：下载媒体传给 Ford、把 @ 和回复换成 Rune 的写法。
type Converter struct {
	Account    string
	SelfID     string
	Upload     UploadFunc   // 为空时媒体只留文字占位
	HTTP       *http.Client // 下载媒体用，默认 2 分钟超时
	MaxSize    int64        // 单个媒体上限，默认 100 MB；超过的不下载
	AllowLocal bool         // 允许读 file:// 和本地路径（OneBot 实现和接入端在同一台机器时）
}

// Convert 转换一条消息事件。返回 ok=false 表示这种消息不收（比如频道消息）。
func (c *Converter) Convert(ctx context.Context, raw []byte, ev Event) (runeproto.Message, bool, error) {
	m := runeproto.Message{
		Type:      runeproto.TypeMessageCreated,
		Time:      ev.Time * 1000,
		Platform:  Platform,
		Account:   c.Account,
		SenderID:  ev.UserID.String(),
		MessageID: ev.MessageID.String(),
		Raw:       json.RawMessage(raw),
	}
	if m.Time == 0 {
		m.Time = time.Now().UnixMilli()
	}
	switch ev.MessageType {
	case "group":
		m.ChatType, m.ChatID = runeproto.ChatGroup, ev.GroupID.String()
	case "private":
		m.ChatType, m.ChatID = runeproto.ChatPrivate, ev.UserID.String()
	default:
		return m, false, nil
	}
	m.SenderName = ev.Sender.Card
	if m.SenderName == "" {
		m.SenderName = ev.Sender.Nickname
	}
	segs, err := ParseMessage(ev.Message)
	if err != nil || (len(segs) == 0 && ev.RawMessage != "") {
		segs = ParseCQ(ev.RawMessage)
	}
	self := c.SelfID
	if self == "" {
		self = ev.SelfID.String()
	}
	for _, s := range segs {
		switch s.Type {
		case "text":
			if t := s.Str("text"); t != "" {
				m.Parts = append(m.Parts, runeproto.Part{Type: runeproto.PartText, Text: t})
			}
		case "at":
			qq := s.Str("qq")
			p := runeproto.Part{Type: runeproto.PartMention, UserID: qq}
			switch {
			case qq == "all":
				p.Text = "@全体成员"
			case qq == self:
				p.UserID = c.Account
				m.MentionedMe = true
			}
			if p.Text == "" {
				if name := s.Str("name"); name != "" {
					p.Text = "@" + strings.TrimPrefix(name, "@")
				} else {
					p.Text = "@" + qq
				}
			}
			m.Mentions = append(m.Mentions, p.UserID)
			m.Parts = append(m.Parts, p)
		case "reply":
			m.ReplyToMessageID = s.Str("id") // Ford 会换成它自己的 id 填进 reply_to
		case "face":
			m.Parts = append(m.Parts, runeproto.Part{Type: runeproto.PartFace, Text: "[表情:" + s.Str("id") + "]"})
		case "mface":
			m.Parts = append(m.Parts, runeproto.Part{Type: runeproto.PartFace, Text: "[表情:" + orDefault(s.Str("summary"), "动画表情") + "]"})
		case "image":
			m.Parts = append(m.Parts, c.media(ctx, s, runeproto.PartImage, "图片"))
		case "record":
			m.Parts = append(m.Parts, c.media(ctx, s, runeproto.PartVoice, "语音"))
		case "video":
			m.Parts = append(m.Parts, c.media(ctx, s, runeproto.PartVideo, "视频"))
		case "file":
			m.Parts = append(m.Parts, c.media(ctx, s, runeproto.PartFile, "文件"))
		default:
			m.Parts = append(m.Parts, runeproto.Part{Type: runeproto.PartUnsupported, Text: unsupportedText(s)})
		}
	}
	if m.Parts == nil {
		m.Parts = []runeproto.Part{}
	}
	return m, true, nil
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// media 下载一个媒体段传给 Ford。取不到时退成一个文字占位，消息照样收。
func (c *Converter) media(ctx context.Context, s Segment, kind, label string) runeproto.Part {
	name := s.Str("name")
	if name == "" && kind == runeproto.PartFile {
		name = s.Str("file")
	}
	var src string
	for _, key := range []string{"url", "file", "path"} {
		v := s.Str(key)
		if strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://") || strings.HasPrefix(v, "base64://") ||
			(c.AllowLocal && strings.HasPrefix(v, "file://")) {
			src = v
			break
		}
		if c.AllowLocal && key == "path" && strings.HasPrefix(v, "/") {
			src = "file://" + v
			break
		}
	}
	fallback := runeproto.Part{Type: runeproto.PartUnsupported, Text: "[" + label + "]"}
	if name != "" && kind == runeproto.PartFile {
		fallback.Text = "[文件: " + name + "]"
	}
	if src == "" || c.Upload == nil {
		return fallback
	}
	dctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	r, err := fetch(dctx, c.HTTP, src, c.AllowLocal, c.maxSize())
	if errors.Is(err, adapter.ErrTooLarge) {
		fallback.Text = "[" + label + "：太大，没有保存]"
		return fallback
	}
	if err != nil {
		return fallback
	}
	defer r.Close()
	f, err := c.Upload(dctx, kind, name, "", io.LimitReader(r, c.maxSize()+1))
	if err != nil {
		if errors.Is(err, adapter.ErrTooLarge) {
			fallback.Text = "[" + label + "：太大，没有保存]"
		}
		return fallback
	}
	return runeproto.Part{Type: kind, File: &f}
}

func (c *Converter) maxSize() int64 {
	if c.MaxSize <= 0 {
		return 100 << 20
	}
	return c.MaxSize
}

func unsupportedText(s Segment) string {
	switch s.Type {
	case "forward", "node":
		return "[合并转发]"
	case "json":
		var card struct {
			Prompt string `json:"prompt"`
		}
		if json.Unmarshal([]byte(s.Str("data")), &card) == nil && card.Prompt != "" {
			return "[卡片: " + card.Prompt + "]"
		}
		return "[卡片消息]"
	case "xml":
		return "[卡片消息]"
	case "poke":
		return "[戳一戳]"
	case "dice":
		return "[骰子: " + s.Str("result") + "]"
	case "rps":
		return "[猜拳]"
	case "share":
		return "[分享: " + s.Str("title") + "]"
	case "location":
		return "[位置: " + s.Str("title") + "]"
	case "music":
		return "[音乐]"
	case "contact":
		return "[推荐联系人]"
	case "markdown":
		return "[Markdown 消息]"
	default:
		return "[" + s.Type + "]"
	}
}

// toSegments 把要发的 Rune 消息换成 OneBot 消息段。媒体用 base64:// 直接带上，不需要两边共享目录。
// read 按 file id 取文件内容（从 Ford 下载）。
func toSegments(m runeproto.SendMessageParams, account string, read func(id string) ([]byte, error)) ([]Segment, error) {
	var segs []Segment
	if m.ReplyToMessageID != "" {
		segs = append(segs, Segment{Type: "reply", Data: map[string]any{"id": m.ReplyToMessageID}})
	}
	for _, p := range m.Parts {
		switch p.Type {
		case runeproto.PartText:
			segs = append(segs, Segment{Type: "text", Data: map[string]any{"text": p.Text}})
		case runeproto.PartMention:
			if p.UserID == account {
				continue // @ 自己没有意义
			}
			if p.UserID != "all" {
				if _, err := strconv.ParseInt(p.UserID, 10, 64); err != nil {
					return nil, runeproto.Errorf(runeproto.CodeBadParams, "QQ 的 @ 要填 QQ 号或 all，收到 %q", p.UserID)
				}
			}
			segs = append(segs, Segment{Type: "at", Data: map[string]any{"qq": p.UserID}})
		case runeproto.PartFace:
			if id, ok := faceID(p.Text); ok {
				segs = append(segs, Segment{Type: "face", Data: map[string]any{"id": id}})
			} else {
				segs = append(segs, Segment{Type: "text", Data: map[string]any{"text": p.Text}})
			}
		case runeproto.PartImage, runeproto.PartVoice, runeproto.PartVideo:
			if p.File == nil {
				return nil, runeproto.Errorf(runeproto.CodeBadParams, "%s 段没有 file", p.Type)
			}
			b, err := read(p.File.ID)
			if err != nil {
				return nil, runeproto.Errorf(runeproto.CodeNotFound, "文件 %s 读不了: %v", p.File.ID, err)
			}
			typ := map[string]string{runeproto.PartImage: "image", runeproto.PartVoice: "record", runeproto.PartVideo: "video"}[p.Type]
			segs = append(segs, Segment{Type: typ, Data: map[string]any{"file": "base64://" + b64(b)}})
		case runeproto.PartFile:
			return nil, runeproto.Errorf(runeproto.CodeUnsupported, "QQ 这边暂时只能发文字、@、表情、图片、语音、视频，文件还不行")
		default:
			return nil, runeproto.Errorf(runeproto.CodeBadParams, "不能发 %s 类型的段", p.Type)
		}
	}
	return segs, nil
}

func faceID(text string) (string, bool) {
	t := strings.TrimSuffix(strings.TrimPrefix(text, "[表情:"), "]")
	if _, err := strconv.Atoi(t); err == nil {
		return t, true
	}
	return "", false
}
