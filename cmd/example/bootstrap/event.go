package bootstrap

import (
	exampleevent "github.com/boloc/go-frame-server/v2/cmd/example/event"
	"github.com/boloc/go-frame-server/v2/pkg/frame"
	"github.com/prometheus/client_golang/prometheus"
)

// SetupEvent 登记示例订阅，把事件总线注册进 Frame，并挂上 event_* 指标。
// 注册位置：处理函数依赖的客户端之后、定时任务和 Gin 之前。
func SetupEvent(f *frame.Frame) {
	exampleevent.Register()
	f.RegisterComponent(exampleevent.Bus)
	prometheus.MustRegister(exampleevent.Bus.Collectors()...)
}
