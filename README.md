# Ford

Ford 是 [Rivermooter](https://github.com/Rivermooter/Rivermooter) 的消息中转平台。它一头接聊天平台（这一版是 QQ，通过 OneBot v11），一头用 [Rune 协议](https://github.com/Rivermooter/Rune) 接 bot（比如 [Warden](https://github.com/Rivermooter/Warden)）。

```
QQ ── NapCat / Lagrange ──反向 WebSocket──▶ Ford ◀──Rune（WebSocket + HTTP）── Warden bot
                                             │
                                          SQLite + 文件目录
```

Ford 负责的事：

- **统一格式**：各平台的消息都换成 Rune 的扁平消息，图片、语音、视频、文件先下载存进 Ford，bot 拿文件 id 去取。
- **存全量**：每条消息连同平台原始数据都存下来；推给 bot 时去掉原始数据。
- **不丢消息**：每个 bot 有自己的序号（seq）。bot 断线重连时报上最后确认的 seq，Ford 从下一条开始补推；保留期默认 7 天。
- **路由**：配置里写清每个 bot 收哪些号、哪些聊天的消息；bot 也只能往这些聊天发消息、查历史、取文件。
- **发消息不重发**：bot 发消息带一个 echo，Ford 记 24 小时，同一个 echo 重发只返回上次的结果，不会在群里发两遍。

## 跑起来

需要 Go 1.26 以上。

```sh
go build -o ford ./cmd/ford
export ONEBOT_TOKEN=换成你的 HELPER_TOKEN=换成至少8位的随机串 MEETING_TOKEN=另一个随机串
./ford -config examples/ford.yaml
```

然后：

1. 让 NapCat 或 Lagrange 用反向 WebSocket 连 `ws://127.0.0.1:8765/onebot/main`，见 [docs/onebot.md](docs/onebot.md)。
2. Warden 的配置里 `ford.url` 填 `ws://127.0.0.1:8765/v1/ws`，`ford.token_env` 指向和 `HELPER_TOKEN` 一样的值。

不想登录 QQ 时，用 `cmd/fakeqq` 在终端里假装群聊，见 [docs/onebot.md](docs/onebot.md#本地试)。

## 配置

完整示例在 [examples/ford.yaml](examples/ford.yaml)。

| 项 | 默认 | 说明 |
| --- | --- | --- |
| `listen` | `127.0.0.1:8765` | 监听地址 |
| `db` | `ford.db` | SQLite 文件，相对路径按配置文件所在目录算 |
| `files` | `files` | 文件目录 |
| `replay_days` | 7 | bot 断线多久以内回来还能补推 |
| `keep_days` | 30 | 消息和文件留多久，`-1` 表示一直留 |
| `max_file_mb` | 100 | 单个文件上限 |
| `onebot` | | QQ 号列表：`account`、`self_id`、`path`、`token_env`、`allow_local_files` |
| `bots` | | bot 列表：`name`、`token_env`、`routes` |

路由里的 `chats` 写法：`"*"`（全部）、`"group:*"`、`"private:*"`、`"group:123456"`。`platform` 和 `accounts` 不写表示不限。

token 不写在配置文件里，只写环境变量名。

## 对 bot 提供的接口

都在 Rune v0.1 里定义，这里列 Ford 的实现情况：

| 接口 | 说明 |
| --- | --- |
| `GET /v1/ws` | WebSocket：hello、ready、event、ack、ping/pong、action/result |
| `POST /v1/files` | 上传文件（multipart，字段 `kind`、`file`），返回文件信息 |
| `GET /v1/files/{id}` | 下载文件；加 `?meta=1` 只返回文件信息 |
| `GET /healthz` | 健康检查 |

WebSocket 上的动作：`send_message`、`get_message`、`get_history`。

文件谁能取：上传者自己；Ford 推给过它的消息里带的文件；它的路由能看到的聊天里的文件。

### 错误码

| 码 | 意思 | 能不能重试 |
| --- | --- | --- |
| 10001 | 参数不对 | 否 |
| 10002 | 不认识的动作 | 否 |
| 10003 | 不在路由里，没权限 | 否 |
| 10004 | 消息或文件不存在 | 否 |
| 20001 | 平台账号没连着 | 是 |
| 20002 | Ford 内部错误 | 是 |
| 20003 | 等平台回复超时 | 是 |
| 30001 | 平台限流 | 是 |
| 30002 | 平台拒绝（禁言、不是好友等） | 否 |
| 30003 | 平台不支持这种内容 | 否 |

可以重试的错误 Ford 不记进去重表，bot 用同一个 echo 再发就行。

## 这一版还没做

- 只接了 QQ（OneBot v11）；别的平台按 `hub.Sender` 接口加一个适配器即可。
- QQ 只收群消息和私聊，不收通知、好友请求、频道。
- 不能往 QQ 发文件（图片、语音、视频可以）。
- QQ 语音是 SILK 格式，没有转码，也还没有语音转文字。
- 单机 SQLite，一个 Ford 进程。

## 开发

```sh
go test -race ./...
```

目录：

| 目录 | 内容 |
| --- | --- |
| `cmd/ford` | 主程序 |
| `cmd/fakeqq` | 假 QQ 客户端，本地调试用 |
| `config` | 配置文件 |
| `store` | SQLite：消息、每个 bot 的序号、文件、去重表 |
| `files` | 文件下载、识别类型、读宽高、语音转码 |
| `hub` | Rune 服务端：连接、补推、路由、动作、HTTP 文件接口 |
| `onebot` | OneBot v11 适配器 |

## 许可

MIT
