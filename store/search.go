package store

import (
	"context"
	"database/sql"
	"strings"
	"unicode/utf8"

	r "github.com/Rivermooter/Rune/runeproto"
)

// 外部内容表只索引正文。两字中文词无法命中 trigram，走同会话范围内的字面匹配。
func initSearch(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var exists bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='messages_fts')`).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		_, err = tx.Exec(`
 CREATE VIRTUAL TABLE messages_fts USING fts5(text,content='messages',content_rowid='rowid',tokenize='trigram');
 CREATE TRIGGER messages_fts_insert AFTER INSERT ON messages BEGIN
 INSERT INTO messages_fts(rowid,text) VALUES(new.rowid,new.text); END;
 CREATE TRIGGER messages_fts_delete AFTER DELETE ON messages BEGIN
 INSERT INTO messages_fts(messages_fts,rowid,text) VALUES('delete',old.rowid,old.text); END;
 INSERT INTO messages_fts(messages_fts) VALUES('rebuild');`)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

type SearchParams struct {
	Platform   string `json:"platform"`
	Account    string `json:"account"`
	ChatType   string `json:"chat_type"`
	ChatID     string `json:"chat_id"`
	ChatParent string `json:"chat_parent"`
	ID         string `json:"id"`
	Query      string `json:"query"`
	Sender     string `json:"sender_id"`
	Kind       string `json:"kind"`
	Since      int64  `json:"since"`
	Until      int64  `json:"until"`
	Before     string `json:"before_id"`
	Limit      int    `json:"limit"`
}

func (s *Store) Search(ctx context.Context, p SearchParams) ([]r.Message, error) {
	q := `SELECT ` + msgCols + ` FROM messages WHERE platform=? AND account=? AND chat_type=? AND chat_id=? AND chat_parent=?`
	args := []any{p.Platform, p.Account, p.ChatType, p.ChatID, p.ChatParent}
	filter := func(cond string, v any) { q += " AND " + cond; args = append(args, v) }
	if p.ID != "" {
		filter("id=?", p.ID)
	}
	if p.Before != "" {
		filter("id<?", p.Before)
	}
	if p.Sender != "" {
		filter("sender_id=?", p.Sender)
	}
	if p.Since != 0 {
		filter("time>=?", p.Since)
	}
	if p.Until != 0 {
		filter("time<?", p.Until)
	}
	if p.Kind != "" {
		filter(`EXISTS(SELECT 1 FROM json_each(messages.parts) WHERE json_extract(value,'$.type')=?)`, p.Kind)
	}
	var phrases []string
	for _, term := range strings.Fields(p.Query) {
		if utf8.RuneCountInString(term) < 3 {
			filter(`instr(lower(text),lower(?))>0`, term)
		} else {
			phrases = append(phrases, `"`+strings.ReplaceAll(term, `"`, `""`)+`"`)
		}
	}
	if len(phrases) > 0 {
		filter(`rowid IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)`, strings.Join(phrases, " AND "))
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, p.Limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []r.Message{}
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m.ForBot(0))
	}
	return out, rows.Err()
}
