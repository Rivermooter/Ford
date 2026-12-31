package store

import (
	"context"
	"database/sql"
	"testing"

	runeproto "github.com/Rivermooter/Rune/runeproto"
)

// v0.1 建的库没有 chat_parent 和 reply_to_mid，打开时要补上。
func TestOpenOldDB(t *testing.T) {
	path := t.TempDir() + "/old.db"
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE messages (
		id TEXT PRIMARY KEY, type TEXT NOT NULL, time INTEGER NOT NULL, platform TEXT NOT NULL, account TEXT NOT NULL,
		chat_type TEXT NOT NULL, chat_id TEXT NOT NULL, sender_id TEXT NOT NULL, sender_name TEXT NOT NULL DEFAULT '',
		message_id TEXT NOT NULL, reply_to TEXT NOT NULL DEFAULT '', mentions TEXT NOT NULL DEFAULT '[]',
		mentioned_me INTEGER NOT NULL DEFAULT 0, text TEXT NOT NULL DEFAULT '', parts TEXT NOT NULL DEFAULT '[]',
		raw TEXT, outgoing INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL)`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	m := runeproto.Message{ID: "m1", Type: runeproto.TypeMessageCreated, Time: 1, Platform: "discord", Account: "dc",
		ChatType: "thread", ChatID: "t1", ChatParent: "g1", SenderID: "u", MessageID: "d1", ReplyToMessageID: "d0"}
	if _, _, err := st.AddMessage(ctx, m, false, nil); err != nil {
		t.Fatal(err)
	}
	got, err := st.Message(ctx, "m1")
	if err != nil || got.ChatParent != "g1" || got.ReplyToMessageID != "d0" {
		t.Fatalf("读回来不对: %+v %v", got, err)
	}
	if p, _ := st.ChatParent(ctx, "discord", "dc", "thread", "t1"); p != "g1" {
		t.Fatalf("ChatParent = %q", p)
	}
}
