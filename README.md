# Ford

> 这是 [Rivermooter](https://github.com/Rivermooter/Rivermooter) 的一部分。整体架构、已定的事和待办见[交接文档](https://github.com/Rivermooter/Rivermooter/blob/main/HANDOFF.md)。

Ford 是 [Rivermooter](https://github.com/Rivermooter/Rivermooter) 的消息中转平台，也就是主消息通道。它一头等各个平台的**接入端**连上来，一头用 [Rune 协议](https://github.com/Rivermooter/Rune) 接 bot（比如 [Warden](https://github.com/Rivermooter/Warden)）。

```
QQ 官方机器人 ─▶ Ford-QQ ──────┐
微信 ─────────▶ Ford-WeChat ───┼─WS /v1/adapter─▶ Ford ◀─WS /v1/ws─ Warden bot
Discord ──────▶ Ford-Discord ──┘                   │
                                               SQLite + 文件目录
```

默认接入端按平台命名为 `Ford-<平台>`：QQ 官方机器人用 [Ford-QQ](https://github.com/Rivermooter/Ford-QQ)（程序 `ford-qq`），以后有 Ford-WeChat、Ford-Discord 等。接入端装在哪台机器都行，只要能连到 Ford；它只做两件事：把平台上收到的消息推给 Ford，按 Ford 的要求把消息发到平台上。写新接入端用 Rune 仓库的 [adapter](https://github.com/Rivermooter/Rune/tree/main/adapter) 包，接口见 Rune 规范的“接入端怎么连 Ford”一节。Ford 本身不含任何平台的代码。

Ford 负责的事：

- **统一格式**：各平台的消息都是 Rune 的扁平消息，图片、语音、视频、文件由接入端传进 Ford，bot 拿文件 id 去取。
- **存全量**：每条消息连同平台原始数据都存下来；推给 bot 时去掉原始数据。
- **不丢消息**：每个 bot 有自己的序号（seq）。bot 断线重连时报上最后确认的 seq，Ford 从下一条开始补推；保留期默认 7 天。
- **路由**：配置里写清每个 bot 收哪些号、哪些聊天的消息；bot 也只能往这些聊天发消息、查历史、取文件。
- **发消息不重发**：bot 发消息带一个 echo，Ford 记 24 小时，同一个 echo 重发只返回上次的结果，不会在群里发两遍。

## 跑起来

需要 Go 1.26 以上。

```sh
go build -o ford ./cmd/ford
export QQ_ADAPTER_TOKEN=至少8位的随机串 HELPER_TOKEN=另一个随机串 MEETING_TOKEN=再一个随机串
./ford -config examples/ford.yaml
```

然后：

1. QQ 默认按 [Ford-QQ](https://github.com/Rivermooter/Ford-QQ) 的说明启动 `ford-qq`，两端的 `QQ_ADAPTER_TOKEN` 要一致。官方机器人路由用 OpenID，示例中的 `group:100` 是模拟群，不是官方机器人的群 ID。OneBot 和 `fakeqq` 已移至 [Ford-QQ-NapCat](https://github.com/Rivermooter/Ford-QQ-NapCat)。
2. Warden 的配置里 `ford.url` 填 `ws://127.0.0.1:8765/v1/ws`，`ford.token_env` 指向和 `HELPER_TOKEN` 一样的值。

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
| `adapters` | | 接入端列表：`name`、`token_env`、`platform`、`accounts` |
| `bots` | | bot 列表：`name`、`token_env`、`routes` |

一个号只能归一个接入端管。路由里的 `chats` 写法：`"*"`（全部）、`"group:*"`、`"private:*"`、`"channel:*"`、`"thread:*"`、`"group:123456"`。`parents` 按 `chat_parent` 过滤（比如只收某个 Discord 服务器）。`platform`、`accounts`、`parents` 不写表示不限。

token 不写在配置文件里，只写环境变量名。

## 接口

都在 Rune v0.2 里定义，这里列 Ford 的实现情况：

| 接口 | 谁用 | 说明 |
| --- | --- | --- |
| `GET /v1/ws` | bot | WebSocket：hello、ready、event、ack、ping/pong、action/result |
| `GET /v1/adapter` | 接入端 | WebSocket：hello（带 platform、accounts）、ready、event/result、action/result、ping/pong |
| `POST /v1/files` | 两边 | 上传文件（multipart，字段 `kind`、`file`），返回文件信息 |
| `GET /v1/files/{id}` | 两边 | 下载文件；加 `?meta=1` 只返回文件信息 |
| `GET /healthz` | | 健康检查 |

bot 在 WebSocket 上的动作：`send_message`、`get_message`、`get_history`、`search_messages`。Ford 发给接入端的动作只有 `send_message`。

`search_messages` 按完整会话地址和 `chat_parent` 检索，可组合正文关键词、时间范围、发送人和消息段类型。短词（少于三个字符）在会话内查子串，长词走 SQLite FTS5 trigram 索引。首次启动会给旧消息建索引，数据量大时请预留时间和磁盘空间。继续使用纯 Go SQLite，构建不需要 CGO。

文件谁能取：上传者自己；bot 还能取 Ford 推给过它的消息里的文件、它的路由能看到的聊天里的文件；接入端还能取 Ford 让它发的消息里的文件（10 分钟内）。接入端推来的消息里只能带它自己上传的文件。

### 错误码

错误码定义在 Rune 里（`runeproto.Code*`），接入端返回的码 Ford 原样交给 bot。

| 码 | 意思 | 能不能重试 |
| --- | --- | --- |
| 10001 | 参数不对 | 否 |
| 10002 | 不认识的动作 | 否 |
| 10003 | 不在路由里，没权限 | 否 |
| 10004 | 消息或文件不存在 | 否 |
| 20001 | 平台账号或接入端没连着 | 是 |
| 20002 | Ford 内部错误 | 是 |
| 20003 | 等平台回复超时 | 是 |
| 30001 | 平台限流 | 是 |
| 30002 | 平台拒绝（禁言、不是好友等） | 否 |
| 30003 | 平台不支持这种内容 | 否 |

可以重试的错误 Ford 不记进去重表，bot 用同一个 echo 再发就行。

## 这一版还没做

- QQ 默认走官方机器人，NapCat 实现单独保留。Ford-WeChat、Ford-Discord 等可按 Rune 的 `adapter` 包各建仓库。
- 接入端只能推新消息（message.created），撤回、编辑、通知还没定。
- 语音转文字还没有做。
- 单机 SQLite，一个 Ford 进程。

## 开发

```sh
go test -race ./...
```

目录：

| 目录 | 内容 |
| --- | --- |
| `cmd/ford` | 主程序 |
| `config` | 配置文件 |
| `store` | SQLite：消息、每个 bot 的序号、文件、去重表 |
| `files` | 文件存储、识别类型、读宽高、语音转码 |
| `hub` | Rune 服务端：bot 和接入端的连接、补推、路由、动作、HTTP 文件接口 |

## 许可

MIT
