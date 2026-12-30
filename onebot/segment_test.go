package onebot

import (
	"encoding/json"
	"testing"
)

func TestParseCQ(t *testing.T) {
	segs := ParseCQ("[CQ:reply,id=42][CQ:at,qq=10001] 看下 &#91;这个&#93;[CQ:image,file=a.jpg,url=https://x/y?a=1&amp;b=2]尾巴")
	want := []struct{ typ, key, val string }{
		{"reply", "id", "42"},
		{"at", "qq", "10001"},
		{"text", "text", " 看下 [这个]"},
		{"image", "url", "https://x/y?a=1&b=2"},
		{"text", "text", "尾巴"},
	}
	if len(segs) != len(want) {
		t.Fatalf("段数不对: %+v", segs)
	}
	for i, w := range want {
		if segs[i].Type != w.typ || segs[i].Str(w.key) != w.val {
			t.Errorf("第 %d 段 = %+v，想要 %s %s=%s", i, segs[i], w.typ, w.key, w.val)
		}
	}
}

func TestParseMessageArray(t *testing.T) {
	segs, err := ParseMessage(json.RawMessage(`[{"type":"at","data":{"qq":123456}},{"type":"text","data":{"text":"hi"}}]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 2 || segs[0].Str("qq") != "123456" || segs[1].Str("text") != "hi" {
		t.Fatalf("解析不对: %+v", segs)
	}
}
