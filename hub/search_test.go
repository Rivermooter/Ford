package hub_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Rivermooter/Ford/config"
	r "github.com/Rivermooter/Rune/runeproto"
)

func TestSearchMessages(t *testing.T) {
	h, _, _ := setup(t)
	if err := h.AddBot("limited", "limited-test", []config.Route{{Parents: []string{"allowed"}, Chats: []string{"group:100"}}}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for i, s := range []string{"数据库 Go 100%", "数据库 go 100%", "不能看到的数据库", "另一个号的数据库"} {
		m := msg("group", "100", s, s)
		m.ChatParent = "allowed"
		m.Time = int64(i + 10)
		m.Raw = json.RawMessage(`{"hidden":true}`)
		if i == 2 {
			m.ChatParent = "blocked"
		}
		if i == 3 {
			m.Account = "other"
		}
		saved, _, err := h.Ingest(t.Context(), m)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, saved.ID)
	}
	query := func(parent, fields string, code int) []r.Message {
		t.Helper()
		raw := json.RawMessage(`{"platform":"qq","account":"qq-main","chat_type":"group","chat_id":"100","chat_parent":"` + parent + `"` + fields + `}`)
		f := h.Do(t.Context(), "limited", "same", "search_messages", raw)
		if f.Code != code || strings.Contains(string(f.Data), "hidden") {
			t.Fatalf("%+v", f)
		}
		var rows []r.Message
		if code == 0 {
			if err := json.Unmarshal(f.Data, &rows); err != nil {
				t.Fatal(err)
			}
		}
		return rows
	}
	if rows := query("allowed", `,"query":"数据库 GO 100%","sender_id":"10001","kind":"text"`, 0); len(rows) != 2 || rows[0].ID != ids[1] {
		t.Fatal(rows)
	}
	if rows := query("allowed", `,"before_id":"`+ids[1]+`","limit":1`, 0); len(rows) != 1 || rows[0].ID != ids[0] {
		t.Fatal(rows)
	}
	if rows := query("allowed", `,"since":11,"until":12`, 0); len(rows) != 1 || rows[0].ID != ids[1] {
		t.Fatal(rows)
	}
	if rows := query("allowed", `,"query":"\"OR\""`, 0); len(rows) != 0 {
		t.Fatal(rows)
	}
	if rows := query("allowed", `,"id":"`+ids[2]+`"`, 0); len(rows) != 0 {
		t.Fatal(rows)
	}
	query("blocked", "", r.CodeForbidden)
	query("allowed", `,"since":2,"until":1`, r.CodeBadParams)
}
