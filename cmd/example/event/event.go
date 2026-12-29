// Package event 是本示例的进程内事件接线层：登记总线、订阅名和只打日志的处理函数。
package event

import (
	"context"
	"time"

	"github.com/boloc/go-frame-server/v2/pkg/frame/event"
	"github.com/boloc/go-frame-server/v2/pkg/frame/webx"
	"github.com/boloc/go-frame-server/v2/pkg/logger"
	"github.com/gin-gonic/gin"
)

// DemoNote 示例用的无害事件，逐条订阅只打日志。
type DemoNote struct {
	Message string
}

// DemoView 示例用的无害事件，批量订阅只打条数。
type DemoView struct {
	Path string
}

// Bus 本示例的事件总线单例。订阅必须在 Frame.Start 之前完成。
var Bus = event.New(event.WithDrainTimeout(5 * time.Second))

// Register 登记示例订阅。只应在启动装配时调用一次。
func Register() {
	event.Subscribe(Bus, "demo-note", handleNote)
	event.SubscribeBatch(Bus, "demo-view", handleViews,
		event.WithBatchSize(8),
		event.WithFlushInterval(200*time.Millisecond),
	)
}

func handleNote(_ context.Context, e DemoNote) error {
	logger.Info("example: demo note", logger.String("message", e.Message))
	return nil
}

func handleViews(_ context.Context, items []DemoView) error {
	logger.Info("example: demo views", logger.Int("count", len(items)))
	return nil
}

// PublishDemo 发布一条逐条事件和一条批量事件。接口返回后由订阅者异步处理。
func PublishDemo(ctx context.Context, message, path string) {
	event.Publish(Bus, ctx, DemoNote{Message: message})
	event.Publish(Bus, ctx, DemoView{Path: path})
}

// DemoHandler 发布示例事件。接口立刻返回，订阅者异步打日志。
//
//	GET /test/event
//	curl -H "X-Demo-Token: x" localhost:10006/test/event
func DemoHandler(c *gin.Context) {
	PublishDemo(c.Request.Context(), "hello", "/test/event")
	webx.Success(c, gin.H{
		"published": []string{"DemoNote", "DemoView"},
		"hint":      "处理是异步的，看进程日志 example: demo note / example: demo views",
	})
}
