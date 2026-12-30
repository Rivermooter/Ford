// Package files 管 Ford 的文件目录：收到的图片、语音、视频、文件和 bot 上传的文件都放在这里。
package files

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	runeproto "github.com/Rivermooter/Rune/runeproto"

	"github.com/Rivermooter/Ford/internal/ulid"
	"github.com/Rivermooter/Ford/store"
)

// ErrTooLarge 表示文件超过上限。
var ErrTooLarge = errors.New("文件太大")

// Dir 是文件目录。
type Dir struct {
	Root    string
	Store   *store.Store
	MaxSize int64        // 单个文件上限，默认 100 MB
	Client  *http.Client // 下载用，默认 2 分钟超时
	// FFmpeg 是 ffmpeg 的路径；为空时自动在 PATH 里找，找不到就不转码。
	FFmpeg string
}

// Limit 返回单个文件的上限。
func (d *Dir) Limit() int64 { return d.maxSize() }

func (d *Dir) maxSize() int64 {
	if d.MaxSize <= 0 {
		return 100 << 20
	}
	return d.MaxSize
}

func (d *Dir) client() *http.Client {
	if d.Client != nil {
		return d.Client
	}
	return &http.Client{Timeout: 2 * time.Minute}
}

// Meta 是保存文件时已知的信息。
type Meta struct {
	Kind  string // image voice video file；决定要不要算宽高、转码
	Name  string
	Mime  string // 平台给的格式，可以为空
	Owner string // 上传它的 bot
}

// Save 把内容存成一个文件并记到库里，返回 Rune 的 file 对象。
func (d *Dir) Save(ctx context.Context, r io.Reader, meta Meta) (runeproto.File, error) {
	id := "f_" + ulid.New()
	sub := filepath.Join(d.Root, time.Now().Format("2006-01"))
	if err := os.MkdirAll(sub, 0o755); err != nil {
		return runeproto.File{}, err
	}
	path := filepath.Join(sub, id)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return runeproto.File{}, err
	}
	n, err := io.Copy(f, io.LimitReader(r, d.maxSize()+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > d.maxSize() {
		err = ErrTooLarge
	}
	if err != nil {
		os.Remove(path)
		return runeproto.File{}, err
	}

	head := make([]byte, 512)
	if hf, err := os.Open(path); err == nil {
		k, _ := io.ReadFull(hf, head)
		head = head[:k]
		hf.Close()
	}
	file := runeproto.File{ID: id, Size: n, Name: meta.Name, Mime: sniff(head, meta)}

	switch {
	case strings.HasPrefix(file.Mime, "image/"):
		if hf, err := os.Open(path); err == nil {
			if cfg, _, err := image.DecodeConfig(hf); err == nil {
				file.Width, file.Height = cfg.Width, cfg.Height
			}
			hf.Close()
		}
	case meta.Kind == runeproto.PartVoice && file.Mime != "audio/wav":
		// 语音统一转成 wav 给 bot；QQ 的 SILK 格式 ffmpeg 不认，转不了就保留原样
		if wav, size, ok := d.toWav(ctx, path); ok {
			os.Remove(path)
			path, file.Size, file.Mime = wav, size, "audio/wav"
		}
	}
	if file.Mime == "audio/wav" {
		file.DurationMs = wavDuration(path)
	}

	rec := store.FileRecord{File: file, Path: path, Owner: meta.Owner}
	if err := d.Store.AddFile(ctx, rec); err != nil {
		os.Remove(path)
		return runeproto.File{}, err
	}
	return file, nil
}

func sniff(head []byte, meta Meta) string {
	switch {
	case bytes.HasPrefix(head, []byte("#!SILK_V3")), bytes.HasPrefix(head, []byte("\x02#!SILK_V3")):
		return "audio/silk"
	case bytes.HasPrefix(head, []byte("#!AMR")):
		return "audio/amr"
	}
	detected := http.DetectContentType(head)
	if i := strings.IndexByte(detected, ';'); i >= 0 && !strings.HasPrefix(detected, "text/") {
		detected = detected[:i]
	}
	if detected != "application/octet-stream" {
		return detected
	}
	if meta.Mime != "" {
		return meta.Mime
	}
	if ext := filepath.Ext(meta.Name); ext != "" {
		if t := mime.TypeByExtension(ext); t != "" {
			return t
		}
	}
	return detected
}

func (d *Dir) toWav(ctx context.Context, path string) (string, int64, bool) {
	bin := d.FFmpeg
	if bin == "" {
		p, err := exec.LookPath("ffmpeg")
		if err != nil {
			return "", 0, false
		}
		bin = p
	}
	out := path + ".wav"
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, "-nostdin", "-loglevel", "error", "-y", "-i", path, "-ac", "1", "-ar", "16000", out)
	if err := cmd.Run(); err != nil {
		os.Remove(out)
		return "", 0, false
	}
	st, err := os.Stat(out)
	if err != nil {
		return "", 0, false
	}
	return out, st.Size(), true
}

// wavDuration 读 wav 头算时长，读不出来返回 0。
func wavDuration(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	h := make([]byte, 44)
	if _, err := io.ReadFull(f, h); err != nil || string(h[0:4]) != "RIFF" || string(h[8:12]) != "WAVE" {
		return 0
	}
	byteRate := int64(h[28]) | int64(h[29])<<8 | int64(h[30])<<16 | int64(h[31])<<24
	st, err := f.Stat()
	if err != nil || byteRate == 0 {
		return 0
	}
	return (st.Size() - 44) * 1000 / byteRate
}

// Fetch 按平台给的地址取文件内容：http(s)://、base64://，以及允许时的 file://。
func (d *Dir) Fetch(ctx context.Context, src string, allowLocal bool) (io.ReadCloser, error) {
	switch {
	case strings.HasPrefix(src, "base64://"):
		b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(src, "base64://"))
		if err != nil {
			return nil, fmt.Errorf("base64 解不开: %w", err)
		}
		return io.NopCloser(bytes.NewReader(b)), nil
	case strings.HasPrefix(src, "http://"), strings.HasPrefix(src, "https://"):
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
		if err != nil {
			return nil, err
		}
		resp, err := d.client().Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("下载 %s 失败: %s", redact(src), resp.Status)
		}
		if resp.ContentLength > d.maxSize() {
			resp.Body.Close()
			return nil, ErrTooLarge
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
		return os.Open(u.Path)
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

// Open 打开一个文件。
func (d *Dir) Open(ctx context.Context, id string) (store.FileRecord, *os.File, error) {
	rec, err := d.Store.File(ctx, id)
	if err != nil {
		return rec, nil, err
	}
	f, err := os.Open(rec.Path)
	if err != nil {
		return rec, nil, err
	}
	return rec, f, nil
}
