package util

import (
	"bytes"
	"fmt"
	"time"
)

// UTCLayout 接口毫秒级 UTC 时间格式，后缀 Z 表示 UTC。
const UTCLayout = "2006-01-02T15:04:05.000Z"

// FormatUTC 把任意时区的 time.Time 转为毫秒级 UTC 字符串（如 "2026-10-22T06:40:00.000Z"）。
// 零值返回空字符串。
func FormatUTC(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(UTCLayout)
}

// ParseUTC 解析接口传入的 UTC 时间字符串，兼容 UTCLayout 及带时区偏移的 RFC3339Nano。
func ParseUTC(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fmt.Errorf("util: empty time")
	}
	if t, err := time.Parse(UTCLayout, s); err == nil {
		return t, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("util: invalid time %q", s)
	}
	return t, nil
}

// UTCTime 用于 DTO 时间字段，JSON 序列化固定输出毫秒级 UTC 字符串（零值输出 null），
// 反序列化兼容 UTCLayout 与 RFC3339。
type UTCTime time.Time

// MarshalJSON 输出 "2006-01-02T15:04:05.000Z"；零值输出 null。
func (t UTCTime) MarshalJSON() ([]byte, error) {
	s := FormatUTC(time.Time(t))
	if s == "" {
		return []byte("null"), nil
	}
	return []byte(`"` + s + `"`), nil
}

// UnmarshalJSON 接受 FormatUTC 输出或 RFC3339 字符串；null 解析为零值。
func (t *UTCTime) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		*t = UTCTime{}
		return nil
	}
	if len(data) < 2 || data[0] != '"' || data[len(data)-1] != '"' {
		return fmt.Errorf("util: time must be a string")
	}
	parsed, err := ParseUTC(string(data[1 : len(data)-1]))
	if err != nil {
		return err
	}
	*t = UTCTime(parsed)
	return nil
}

// Time 转回标准库 time.Time。
func (t UTCTime) Time() time.Time {
	return time.Time(t)
}
