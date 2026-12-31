# 用 OneBot 接 QQ

QQ 的接入端是 `ford-onebot`，一个单独的小程序。它不直接登录 QQ：QQ 号由 OneBot v11 实现（NapCat、Lagrange.OneBot、LLOneBot 等）登录，OneBot 用**反向 WebSocket**连到 `ford-onebot`；`ford-onebot` 再用 WebSocket 连到 Ford 的 `/v1/adapter`。

```
QQ ── NapCat ──反向 WS──▶ ford-onebot ──WS /v1/adapter──▶ Ford
```

`ford-onebot` 可以和 NapCat 装在一起（比如家里那台登录 QQ 的机器），Ford 放在服务器上；也可以三个都在一台机器上。

## 配置 Ford

在 Ford 的配置里登记这个接入端：

```yaml
adapters:
  - name: qq
    token_env: QQ_ADAPTER_TOKEN
    platform: qq
    accounts: [main]          # Rune 里这个号的名字
```

## 配置 ford-onebot

完整示例在 [examples/onebot.yaml](../examples/onebot.yaml)：

```yaml
ford:
  url: ws://127.0.0.1:8765/v1/adapter
  token_env: QQ_ADAPTER_TOKEN
listen: 127.0.0.1:8766
accounts:
  - account: main
    self_id: "20000"          # 机器人 QQ 号，可选
    token_env: ONEBOT_TOKEN   # OneBot 的 access_token，可选
```

`ford-onebot` 会在 `ws://127.0.0.1:8766/onebot/main` 等 OneBot 连上来。一个 `ford-onebot` 可以管多个 QQ 号，每个号一个路径。

和 Ford 断开时它会自己重连（1 秒起，最多隔 30 秒）。断线期间 QQ 上收到的消息排队等着，连上后按顺序推给 Ford；推到一半断了会重推，Ford 按 QQ 的消息 id 去重，不会存两份。

## 配置 NapCat

在 NapCat 的网络配置里加一个“WebSocket 客户端”（也就是反向 WebSocket）：

| 项 | 填什么 |
| --- | --- |
| URL | `ws://127.0.0.1:8766/onebot/main` |
| 消息格式 | Array |
| Token | 和 `ONEBOT_TOKEN` 一样 |
| 心跳 | 默认即可 |

Lagrange.OneBot 在 `appsettings.json` 的 `Implementations` 里加 `"Type": "ReverseWebSocket"`，`Host`、`Port`、`Suffix` 拼起来是上面的地址，`AccessToken` 同上。

`ford-onebot` 和 OneBot 不在同一台机器时，`listen` 要改成对方能连到的地址；这时一定要设 access_token。`ford-onebot` 连 Ford 走公网时用 `wss://`，Ford 放在带 TLS 的反向代理后面。

## 收消息

| OneBot 消息段 | 到了 Rune 里 |
| --- | --- |
| text | text |
| at | mention；@ 机器人自己时 `user_id` 换成账号名，并设 `mentioned_me` |
| reply | `reply_to_message_id` 填 QQ 的消息 id，Ford 换成自己的 id 填进 `reply_to`（只认 Ford 存过的消息） |
| face、mface | face，文字是“[表情:id]” |
| image、record、video、file | `ford-onebot` 下载后传给 Ford，变成 image、voice、video、file，带文件 id |
| 合并转发、卡片、戳一戳等 | unsupported，文字是“[合并转发]”这类占位 |

QQ 里的 id：群聊 `chat_type` 是 `group`，`chat_id` 是群号；私聊是 `private`，`chat_id` 是对方 QQ 号；`sender_id` 是发消息人的 QQ 号。

媒体下载失败或超过 `max_file_mb` 时不丢消息，换成文字占位。Ford 收到图片会读出宽高；语音如果 Ford 那台机器上有 ffmpeg 且格式能识别，会转成 16k 单声道 wav。QQ 的语音大多是 SILK 格式，ffmpeg 不认识，这一版原样保存，还没有转文字。

只收群消息和私聊；通知、加好友请求、频道消息这一版先不收。

## 发消息

bot 发的 `send_message` 由 Ford 转给 `ford-onebot`，变成 `send_group_msg` 或 `send_private_msg`：

- text、mention（填 QQ 号或 `all`）、face（文字里带“[表情:id]”时发成 QQ 表情）
- image、voice、video：`ford-onebot` 从 Ford 取回文件，用 `base64://` 直接带给 OneBot，两边不用共享目录
- file：这一版还不支持，会返回 30003

OneBot 返回失败时，错误码 30002，错误信息里带 OneBot 的原话；QQ 号或 `ford-onebot` 没连着时返回 20001，bot 可以稍后重发。

## 本地试

不登录 QQ 也能试：`cmd/fakeqq` 假装是 OneBot。

```sh
export QQ_ADAPTER_TOKEN=dev-adapter-token ONEBOT_TOKEN=dev-onebot HELPER_TOKEN=dev-helper-token MEETING_TOKEN=dev-meeting-token
go run ./cmd/ford -config examples/ford.yaml
# 第二个终端
go run ./cmd/ford-onebot -config examples/onebot.yaml
# 第三个终端
FAKEQQ_TOKEN=dev-onebot go run ./cmd/fakeqq -group 100
```

在 fakeqq 里打字就是群里有人说话，以 `@ ` 开头的行会 @ 机器人；bot 回的消息会打印出来。
