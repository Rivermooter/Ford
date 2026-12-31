// Package store 是 Ford 的 SQLite：全部消息、每个 bot 的事件流、文件记录和动作的幂等记录。
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	runeproto "github.com/Rivermooter/Rune/runeproto"
	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS messages (
	id           TEXT PRIMARY KEY,
	type         TEXT NOT NULL,
	time         INTEGER NOT NULL,
	platform     TEXT NOT NULL,
	account      TEXT NOT NULL,
	chat_type    TEXT NOT NULL,
	chat_id      TEXT NOT NULL,
	chat_parent  TEXT NOT NULL DEFAULT '',
	sender_id    TEXT NOT NULL,
	sender_name  TEXT NOT NULL DEFAULT '',
	message_id   TEXT NOT NULL,
	reply_to     TEXT NOT NULL DEFAULT '',
	reply_to_mid TEXT NOT NULL DEFAULT '',
	mentions     TEXT NOT NULL DEFAULT '[]',
	mentioned_me INTEGER NOT NULL DEFAULT 0,
	text         TEXT NOT NULL DEFAULT '',
	parts        TEXT NOT NULL DEFAULT '[]',
	raw          TEXT,
	outgoing     INTEGER NOT NULL DEFAULT 0,
	created_at   INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS messages_platform_id
	ON messages(platform, account, chat_type, chat_id, message_id);
CREATE INDEX IF NOT EXISTS messages_chat ON messages(chat_id, id);
CREATE INDEX IF NOT EXISTS messages_created ON messages(created_at);

CREATE TABLE IF NOT EXISTS events (
	bot        TEXT NOT NULL,
	seq        INTEGER NOT NULL,
	msg_id     TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (bot, seq)
);
CREATE INDEX IF NOT EXISTS events_msg ON events(bot, msg_id);
CREATE INDEX IF NOT EXISTS events_created ON events(created_at);

CREATE TABLE IF NOT EXISTS cursors (
	bot      TEXT PRIMARY KEY,
	next_seq INTEGER NOT NULL DEFAULT 1,
	acked    INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS files (
	id          TEXT PRIMARY KEY,
	mime        TEXT NOT NULL DEFAULT '',
	size        INTEGER NOT NULL DEFAULT 0,
	name        TEXT NOT NULL DEFAULT '',
	width       INTEGER NOT NULL DEFAULT 0,
	height      INTEGER NOT NULL DEFAULT 0,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	transcript  TEXT NOT NULL DEFAULT '',
	caption     TEXT NOT NULL DEFAULT '',
	path        TEXT NOT NULL,
	owner       TEXT NOT NULL DEFAULT '',
	msg_id      TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS files_msg ON files(msg_id);
CREATE INDEX IF NOT EXISTS files_created ON files(created_at);

CREATE TABLE IF NOT EXISTS actions (
	bot        TEXT NOT NULL,
	echo       TEXT NOT NULL,
	result     TEXT NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (bot, echo)
);
CREATE INDEX IF NOT EXISTS actions_created ON actions(created_at);
`

// ErrNotFound 表示要找的东西不在库里。
var ErrNotFound = errors.New("没找到")

// Store 包着一个 SQLite 连接。
type Store struct {
	db *sql.DB
}

// Open 打开（必要时新建）数据库。
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(on)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite 一次只让一个写，用一个连接最省事
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("建表失败: %w", err)
	}
	// v0.1 建的库没有这两列，补上
	for _, col := range []string{"chat_parent", "reply_to_mid"} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name = ?`, col).Scan(&n); err != nil {
			db.Close()
			return nil, err
		}
		if n == 0 {
			if _, err := db.Exec(`ALTER TABLE messages ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
				db.Close()
				return nil, fmt.Errorf("加列 %s 失败: %w", col, err)
			}
		}
	}
	if err := initSearch(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("初始化消息索引: %w", err)
	}
	return &Store{db: db}, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

func now() int64 { return time.Now().UnixMilli() }

// AddMessage 存一条消息，并给每个要收它的 bot 分配 seq。
// 同一平台消息重复上报（如 OneBot 重连）时返回 false，不再分配。
// 返回每个 bot 得到的 seq。
func (s *Store) AddMessage(ctx context.Context, m runeproto.Message, outgoing bool, bots []string) (bool, map[string]int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	defer tx.Rollback()

	mentions, _ := json.Marshal(nonNil(m.Mentions))
	parts, _ := json.Marshal(nonNilParts(m.Parts))
	var raw any
	if len(m.Raw) > 0 {
		raw = string(m.Raw)
	}
	ts := now()
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO messages
		(id, type, time, platform, account, chat_type, chat_id, chat_parent, sender_id, sender_name, message_id,
		 reply_to, reply_to_mid, mentions, mentioned_me, text, parts, raw, outgoing, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		m.ID, m.Type, m.Time, m.Platform, m.Account, m.ChatType, m.ChatID, m.ChatParent, m.SenderID, m.SenderName, m.MessageID,
		m.ReplyTo, m.ReplyToMessageID, string(mentions), m.MentionedMe, m.Text, string(parts), raw, outgoing, ts)
	if err != nil {
		return false, nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil, nil
	}
	seqs := map[string]int64{}
	for _, bot := range bots {
		seq, err := nextSeq(ctx, tx, bot)
		if err != nil {
			return false, nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO events (bot, seq, msg_id, created_at) VALUES (?,?,?,?)`,
			bot, seq, m.ID, ts); err != nil {
			return false, nil, err
		}
		seqs[bot] = seq
	}
	// 消息里的文件记下属于哪条消息，用来判断 bot 能不能取
	for _, p := range m.Parts {
		if p.File != nil && p.File.ID != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE files SET msg_id = ? WHERE id = ? AND msg_id = ''`, m.ID, p.File.ID); err != nil {
				return false, nil, err
			}
		}
	}
	return true, seqs, tx.Commit()
}

func nextSeq(ctx context.Context, tx *sql.Tx, bot string) (int64, error) {
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO cursors (bot) VALUES (?)`, bot); err != nil {
		return 0, err
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, `UPDATE cursors SET next_seq = next_seq + 1 WHERE bot = ? RETURNING next_seq - 1`, bot).Scan(&seq); err != nil {
		return 0, err
	}
	return seq, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilParts(p []runeproto.Part) []runeproto.Part {
	if p == nil {
		return []runeproto.Part{}
	}
	return p
}

const msgCols = `id, type, time, platform, account, chat_type, chat_id, chat_parent, sender_id, sender_name, message_id,
	reply_to, reply_to_mid, mentions, mentioned_me, text, parts, raw`

type scanner interface{ Scan(...any) error }

func scanMessage(r scanner) (runeproto.Message, error) {
	var m runeproto.Message
	var mentions, parts string
	var raw sql.NullString
	err := r.Scan(&m.ID, &m.Type, &m.Time, &m.Platform, &m.Account, &m.ChatType, &m.ChatID, &m.ChatParent, &m.SenderID,
		&m.SenderName, &m.MessageID, &m.ReplyTo, &m.ReplyToMessageID, &mentions, &m.MentionedMe, &m.Text, &parts, &raw)
	if err != nil {
		return m, err
	}
	_ = json.Unmarshal([]byte(mentions), &m.Mentions)
	if len(m.Mentions) == 0 {
		m.Mentions = nil
	}
	_ = json.Unmarshal([]byte(parts), &m.Parts)
	if m.Parts == nil {
		m.Parts = []runeproto.Part{}
	}
	if raw.Valid {
		m.Raw = json.RawMessage(raw.String)
	}
	return m, nil
}

// Message 按 Ford 的 id 取一条消息。
func (s *Store) Message(ctx context.Context, id string) (runeproto.Message, error) {
	m, err := scanMessage(s.db.QueryRowContext(ctx, `SELECT `+msgCols+` FROM messages WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// FindByPlatformID 按平台消息 id 找 Ford 的消息，用来把“回复了哪条”换成 Ford 的 id。
func (s *Store) FindByPlatformID(ctx context.Context, platform, account, chatType, chatID, messageID string) (runeproto.Message, error) {
	m, err := scanMessage(s.db.QueryRowContext(ctx, `SELECT `+msgCols+` FROM messages
		WHERE platform = ? AND account = ? AND chat_type = ? AND chat_id = ? AND message_id = ?`,
		platform, account, chatType, chatID, messageID))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// Chat 是一个聊天的完整定位。
type Chat struct {
	Platform, Account, ChatType, ChatID, ChatParent string
}

// ChatParent 返回这个聊天最近一条消息里的 chat_parent，没有记录时返回空。
func (s *Store) ChatParent(ctx context.Context, platform, account, chatType, chatID string) (string, error) {
	var p string
	err := s.db.QueryRowContext(ctx, `SELECT chat_parent FROM messages
		WHERE platform = ? AND account = ? AND chat_type = ? AND chat_id = ? AND chat_parent != ''
		ORDER BY id DESC LIMIT 1`, platform, account, chatType, chatID).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return p, err
}

// ChatsByID 列出 chat_id 等于给定值的所有聊天（不同平台、不同号可能撞 id）。
func (s *Store) ChatsByID(ctx context.Context, chatID string) ([]Chat, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT platform, account, chat_type, chat_id, MAX(chat_parent)
		FROM messages WHERE chat_id = ? GROUP BY platform, account, chat_type, chat_id`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		var c Chat
		if err := rows.Scan(&c.Platform, &c.Account, &c.ChatType, &c.ChatID, &c.ChatParent); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// History 取一个聊天在 beforeID 之前的最近 limit 条，按时间从早到晚返回。
func (s *Store) History(ctx context.Context, chats []Chat, beforeID string, limit int) ([]runeproto.Message, error) {
	if len(chats) == 0 {
		return nil, nil
	}
	var conds []string
	var args []any
	for _, c := range chats {
		conds = append(conds, "(platform = ? AND account = ? AND chat_type = ? AND chat_id = ?)")
		args = append(args, c.Platform, c.Account, c.ChatType, c.ChatID)
	}
	q := `SELECT ` + msgCols + ` FROM messages WHERE (` + strings.Join(conds, " OR ") + `)`
	if beforeID != "" {
		q += ` AND id < ?`
		args = append(args, beforeID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []runeproto.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// Event 是推给 bot 的一条：seq 加消息。
type Event struct {
	Seq     int64
	Message runeproto.Message
}

// Events 取 bot 从 fromSeq 起的最多 limit 条事件。
func (s *Store) Events(ctx context.Context, bot string, fromSeq int64, limit int) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT e.seq, `+prefixed("m.", msgCols)+`
		FROM events e JOIN messages m ON m.id = e.msg_id
		WHERE e.bot = ? AND e.seq >= ? ORDER BY e.seq LIMIT ?`, bot, fromSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var mentions, parts string
		var raw sql.NullString
		m := &e.Message
		if err := rows.Scan(&e.Seq, &m.ID, &m.Type, &m.Time, &m.Platform, &m.Account, &m.ChatType, &m.ChatID, &m.ChatParent,
			&m.SenderID, &m.SenderName, &m.MessageID, &m.ReplyTo, &m.ReplyToMessageID, &mentions, &m.MentionedMe, &m.Text, &parts, &raw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(mentions), &m.Mentions)
		if len(m.Mentions) == 0 {
			m.Mentions = nil
		}
		_ = json.Unmarshal([]byte(parts), &m.Parts)
		if m.Parts == nil {
			m.Parts = []runeproto.Part{}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func prefixed(p, cols string) string {
	fields := strings.Split(cols, ",")
	for i, f := range fields {
		fields[i] = p + strings.TrimSpace(f)
	}
	return strings.Join(fields, ", ")
}

// SeqRange 返回 bot 还留着的最早 seq 和下一个要分配的 seq。没有事件时 first 为 0。
func (s *Store) SeqRange(ctx context.Context, bot string) (first, next int64, err error) {
	var f sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(seq) FROM events WHERE bot = ?`, bot).Scan(&f); err != nil {
		return 0, 0, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT next_seq FROM cursors WHERE bot = ?`, bot).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return f.Int64, 1, nil
	}
	return f.Int64, next, err
}

// Ack 记下 bot 确认到哪个 seq。
func (s *Store) Ack(ctx context.Context, bot string, seq int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO cursors (bot, acked) VALUES (?, ?)
		ON CONFLICT(bot) DO UPDATE SET acked = MAX(acked, excluded.acked)`, bot, seq)
	return err
}

// Acked 返回 bot 确认到的 seq。
func (s *Store) Acked(ctx context.Context, bot string) (int64, error) {
	var a int64
	err := s.db.QueryRowContext(ctx, `SELECT acked FROM cursors WHERE bot = ?`, bot).Scan(&a)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return a, err
}

// BotSawMessage 说明这条消息有没有推给过这个 bot。
func (s *Store) BotSawMessage(ctx context.Context, bot, msgID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE bot = ? AND msg_id = ?`, bot, msgID).Scan(&n)
	return n > 0, err
}

// ActionResult 取一个已经做过的动作的结果；没做过返回 nil。
func (s *Store) ActionResult(ctx context.Context, bot, echo string) (json.RawMessage, error) {
	var r string
	err := s.db.QueryRowContext(ctx, `SELECT result FROM actions WHERE bot = ? AND echo = ? AND created_at > ?`,
		bot, echo, now()-24*time.Hour.Milliseconds()).Scan(&r)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return json.RawMessage(r), err
}

// SaveAction 记下动作结果，24 小时内同一个 echo 直接返回它。
func (s *Store) SaveAction(ctx context.Context, bot, echo string, result json.RawMessage) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO actions (bot, echo, result, created_at) VALUES (?,?,?,?)`,
		bot, echo, string(result), now())
	return err
}

// FileRecord 是一个文件的记录。
type FileRecord struct {
	runeproto.File
	Path    string
	Owner   string // 上传它的 bot 名，或接入端的 "adapter:<名字>"
	MsgID   string
	Created int64
}

// AddFile 记下一个文件。
func (s *Store) AddFile(ctx context.Context, f FileRecord) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO files
		(id, mime, size, name, width, height, duration_ms, transcript, caption, path, owner, msg_id, created_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		f.ID, f.Mime, f.Size, f.Name, f.Width, f.Height, f.DurationMs, f.Transcript, f.Caption, f.Path, f.Owner, f.MsgID, now())
	return err
}

// File 取一个文件的记录。
func (s *Store) File(ctx context.Context, id string) (FileRecord, error) {
	var f FileRecord
	err := s.db.QueryRowContext(ctx, `SELECT id, mime, size, name, width, height, duration_ms, transcript, caption,
		path, owner, msg_id, created_at FROM files WHERE id = ?`, id).Scan(
		&f.ID, &f.Mime, &f.Size, &f.Name, &f.Width, &f.Height, &f.DurationMs, &f.Transcript, &f.Caption,
		&f.Path, &f.Owner, &f.MsgID, &f.Created)
	if errors.Is(err, sql.ErrNoRows) {
		return f, ErrNotFound
	}
	return f, err
}

// Prune 删掉过期的事件、消息、文件记录和动作记录，返回要删的文件路径。
// replay 是补推保留期，keep 是消息和文件保留期（<=0 表示一直留）。
func (s *Store) Prune(ctx context.Context, replay, keep time.Duration) ([]string, error) {
	t := now()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM events WHERE created_at < ?`, t-replay.Milliseconds()); err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM actions WHERE created_at < ?`, t-24*time.Hour.Milliseconds()); err != nil {
		return nil, err
	}
	if keep <= 0 {
		return nil, nil
	}
	cut := t - keep.Milliseconds()
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM files WHERE created_at < ?`, cut)
	if err != nil {
		return nil, err
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		paths = append(paths, p)
	}
	rows.Close()
	if _, err := s.db.ExecContext(ctx, `DELETE FROM files WHERE created_at < ?`, cut); err != nil {
		return nil, err
	}
	// 还在补推保留期里的消息不能删
	if _, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE created_at < ?
		AND id NOT IN (SELECT msg_id FROM events)`, cut); err != nil {
		return nil, err
	}
	return paths, nil
}
