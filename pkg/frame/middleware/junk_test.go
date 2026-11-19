package middleware

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

func junkCountByMethod() map[string]float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return nil
	}
	out := make(map[string]float64)
	for _, mf := range mfs {
		if mf.GetName() != "http_junk_dropped_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "method" {
					out[lp.GetValue()] += m.GetCounter().GetValue()
				}
			}
		}
	}
	return out
}

func junkTotal() float64 {
	var sum float64
	for _, v := range junkCountByMethod() {
		sum += v
	}
	return sum
}

func TestJunkFilterDefaultAndCustom(t *testing.T) {
	gin.SetMode(gin.TestMode)

	r := gin.New()
	downstream := false
	r.Use(JunkFilter(
		WithAllowedPrefixes("/api/"),
		WithAllowedExactPaths("/health", "/metrics"),
	), func(c *gin.Context) {
		downstream = true
		c.Next()
	})
	r.GET("/api/app/init", func(c *gin.Context) { c.Status(http.StatusOK) })
	r.GET("/health", func(c *gin.Context) { c.Status(http.StatusOK) })

	before := junkTotal()
	for _, path := range []string{"/", "/.env", "/wp-admin", "/api", "/livez"} {
		downstream = false
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound || downstream {
			t.Fatalf("path %s: want silent 404, got %d downstream=%v", path, rec.Code, downstream)
		}
	}
	if got := junkTotal() - before; got != 5 {
		t.Fatalf("junk counter delta = %v, want 5", got)
	}

	for _, path := range []string{"/api/app/init", "/health"} {
		downstream = false
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || !downstream {
			t.Fatalf("allowed %s: got %d downstream=%v", path, rec.Code, downstream)
		}
	}

	for _, method := range []string{http.MethodPut, http.MethodDelete, http.MethodPatch} {
		downstream = false
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, "/api/app/init", nil))
		if rec.Code != http.StatusMethodNotAllowed || downstream || rec.Header().Get("Allow") != "GET, POST, OPTIONS" {
			t.Fatalf("method %s: code=%d allow=%q downstream=%v", method, rec.Code, rec.Header().Get("Allow"), downstream)
		}
	}
}

func TestJunkFilterMethodCardinality(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(JunkFilter())
	r.GET("/api/ping", func(c *gin.Context) { c.Status(http.StatusOK) })

	beforeOther := junkCountByMethod()[junkMetricMethodOther]
	const forgedCount = 30
	for i := range forgedCount {
		forged := fmt.Sprintf("HACK_%04d", i)
		w1 := httptest.NewRecorder()
		r.ServeHTTP(w1, httptest.NewRequest(forged, "/.env", nil))
		w2 := httptest.NewRecorder()
		r.ServeHTTP(w2, httptest.NewRequest(forged, "/api/ping", nil))
	}
	after := junkCountByMethod()
	if got := after[junkMetricMethodOther] - beforeOther; got != forgedCount*2 {
		t.Fatalf("OTHER delta = %v, want %d", got, forgedCount*2)
	}
	for label := range after {
		if junkMetricMethod(label) == junkMetricMethodOther && label != junkMetricMethodOther {
			t.Fatalf("raw method leaked: %q", label)
		}
	}
}
