// fakeqq 假装是一个 OneBot 实现（比如 NapCat），用反向 WebSocket 连 Ford。
// 在终端里打字就是群里有人发消息；Ford 让它发的消息会打印出来。
//
//	go run ./cmd/fakeqq -url ws://127.0.0.1:8766/onebot/main -self 20000 -group 100
//
// 以 "@ " 开头的行会 @ 机器人。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

func main() {
	url := flag.String("url", "ws://127.0.0.1:8766/onebot/main", "ford-onebot 给这个 QQ 号开的地址")
	token := flag.String("token", os.Getenv("FAKEQQ_TOKEN"), "access_token")
	self := flag.Int64("self", 20000, "机器人自己的 QQ 号")
	group := flag.Int64("group", 100, "群号")
	user := flag.Int64("user", 10001, "发消息的人的 QQ 号")
	name := flag.String("name", "小明", "发消息的人的名字")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	hdr := http.Header{}
	hdr.Set("X-Self-ID", fmt.Sprint(*self))
	hdr.Set("X-Client-Role", "Universal")
	if *token != "" {
		hdr.Set("Authorization", "Bearer "+*token)
	}
	ws, _, err := websocket.Dial(ctx, *url, &websocket.DialOptions{HTTPHeader: hdr})
	if err != nil {
		fmt.Fprintln(os.Stderr, "连不上 Ford:", err)
		os.Exit(1)
	}
	defer ws.CloseNow()
	ws.SetReadLimit(64 << 20)

	send := func(v any) {
		b, _ := json.Marshal(v)
		if err := ws.Write(ctx, websocket.MessageText, b); err != nil {
			fmt.Fprintln(os.Stderr, "发不出去:", err)
		}
	}
	send(map[string]any{"time": time.Now().Unix(), "self_id": *self, "post_type": "meta_event", "meta_event_type": "lifecycle", "sub_type": "connect"})
	fmt.Printf("已连上 Ford。在群 %d 里以 %s(%d) 的身份说话：\n", *group, *name, *user)

	var nextID atomic.Int64
	nextID.Store(time.Now().Unix() % 100000 * 10)

	go func() {
		for {
			_, b, err := ws.Read(ctx)
			if err != nil {
				fmt.Fprintln(os.Stderr, "连接断了:", err)
				stop()
				return
			}
			var call struct {
				Action string          `json:"action"`
				Params json.RawMessage `json:"params"`
				Echo   json.RawMessage `json:"echo"`
			}
			if json.Unmarshal(b, &call) != nil || call.Action == "" {
				continue
			}
			var p struct {
				GroupID int64 `json:"group_id"`
				UserID  int64 `json:"user_id"`
				Message []struct {
					Type string         `json:"type"`
					Data map[string]any `json:"data"`
				} `json:"message"`
			}
			json.Unmarshal(call.Params, &p)
			var sb strings.Builder
			for _, s := range p.Message {
				switch s.Type {
				case "text":
					sb.WriteString(fmt.Sprint(s.Data["text"]))
				case "at":
					sb.WriteString("@" + fmt.Sprint(s.Data["qq"]) + " ")
				case "reply":
					sb.WriteString("[回复 " + fmt.Sprint(s.Data["id"]) + "] ")
				default:
					sb.WriteString("[" + s.Type + "]")
				}
			}
			target := p.GroupID
			if target == 0 {
				target = p.UserID
			}
			id := nextID.Add(1)
			fmt.Printf("[机器人 → %s %d] %s\n", call.Action, target, sb.String())
			send(map[string]any{"status": "ok", "retcode": 0, "data": map[string]any{"message_id": id}, "echo": call.Echo})
		}
	}()

	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case line, ok := <-lines:
			if !ok {
				<-ctx.Done() // 输入结束后继续收机器人的回复，直到 Ctrl-C
				return
			}
			if strings.TrimSpace(line) == "" {
				continue
			}
			var segs []map[string]any
			if rest, ok := strings.CutPrefix(line, "@ "); ok {
				segs = append(segs, map[string]any{"type": "at", "data": map[string]any{"qq": fmt.Sprint(*self)}})
				line = " " + rest
			}
			segs = append(segs, map[string]any{"type": "text", "data": map[string]any{"text": line}})
			send(map[string]any{
				"time": time.Now().Unix(), "self_id": *self, "post_type": "message", "message_type": "group",
				"sub_type": "normal", "message_id": nextID.Add(1), "group_id": *group, "user_id": *user,
				"message": segs, "sender": map[string]any{"nickname": *name},
			})
		}
	}
}
