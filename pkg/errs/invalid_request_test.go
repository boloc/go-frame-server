package errs_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/boloc/go-frame-server/v2/pkg/constant"
	"github.com/boloc/go-frame-server/v2/pkg/errs"
)

func TestNewArgsAndFormatMessage(t *testing.T) {
	const (
		codeGroup   errs.Code = 19801
		codeInject  errs.Code = 19802
		codeLiteral errs.Code = 19803
	)
	errs.RegisterMessage(codeGroup, "群成员最多 {0} 人，当前 {1} 人")
	errs.RegisterMessage(codeInject, "{0} != {1}")
	errs.RegisterMessage(codeLiteral, "看到 {not_idx} 与 {0}{")

	got := errs.NewArgs(codeGroup, 200, 199)
	if got.Code != codeGroup || got.Message != "群成员最多 200 人，当前 199 人" {
		t.Fatalf("got [%d] %q", got.Code, got.Message)
	}
	if !strings.Contains(got.Caller, "invalid_request_test.go:") {
		t.Fatalf("Caller = %q", got.Caller)
	}

	// 参数值里的占位符不能被二次扫描替换
	inj := errs.NewArgs(codeInject, "{1}", "SECRET")
	if inj.Message != "{1} != SECRET" {
		t.Fatalf("message = %q", inj.Message)
	}

	lit := errs.NewArgs(codeLiteral, "这里")
	if lit.Message != "看到 {not_idx} 与 这里{" {
		t.Fatalf("message = %q", lit.Message)
	}

	missing := errs.NewArgs(codeGroup, 200)
	if missing.Message != "群成员最多 200 人，当前 {1} 人" {
		t.Fatalf("message = %q", missing.Message)
	}
}

func TestInvalidRequestAndHide(t *testing.T) {
	t.Cleanup(func() {
		errs.ConfigureHideDetail(constant.EnvLocal)
		errs.SetInvalidRequestMessage("")
	})

	for _, env := range []string{constant.EnvLocal, constant.EnvDev, constant.EnvTest, ""} {
		errs.ConfigureHideDetail(env)
		got := errs.InvalidRequest("版本号不正确")
		if got.Code != errs.CodeInvalidParams || got.Message != "版本号不正确" || got.Err != nil {
			t.Fatalf("env %q: %+v", env, got)
		}
		if !strings.Contains(got.Caller, "invalid_request_test.go:") {
			t.Fatalf("Caller = %q", got.Caller)
		}
	}

	src := errs.InvalidParams("参数校验失败").WithFields(map[string]string{
		"password": "太短",
		"account":  "长度不足",
	})
	kept := errs.Hide(src)
	if kept.Message != "参数校验失败" || kept.Fields["account"] != "长度不足" {
		t.Fatalf("outside prod Hide: %+v", kept)
	}

	errs.ConfigureHideDetail(constant.EnvProd)
	hidden := errs.InvalidRequest("版本号不正确")
	if hidden.Code != errs.CodeInvalidParams || hidden.Message != errs.DefaultInvalidRequestMessage || hidden.Err == nil || hidden.Err.Error() != "版本号不正确" {
		t.Fatalf("prod InvalidRequest: %+v", hidden)
	}
	if !strings.Contains(hidden.Caller, "invalid_request_test.go:") {
		t.Fatalf("Caller = %q", hidden.Caller)
	}

	dropped := errs.Hide(src)
	if dropped.Code != errs.CodeInvalidParams || dropped.Message != errs.DefaultInvalidRequestMessage || len(dropped.Fields) != 0 {
		t.Fatalf("prod Hide: %+v", dropped)
	}
	reason := dropped.Err.Error()
	if !strings.Contains(reason, "参数校验失败") || !strings.Contains(reason, "account=长度不足, password=太短") {
		t.Fatalf("reason = %q", reason)
	}

	if errs.Hide(nil) != nil {
		t.Fatal("Hide(nil) must return nil")
	}
	plain := errs.Hide(errors.New("raw bind error"))
	if plain.Message != errs.DefaultInvalidRequestMessage || plain.Err.Error() != "raw bind error" {
		t.Fatalf("prod Hide plain: %+v", plain)
	}
}
