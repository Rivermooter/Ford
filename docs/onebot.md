# 用 OneBot 接 QQ

Ford 不直接登录 QQ。QQ 号由 OneBot v11 实现（NapCat、Lagrange.OneBot、LLOneBot 等）登录，它用**反向 WebSocket**连到 Ford，事件和接口调用走同一条连接。

## 配置 Ford

```yaml
onebot:
  - account: main           # Rune 里这个号的名字
    self_id: "20000"        # 机器人 QQ 号，可选
    token_env: ONEBOT_TOKEN # access_token 所在的环境变量，可选
```

Ford 会在 `ws://<listen>/onebot/main` 等它连上来。

## 配置 NapCat

在 NapCat 的网络配置里加一个“WebSocket 客户端”（也就是反向 WebSocket）：

| 项 | 填什么 |
| --- | --- |
| URL | `ws://127.0.0.1:8765/onebot/main` |
| 消息格式 | Array |
| Token | 和 `ONEBOT_TOKEN` 一样 |
| 心跳 | 默认即可 |

Lagrange.OneBot 在 `appsettings.json` 的 `Implementations` 里加 `"Type": "ReverseWebSocket"`，`Host`、`Port`、`Suffix` 拼起来是上面的地址，`AccessToken` 同上。

Ford 和 OneBot 不在同一台机器时，Ford 要监听对方能连到的地址；这时一定要设 access_token，最好放在带 TLS 的反向代理后面。

## 收消息

| OneBot 消息段 | 到了 Rune 里 |
| --- | --- |
| text | text |
| at | mention；@ 机器人自己时 `user_id` 换成账号名，并设 `mentioned_me` |
| reply | 消息的 `reply_to`（只认 Ford 存过的消息） |
| face、mface | face，文字是“[表情:id]” |
| image、record、video、file | 下载存进 Ford，变成 image、voice、video、file，带文件 id |
| 合并转发、卡片、戳一戳等 | unsupported，文字是“[合并转发]”这类占位 |

媒体下载失败或超过 `max_file_mb` 时不丢消息，换成文字占位。图片会读出宽高；语音如果机器上有 ffmpeg 且格式能识别，会转成 16k 单声道 wav。QQ 的语音大多是 SILK 格式，ffmpeg 不认识，这一版原样保存，还没有转文字。

只收群消息和私聊；通知、加好友请求、频道消息这一版先不收。

## 发消息

bot 发的 `send_message` 会变成 `send_group_msg` 或 `send_private_msg`：

- text、mention（填 QQ 号或 `all`）、face（文字里带“[表情:id]”时发成 QQ 表情）
- image、voice、video：Ford 把文件用 `base64://` 直接带给 OneBot，两边不用共享目录
- file：这一版还不支持，会返回 30003

OneBot 返回失败时，错误码 30002，错误信息里带 OneBot 的原话；QQ 号没连着时返回 20001，bot 可以稍后重发。

## 本地试

不登录 QQ 也能试：`cmd/fakeqq` 假装是 OneBot。

```sh
export ONEBOT_TOKEN=dev-onebot HELPER_TOKEN=dev-helper-token MEETING_TOKEN=dev-meeting-token
go run ./cmd/ford -config examples/ford.yaml
# 另一个终端
FAKEQQ_TOKEN=dev-onebot go run ./cmd/fakeqq -url ws://127.0.0.1:8765/onebot/main -group 100
```

在 fakeqq 里打字就是群里有人说话，以 `@ ` 开头的行会 @ 机器人；bot 回的消息会打印出来。
