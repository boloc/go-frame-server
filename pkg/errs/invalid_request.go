package errs

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/boloc/go-frame-server/v2/pkg/constant"
)

// DefaultInvalidRequestMessage 开启隐藏详情时返回给客户端的统一模糊文案。
// 中文或多语言应用可在初始化时调用 SetInvalidRequestMessage 自定义。
const DefaultInvalidRequestMessage = "invalid request"

var (
	hideDetail            atomic.Bool
	invalidRequestMessage atomic.Pointer[string]
)

// ConfigureHideDetail 按运行环境决定是否对客户端隐藏防试探错误的内部原因。
// 仅 env == constant.EnvProd（"production"）时开启；local、dev、test 直接回具体原因便于联调。
func ConfigureHideDetail(env string) {
	hideDetail.Store(env == constant.EnvProd)
}

// SetHideDetail 显式开关防试探错误的详情隐藏。
func SetHideDetail(hide bool) {
	hideDetail.Store(hide)
}

// HideDetailEnabled 报告当前是否对客户端隐藏防试探错误的内部原因。
func HideDetailEnabled() bool {
	return hideDetail.Load()
}

// SetInvalidRequestMessage 自定义隐藏详情时的客户端文案；传空字符串恢复为 DefaultInvalidRequestMessage。
func SetInvalidRequestMessage(message string) {
	if message == "" {
		invalidRequestMessage.Store(nil)
		return
	}
	invalidRequestMessage.Store(&message)
}

func currentInvalidRequestMessage() string {
	if p := invalidRequestMessage.Load(); p != nil && *p != "" {
		return *p
	}
	return DefaultInvalidRequestMessage
}

// NewArgs 按已通过 RegisterMessage 登记的模板构造业务错误，并用 args 替换 {0}、{1} 位置占位符。
// 未传 args 时等价于 New(code, "")。替换单遍完成，参数值里的花括号不会被二次解析。
func NewArgs(code Code, args ...any) *Error {
	tmpl, _ := defaultMessageFor(code)
	msg := tmpl
	if len(args) > 0 {
		msg = FormatMessage(tmpl, args...)
	}
	caller, fn := captureCaller()
	return &Error{Code: code, Message: msg, Caller: caller, Func: fn}
}

// FormatMessage 单遍把模板中的 {0}、{1} 位置占位符替换成对应参数。
// 写入的参数内容不再二次扫描，缺少对应参数或非非负整数的花括号原样保留。
func FormatMessage(template string, args ...any) string {
	if len(args) == 0 || strings.IndexByte(template, '{') < 0 {
		return template
	}
	var b strings.Builder
	b.Grow(len(template))
	for i := 0; i < len(template); {
		if template[i] != '{' {
			b.WriteByte(template[i])
			i++
			continue
		}
		j := i + 1
		k := j
		for k < len(template) && template[k] >= '0' && template[k] <= '9' {
			k++
		}
		if k > j && k < len(template) && template[k] == '}' {
			idx := 0
			ok := true
			for p := j; p < k; p++ {
				d := int(template[p] - '0')
				if idx > (math.MaxInt-d)/10 {
					ok = false
					break
				}
				idx = idx*10 + d
			}
			if ok && idx < len(args) {
				b.WriteString(fmt.Sprint(args[idx]))
			} else {
				b.WriteString(template[i : k+1])
			}
			i = k + 1
			continue
		}
		b.WriteByte('{')
		i++
	}
	return b.String()
}

// InvalidRequest 构造调用方无法自行修正的防试探请求错误（如签名、客户端头、版本/平台不合法）。
// 生产环境（HideDetailEnabled 为 true）客户端只看到模糊文案（默认「请求无效」），reason 留在 Err 供服务端日志排查；
// 其它环境直接把 reason 作为客户端 Message 返回。
func InvalidRequest(reason string) *Error {
	caller, fn := captureCaller()
	if hideDetail.Load() {
		return &Error{
			Code:    CodeInvalidParams,
			Message: currentInvalidRequestMessage(),
			Err:     errors.New(reason),
			Caller:  caller,
			Func:    fn,
		}
	}
	return &Error{Code: CodeInvalidParams, Message: reason, Caller: caller, Func: fn}
}

// Hide 收起绑定或校验已经生成的错误，避免在生产环境把内部结构体字段规则暴露给试探者。
// err 为 nil 时返回 nil。非隐藏模式下若 err 已含 *Error 则原样返回（保留 Fields 与原始 Caller）。
func Hide(err error) *Error {
	if err == nil {
		return nil
	}
	if !hideDetail.Load() {
		if biz := asError(err); biz != nil {
			return biz
		}
		caller, fn := captureCaller()
		return &Error{Code: CodeInvalidParams, Message: err.Error(), Caller: caller, Func: fn}
	}

	reason := err.Error()
	caller, fn := captureCaller()
	if biz := asError(err); biz != nil {
		reason = biz.Message
		if len(biz.Fields) > 0 {
			reason += ": " + joinFields(biz.Fields)
		}
		if biz.Err != nil {
			reason += ": " + biz.Err.Error()
		}
		if biz.Caller != "" {
			caller, fn = biz.Caller, biz.Func
		}
	}
	return &Error{
		Code:    CodeInvalidParams,
		Message: currentInvalidRequestMessage(),
		Err:     errors.New(reason),
		Caller:  caller,
		Func:    fn,
	}
}

func joinFields(fields map[string]string) string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+fields[key])
	}
	return strings.Join(parts, ", ")
}
