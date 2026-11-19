// Package validate 在 handler 绑定请求后、调用 logic 前做校验。
// 支持 struct tag（go-playground/validator）与 Validatable 接口；不依赖 gin/HTTP。
package validate

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"github.com/go-playground/validator/v10"
)

// Validatable 由请求 DTO 实现，表达 struct tag 表达不了的业务规则。
// 返回的 error 由 webx.Bind 转为 *errs.Error；若已是 *errs.Error 则原样透传。
type Validatable interface {
	Validate() error
}

// Describer 把单个字段校验失败转成可读文案；field 已转为 snake_case。
type Describer func(field string, fe validator.FieldError) string

var (
	once            sync.Once
	instance        *validator.Validate
	customDescriber atomic.Pointer[Describer]
)

// SetDescriber 自定义字段校验失败的文案生成器（例如切换为中文或多语言）；传 nil 恢复默认英文文案。
func SetDescriber(fn Describer) {
	if fn == nil {
		customDescriber.Store(nil)
		return
	}
	customDescriber.Store(&fn)
}

// Validator 返回全局共享的 validator 实例（并发安全）。自定义规则在 bootstrap 中 RegisterValidation。
func Validator() *validator.Validate {
	once.Do(func() {
		instance = validator.New(validator.WithRequiredStructEnabled())
	})
	return instance
}

// Struct 对结构体做 tag 校验；通过返回 nil，否则返回 field -> 说明。
func Struct(v any) map[string]string {
	err := Validator().Struct(v)
	if err == nil {
		return nil
	}

	fieldErrs, ok := err.(validator.ValidationErrors)
	if !ok {
		return map[string]string{"_error": err.Error()}
	}

	desc := defaultDescribe
	if custom := customDescriber.Load(); custom != nil {
		desc = *custom
	}

	out := make(map[string]string, len(fieldErrs))
	for _, fe := range fieldErrs {
		field := toSnakeCase(fe.Field())
		out[field] = desc(field, fe)
	}
	return out
}

func defaultDescribe(field string, fe validator.FieldError) string {
	switch fe.Tag() {
	case "required":
		return fmt.Sprintf("%s is required", field)
	case "min", "gte":
		return fmt.Sprintf("%s must be at least %s", field, fe.Param())
	case "max", "lte":
		return fmt.Sprintf("%s must be at most %s", field, fe.Param())
	case "len":
		return fmt.Sprintf("%s length must be %s", field, fe.Param())
	case "email":
		return fmt.Sprintf("%s must be a valid email", field)
	case "oneof":
		return fmt.Sprintf("%s must be one of: %s", field, fe.Param())
	default:
		return fmt.Sprintf("%s failed validation: %s", field, fe.Tag())
	}
}

// toSnakeCase 把导出字段名转为 snake_case；无法转换时原样返回。
func toSnakeCase(s string) string {
	if s == "" {
		return s
	}
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimPrefix(b.String(), "_")
}
