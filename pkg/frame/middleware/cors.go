package middleware

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

var defaultCORSAllowHeaders = []string{
	"Content-Type",
	"Content-Length",
	"Accept-Encoding",
	"X-CSRF-Token",
	"Authorization",
	"accept",
	"origin",
	"Cache-Control",
	"X-Requested-With",
	RequestIDHeader,
}

// CORSOption 配置 CORS 中间件。
type CORSOption func(*corsConfig)

type corsConfig struct {
	allowOrigins     []string
	allowMethods     []string
	allowHeaders     []string
	exposeHeaders    []string
	allowCredentials bool
	maxAge           time.Duration
}

// WithAllowOrigins 设置允许跨域的来源列表；默认 "*"（允许所有来源）。
// 指定具体域名列表时，响应按请求 Origin 精确匹配回显并附带 Vary: Origin。
func WithAllowOrigins(origins ...string) CORSOption {
	return func(c *corsConfig) {
		c.allowOrigins = origins
	}
}

// WithAllowMethods 设置预检允许的 HTTP 方法；默认 GET、POST、PUT、PATCH、DELETE、OPTIONS。
func WithAllowMethods(methods ...string) CORSOption {
	return func(c *corsConfig) {
		c.allowMethods = methods
	}
}

// WithAllowHeaders 完整替换预检允许的请求头列表。只需在默认常用头基础上追加业务头时用 WithExtraAllowHeaders。
func WithAllowHeaders(headers ...string) CORSOption {
	return func(c *corsConfig) {
		c.allowHeaders = headers
	}
}

// WithExtraAllowHeaders 在默认允许请求头基础上追加业务自定义请求头（自动去重）。
func WithExtraAllowHeaders(headers ...string) CORSOption {
	return func(c *corsConfig) {
		for _, h := range headers {
			if !slices.Contains(c.allowHeaders, h) {
				c.allowHeaders = append(c.allowHeaders, h)
			}
		}
	}
}

// WithExposeHeaders 设置允许浏览器前端脚本读取的响应头（如 "Authorization"）。
func WithExposeHeaders(headers ...string) CORSOption {
	return func(c *corsConfig) {
		c.exposeHeaders = headers
	}
}

// WithAllowCredentials 是否允许携带 Cookie 等凭证。
// 按浏览器规范，AllowOrigin 为 "*" 时不会写出 Access-Control-Allow-Credentials: true。
func WithAllowCredentials(allow bool) CORSOption {
	return func(c *corsConfig) {
		c.allowCredentials = allow
	}
}

// WithMaxAge 设置 OPTIONS 预检缓存时间，默认 24 小时。
func WithMaxAge(d time.Duration) CORSOption {
	return func(c *corsConfig) {
		c.maxAge = d
	}
}

// CORS 跨域中间件。
// 建议挂在访问日志、指标和限流之前：OPTIONS 预检直接返回 204，不走后续链路。
func CORS(opts ...CORSOption) gin.HandlerFunc {
	cfg := corsConfig{
		allowOrigins: []string{"*"},
		allowMethods: []string{
			http.MethodGet, http.MethodPost, http.MethodPut,
			http.MethodPatch, http.MethodDelete, http.MethodOptions,
		},
		allowHeaders: slices.Clone(defaultCORSAllowHeaders),
		maxAge:       24 * time.Hour,
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	wildcard := len(cfg.allowOrigins) == 1 && cfg.allowOrigins[0] == "*"
	originSet := make(map[string]struct{}, len(cfg.allowOrigins))
	for _, o := range cfg.allowOrigins {
		originSet[o] = struct{}{}
	}
	allowMethods := strings.Join(cfg.allowMethods, ", ")
	allowHeaders := strings.Join(cfg.allowHeaders, ", ")
	exposeHeaders := strings.Join(cfg.exposeHeaders, ", ")
	maxAge := ""
	if cfg.maxAge > 0 {
		maxAge = strconv.Itoa(int(cfg.maxAge.Seconds()))
	}

	return func(c *gin.Context) {
		h := c.Writer.Header()
		if wildcard {
			h.Set("Access-Control-Allow-Origin", "*")
		} else {
			h.Add("Vary", "Origin")
			if origin := c.GetHeader("Origin"); origin != "" {
				if _, ok := originSet[origin]; ok {
					h.Set("Access-Control-Allow-Origin", origin)
					if cfg.allowCredentials {
						h.Set("Access-Control-Allow-Credentials", "true")
					}
				}
			}
		}

		if exposeHeaders != "" {
			h.Set("Access-Control-Expose-Headers", exposeHeaders)
		}

		if c.Request.Method == http.MethodOptions {
			if allowMethods != "" {
				h.Set("Access-Control-Allow-Methods", allowMethods)
			}
			if allowHeaders != "" {
				h.Set("Access-Control-Allow-Headers", allowHeaders)
			}
			if maxAge != "" {
				h.Set("Access-Control-Max-Age", maxAge)
			}
			c.AbortWithStatus(http.StatusNoContent)
			return
		}
		c.Next()
	}
}
