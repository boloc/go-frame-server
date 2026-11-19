package monitor

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
)

func TestHTTPMetricsNormalizesNonStandardMethods(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(HTTPMetrics())
	r.GET("/ping", func(c *gin.Context) { c.Status(http.StatusOK) })

	beforeOther := counterByMethod("OTHER")
	beforeGet := counterByMethod(http.MethodGet)

	for _, method := range []string{"FOOBAR", "PROPFIND", "SCAN_123"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/ping", nil))
		if counterByMethod(method) != 0 {
			t.Fatalf("raw method %q entered prometheus label", method)
		}
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ping", nil))

	if got := counterByMethod("OTHER") - beforeOther; got != 3 {
		t.Fatalf("OTHER delta = %v, want 3", got)
	}
	if got := counterByMethod(http.MethodGet) - beforeGet; got != 1 {
		t.Fatalf("GET delta = %v, want 1", got)
	}
}

func counterByMethod(method string) float64 {
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return 0
	}
	var sum float64
	for _, mf := range mfs {
		if mf.GetName() != "http_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "method" && lp.GetValue() == method {
					sum += m.GetCounter().GetValue()
				}
			}
		}
	}
	return sum
}
