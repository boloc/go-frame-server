package reqctx_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/boloc/go-frame-server/v2/pkg/frame/reqctx"
	"github.com/gin-gonic/gin"
)

func TestClientIPAndFromContext(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newGin := func(remoteAddr string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		c.Request.RemoteAddr = remoteAddr
		return c
	}

	c := newGin("203.0.113.8:1234")
	if got := reqctx.ClientIP(c); got != "203.0.113.8" {
		t.Fatalf("fallback ClientIP = %q", got)
	}

	ctxWithIP := reqctx.NewContext(c.Request.Context(), &reqctx.RequestContext{ClientIP: "198.51.100.7"})
	c.Request = c.Request.WithContext(ctxWithIP)
	if got := reqctx.ClientIP(c); got != "198.51.100.7" {
		t.Fatalf("cached ClientIP = %q", got)
	}
	if got := reqctx.ClientIPFromContext(ctxWithIP); got != "198.51.100.7" {
		t.Fatalf("ClientIPFromContext = %q", got)
	}

	c2 := newGin("203.0.113.9:4321")
	ctxGinOnly := reqctx.NewContext(c2.Request.Context(), &reqctx.RequestContext{GinContext: c2})
	if got := reqctx.ClientIPFromContext(ctxGinOnly); got != "203.0.113.9" {
		t.Fatalf("GinContext fallback = %q", got)
	}

	if reqctx.ClientIP(nil) != "" || reqctx.ClientIPFromContext(c2.Request.Context()) != "" {
		t.Fatal("want empty IP when no context or gin context")
	}
}
