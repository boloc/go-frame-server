package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const junkMetricMethodOther = "OTHER"

// junkDroppedTotal 前置白名单直接丢弃的垃圾请求计数。
// 标签只带收敛后的标准 HTTP 方法名（或 OTHER），绝不带 path，防止随机扫描撑爆指标基数。
var junkDroppedTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Name: "http_junk_dropped_total",
		Help: "前置路径与方法白名单直接丢弃的请求数",
	},
	[]string{"method"},
)

// JunkFilterOption 配置 JunkFilter。
type JunkFilterOption func(*junkFilterConfig)

type junkFilterConfig struct {
	prefixes   []string
	exactPaths []string
	methods    []string
	customPath bool
}

// WithAllowedPrefixes 设置允许放行的路径前缀（如 "/api/"）。
// 一旦调用 WithAllowedPrefixes 或 WithAllowedExactPaths，将替换默认的路径白名单。
func WithAllowedPrefixes(prefixes ...string) JunkFilterOption {
	return func(c *junkFilterConfig) {
		if !c.customPath {
			c.prefixes = nil
			c.exactPaths = nil
			c.customPath = true
		}
		c.prefixes = append(c.prefixes, prefixes...)
	}
}

// WithAllowedExactPaths 设置允许放行的精确路径（如 "/health"、"/metrics"）。
// 一旦调用 WithAllowedPrefixes 或 WithAllowedExactPaths，将替换默认的路径白名单。
func WithAllowedExactPaths(paths ...string) JunkFilterOption {
	return func(c *junkFilterConfig) {
		if !c.customPath {
			c.prefixes = nil
			c.exactPaths = nil
			c.customPath = true
		}
		c.exactPaths = append(c.exactPaths, paths...)
	}
}

// WithAllowedMethods 覆盖允许放行的 HTTP 方法集合（默认 GET、POST、OPTIONS）。
// 非允许集合内的方法直接返回 405 并附带 Allow 头。
func WithAllowedMethods(methods ...string) JunkFilterOption {
	return func(c *junkFilterConfig) {
		c.methods = methods
	}
}

// JunkFilter 零成本前置垃圾流量拦截中间件。
//
// 路径白名单（默认前缀 "/api/" + 精确路径 "/health"、"/livez"、"/readyz"、"/metrics"）不匹配直接 404；
// 命中路径但方法不在允许集合（默认 GET、POST、OPTIONS）直接 405 + Allow 头。
// 拦截发生在建日志作用域、读请求体、扣 Redis 限流配额、打访问日志之前，仅累加内存计数器 http_junk_dropped_total{method}。
func JunkFilter(opts ...JunkFilterOption) gin.HandlerFunc {
	cfg := junkFilterConfig{
		prefixes:   []string{"/api/"},
		exactPaths: []string{"/health", "/livez", "/readyz", "/metrics"},
		methods:    []string{http.MethodGet, http.MethodPost, http.MethodOptions},
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	exactSet := make(map[string]struct{}, len(cfg.exactPaths))
	for _, p := range cfg.exactPaths {
		exactSet[p] = struct{}{}
	}
	methodSet := make(map[string]struct{}, len(cfg.methods))
	for _, m := range cfg.methods {
		methodSet[m] = struct{}{}
	}
	allowHeader := strings.Join(cfg.methods, ", ")
	prefixes := cfg.prefixes

	matchPath := func(path string) bool {
		if _, ok := exactSet[path]; ok {
			return true
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(path, prefix) {
				return true
			}
		}
		return false
	}

	return func(c *gin.Context) {
		if !matchPath(c.Request.URL.Path) {
			junkDroppedTotal.WithLabelValues(junkMetricMethod(c.Request.Method)).Inc()
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		if _, ok := methodSet[c.Request.Method]; ok {
			c.Next()
			return
		}
		junkDroppedTotal.WithLabelValues(junkMetricMethod(c.Request.Method)).Inc()
		if allowHeader != "" {
			c.Header("Allow", allowHeader)
		}
		c.AbortWithStatus(http.StatusMethodNotAllowed)
	}
}

func junkMetricMethod(method string) string {
	switch method {
	case http.MethodGet,
		http.MethodHead,
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
		http.MethodConnect,
		http.MethodOptions,
		http.MethodTrace:
		return method
	default:
		return junkMetricMethodOther
	}
}
