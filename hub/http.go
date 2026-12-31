package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"

	runeproto "github.com/Rivermooter/Rune/runeproto"

	"github.com/Rivermooter/Ford/files"
	"github.com/Rivermooter/Ford/store"
)

// Handler 返回 Ford 的 HTTP 接口：bot 用的 /v1/ws，接入端用的 /v1/adapter，
// 两边都能用的 /v1/files、/v1/files/{id}，以及 /healthz。
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/ws", h.ServeWS)
	mux.HandleFunc("GET /v1/adapter", h.ServeAdapter)
	mux.HandleFunc("POST /v1/files", h.upload)
	mux.HandleFunc("GET /v1/files/{id}", h.download)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

func writeError(w http.ResponseWriter, status int, e *Error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "code": e.Code, "message": e.Msg})
}

func statusOf(e *Error) int {
	switch e.Code {
	case CodeBadParams:
		return http.StatusBadRequest
	case CodeForbidden:
		return http.StatusForbidden
	case CodeNotFound:
		return http.StatusNotFound
	default:
		return http.StatusInternalServerError
	}
}

func (h *Hub) auth(w http.ResponseWriter, r *http.Request) (principal, bool) {
	p, ok := h.principalByToken(bearer(r.Header.Get("Authorization")))
	if !ok {
		writeError(w, http.StatusUnauthorized, Errorf(CodeForbidden, "要带 Authorization: Bearer <bot 或接入端的 token>"))
	}
	return p, ok
}

// upload 处理 POST /v1/files：multipart 表单，文件字段名 file；可选字段 kind（image voice video file）。
func (h *Hub) upload(w http.ResponseWriter, r *http.Request) {
	who, ok := h.auth(w, r)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, h.Files.Limit()+1<<20)
	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, Errorf(CodeBadParams, "要用 multipart/form-data 上传: %v", err))
		return
	}
	kind := ""
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, Errorf(CodeBadParams, "表单读不了: %v", err))
			return
		}
		switch part.FormName() {
		case "kind":
			b, _ := io.ReadAll(io.LimitReader(part, 32))
			kind = string(b)
		case "file":
			f, err := h.Files.Save(r.Context(), part, files.Meta{
				Kind: kind, Name: part.FileName(), Mime: part.Header.Get("Content-Type"), Owner: who.owner(),
			})
			if errors.Is(err, files.ErrTooLarge) {
				writeError(w, http.StatusRequestEntityTooLarge, Errorf(CodeBadParams, "文件超过上限"))
				return
			}
			if err != nil {
				h.Logger.Error("存上传的文件失败", "by", who.owner(), "err", err)
				writeError(w, http.StatusInternalServerError, Errorf(CodeInternal, "存文件失败"))
				return
			}
			h.Logger.Info("收到上传的文件", "by", who.owner(), "file", f.ID, "mime", f.Mime, "size", f.Size)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "code": 0, "data": f})
			return
		}
	}
	writeError(w, http.StatusBadRequest, Errorf(CodeBadParams, "表单里没有 file 字段"))
}

// download 处理 GET /v1/files/{id}：返回原件；?meta=1 只返回 file 对象。
func (h *Hub) download(w http.ResponseWriter, r *http.Request) {
	who, ok := h.auth(w, r)
	if !ok {
		return
	}
	var rec store.FileRecord
	var err error
	if who.adapter != nil {
		rec, err = h.adapterCanReadFile(r.Context(), who.adapter, r.PathValue("id"))
	} else {
		rec, err = h.canReadFile(r.Context(), who.bot, r.PathValue("id"))
	}
	if err != nil {
		e := AsError(err)
		writeError(w, statusOf(e), e)
		return
	}
	if r.URL.Query().Get("meta") == "1" {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "code": 0, "data": runeproto.File(rec.File)})
		return
	}
	_, f, err := h.Files.Open(r.Context(), rec.ID)
	if err != nil {
		writeError(w, http.StatusNotFound, Errorf(CodeNotFound, "文件已经不在了"))
		return
	}
	defer f.Close()
	if rec.Mime != "" {
		w.Header().Set("Content-Type", rec.Mime)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(rec.Size, 10))
	name := rec.Name
	if name == "" {
		name = rec.ID
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if _, err := io.Copy(w, f); err != nil {
		h.Logger.Debug("发文件中断", "file", rec.ID, "err", fmt.Sprint(err))
	}
}
