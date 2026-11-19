package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestCORSPreflightAndNormalRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	later := false
	r.Use(
		CORS(
			WithAllowMethods(http.MethodGet, http.MethodPost, http.MethodOptions),
			WithExtraAllowHeaders("X-Req-Token", "X-Req-Sign"),
			WithExposeHeaders("Authorization"),
		),
		func(c *gin.Context) {
			later = true
			c.Next()
		},
	)
	r.GET("/api/ping", func(c *gin.Context) { c.Status(http.StatusCreated) })

	optRec := httptest.NewRecorder()
	r.ServeHTTP(optRec, httptest.NewRequest(http.MethodOptions, "/api/ping", nil))
	if optRec.Code != http.StatusNoContent || later {
		t.Fatalf("OPTIONS status=%d later=%v", optRec.Code, later)
	}
	if optRec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("allow origin = %q", optRec.Header().Get("Access-Control-Allow-Origin"))
	}
	if optRec.Header().Get("Access-Control-Allow-Methods") != "GET, POST, OPTIONS" {
		t.Fatalf("allow methods = %q", optRec.Header().Get("Access-Control-Allow-Methods"))
	}
	allowHeaders := optRec.Header().Get("Access-Control-Allow-Headers")
	if !strings.Contains(allowHeaders, "Authorization") || !strings.Contains(allowHeaders, "X-Req-Token") {
		t.Fatalf("allow headers = %q", allowHeaders)
	}
	if optRec.Header().Get("Access-Control-Expose-Headers") != "Authorization" {
		t.Fatalf("expose headers = %q", optRec.Header().Get("Access-Control-Expose-Headers"))
	}
	if optRec.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("wildcard origin must not set credentials header")
	}

	getRec := httptest.NewRecorder()
	r.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
	if getRec.Code != http.StatusCreated || !later {
		t.Fatalf("GET status=%d later=%v", getRec.Code, later)
	}
	if getRec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("GET allow origin = %q", getRec.Header().Get("Access-Control-Allow-Origin"))
	}
	if getRec.Header().Get("Access-Control-Allow-Methods") != "" {
		t.Fatal("actual response should not carry preflight allow methods")
	}
}

func TestCORSSpecificOriginWithCredentials(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(CORS(
		WithAllowOrigins("https://app.example.com"),
		WithAllowCredentials(true),
	))
	r.GET("/api/ping", func(c *gin.Context) { c.Status(http.StatusOK) })

	okReq := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	okReq.Header.Set("Origin", "https://app.example.com")
	okRec := httptest.NewRecorder()
	r.ServeHTTP(okRec, okReq)
	if okRec.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" ||
		okRec.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("matched origin headers: %v", okRec.Header())
	}

	denyReq := httptest.NewRequest(http.MethodGet, "/api/ping", nil)
	denyReq.Header.Set("Origin", "https://evil.example.com")
	denyRec := httptest.NewRecorder()
	r.ServeHTTP(denyRec, denyReq)
	if denyRec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unmatched origin leaked header: %v", denyRec.Header())
	}
}
