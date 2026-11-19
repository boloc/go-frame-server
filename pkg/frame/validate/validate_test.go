package validate_test

import (
	"testing"

	"github.com/boloc/go-frame-server/v2/pkg/frame/validate"
	"github.com/go-playground/validator/v10"
)

type sampleReq struct {
	UserAccount string `validate:"required"`
	Password    string `validate:"min=8"`
}

func TestStructDefaultEnglishAndCustomDescriber(t *testing.T) {
	t.Cleanup(func() { validate.SetDescriber(nil) })

	fields := validate.Struct(&sampleReq{Password: "123"})
	if fields["user_account"] != "user_account is required" || fields["password"] != "password must be at least 8" {
		t.Fatalf("default fields = %v", fields)
	}

	validate.SetDescriber(func(field string, fe validator.FieldError) string {
		return field + ":" + fe.Tag()
	})
	custom := validate.Struct(&sampleReq{Password: "123"})
	if custom["user_account"] != "user_account:required" {
		t.Fatalf("custom fields = %v", custom)
	}
}
