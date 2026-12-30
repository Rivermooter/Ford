package hub

import (
	"errors"
	"fmt"
)

// Ford 用到的错误码。第一位的含义见 Rune 规范：1 bot 写错，2 Ford 出错，3 平台失败。
const (
	CodeBadParams     = 10001 // 参数不对
	CodeUnknownAction = 10002 // 不认识的动作
	CodeForbidden     = 10003 // 路由不让这个 bot 碰这个聊天
	CodeNotFound      = 10004 // 消息或文件不存在
	CodeOffline       = 20001 // 这个号现在没连着 Ford，可以稍后重试
	CodeInternal      = 20002 // Ford 自己出错
	CodeTimeout       = 20003 // 等平台回复超时
	CodeRateLimited   = 30001 // 平台限流
	CodeRejected      = 30002 // 平台拒绝
	CodeUnsupported   = 30003 // 平台不支持这种内容
)

// Error 是带错误码的错误，原样回给 bot。
type Error struct {
	Code int
	Msg  string
}

func (e *Error) Error() string { return fmt.Sprintf("%d: %s", e.Code, e.Msg) }

// Errorf 生成一个带错误码的错误。
func Errorf(code int, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// AsError 把任意错误换成带码的；没有码的算 Ford 内部错误。
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: CodeInternal, Msg: err.Error()}
}
