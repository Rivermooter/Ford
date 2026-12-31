package hub

import runeproto "github.com/Rivermooter/Rune/runeproto"

// Ford 用到的错误码，定义在 Rune 里。第一位：1 请求写错，2 Ford 或接入端出错，3 平台失败。
const (
	CodeBadParams     = runeproto.CodeBadParams
	CodeUnknownAction = runeproto.CodeUnknownAction
	CodeForbidden     = runeproto.CodeForbidden
	CodeNotFound      = runeproto.CodeNotFound
	CodeOffline       = runeproto.CodeOffline
	CodeInternal      = runeproto.CodeInternal
	CodeTimeout       = runeproto.CodeTimeout
	CodeRateLimited   = runeproto.CodeRateLimited
	CodeRejected      = runeproto.CodeRejected
	CodeUnsupported   = runeproto.CodeUnsupported
)

// Error 是带错误码的错误，原样回给 bot。
type Error = runeproto.Error

// Errorf 生成一个带错误码的错误。
func Errorf(code int, format string, args ...any) *Error {
	return runeproto.Errorf(code, format, args...)
}

// AsError 把任意错误换成带码的；没有码的算 Ford 内部错误。
func AsError(err error) *Error { return runeproto.AsError(err) }
