// Package ulid 生成 ULID：前 48 位是毫秒时间，后 80 位随机，按字符串排序就是按时间排序。
package ulid

import (
	"crypto/rand"
	"sync"
	"time"
)

const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ" // Crockford base32

var (
	mu       sync.Mutex
	lastMs   int64
	lastRand [10]byte
)

// New 返回一个新的 ULID。同一毫秒内生成的多个 ID 也保证递增。
func New() string {
	return At(time.Now())
}

// At 用给定时间生成 ULID。
func At(t time.Time) string {
	ms := t.UnixMilli()
	mu.Lock()
	var r [10]byte
	if ms == lastMs {
		// 同一毫秒：随机部分加一，保持递增
		ms = lastMs
		r = lastRand
		for i := 9; i >= 0; i-- {
			r[i]++
			if r[i] != 0 {
				break
			}
		}
	} else {
		_, _ = rand.Read(r[:])
	}
	lastMs, lastRand = ms, r
	mu.Unlock()

	var b [16]byte
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	copy(b[6:], r[:])
	return encode(b)
}

func encode(b [16]byte) string {
	// 128 位编码成 26 个字符，首字符只用 3 位
	var out [26]byte
	var acc uint64
	bits := 2 // 先补两个 0 位，凑成 130 位
	j := 0
	for _, x := range b {
		acc = acc<<8 | uint64(x)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out[j] = alphabet[(acc>>uint(bits))&31]
			j++
		}
	}
	return string(out[:])
}
