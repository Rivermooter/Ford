package hub

import (
	"strings"

	runeproto "github.com/Rivermooter/Rune/runeproto"
)

// RenderText 把消息段拼成一整段纯文本：图片、语音等写成占位，语音有转写时直接用转写。
func RenderText(parts []runeproto.Part) string {
	var b strings.Builder
	// add 接上一段；和前面的内容之间没有空白时补一个空格
	add := func(s string) {
		if s == "" {
			return
		}
		if b.Len() > 0 {
			last := b.String()[b.Len()-1]
			if last != ' ' && last != '\n' && s[0] != ' ' && s[0] != '\n' {
				b.WriteByte(' ')
			}
		}
		b.WriteString(s)
	}
	for i, p := range parts {
		switch p.Type {
		case runeproto.PartText:
			if i > 0 && parts[i-1].Type == runeproto.PartText {
				b.WriteString(p.Text) // 相邻的文字段直接接上
			} else {
				add(p.Text)
			}
		case runeproto.PartMention:
			name := p.Text
			if name == "" {
				name = "@" + p.UserID
			}
			add(name)
		case runeproto.PartImage:
			add(placeholder("图片", p.File, ""))
		case runeproto.PartVoice:
			add(placeholder("语音", p.File, transcript(p.File)))
		case runeproto.PartVideo:
			add(placeholder("视频", p.File, transcript(p.File)))
		case runeproto.PartFile:
			name := ""
			if p.File != nil {
				name = p.File.Name
			}
			add(placeholder("文件", nil, name))
		case runeproto.PartFace, runeproto.PartUnsupported:
			add(p.Text)
		}
	}
	return strings.TrimSpace(b.String())
}

func transcript(f *runeproto.File) string {
	if f == nil {
		return ""
	}
	return f.Transcript
}

func placeholder(kind string, f *runeproto.File, detail string) string {
	if detail == "" && f != nil && f.Caption != "" {
		detail = f.Caption
	}
	if detail == "" {
		return "[" + kind + "]"
	}
	return "[" + kind + ": " + detail + "]"
}
