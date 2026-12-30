package ulid

import (
	"testing"
	"time"
)

func TestOrdered(t *testing.T) {
	prev := ""
	for range 10000 {
		id := New()
		if len(id) != 26 {
			t.Fatalf("长度不对: %q", id)
		}
		if id <= prev {
			t.Fatalf("没有递增: %q <= %q", id, prev)
		}
		prev = id
	}
}

func TestTimePrefix(t *testing.T) {
	a := At(time.UnixMilli(1767112800000))
	b := At(time.UnixMilli(1767112800001))
	if a[:10] >= b[:10] {
		t.Fatalf("时间部分不对: %s %s", a, b)
	}
	if a[0] > '7' {
		t.Fatalf("首字符超出范围: %s", a)
	}
}
