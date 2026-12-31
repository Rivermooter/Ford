package onebot

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Rivermooter/Ford/adapter"
)

// fetch 按 OneBot 给的地址取文件内容：http(s)://、base64://，以及允许时的 file://。
func fetch(ctx context.Context, hc *http.Client, src string, allowLocal bool, limit int64) (io.ReadCloser, error) {
	switch {
	case strings.HasPrefix(src, "base64://"):
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(src, "base64://"))
		if err != nil {
			return nil, fmt.Errorf("base64 解不开: %w", err)
		}
		if int64(len(b)) > limit {
			return nil, adapter.ErrTooLarge
		}
		return io.NopCloser(bytes.NewReader(b)), nil
	case strings.HasPrefix(src, "http://"), strings.HasPrefix(src, "https://"):
		if hc == nil {
			hc = &http.Client{Timeout: 2 * time.Minute}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("下载 %s 失败: %s", redact(src), resp.Status)
		}
		if resp.ContentLength > limit {
			resp.Body.Close()
			return nil, adapter.ErrTooLarge
		}
		return resp.Body, nil
	case strings.HasPrefix(src, "file://"):
		if !allowLocal {
			return nil, errors.New("没有允许读本地文件（allow_local_files）")
		}
		u, err := url.Parse(src)
		if err != nil {
			return nil, err
		}
		f, err := os.Open(u.Path)
		if err != nil {
			return nil, err
		}
		if st, err := f.Stat(); err == nil && st.Size() > limit {
			f.Close()
			return nil, adapter.ErrTooLarge
		}
		return f, nil
	default:
		return nil, fmt.Errorf("不认识的文件地址: %q", redact(src))
	}
}

// redact 去掉地址里的查询串，免得把签名写进日志。
func redact(s string) string {
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		return s[:i] + "?…"
	}
	if len(s) > 80 {
		return s[:80] + "…"
	}
	return s
}
