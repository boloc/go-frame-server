# 进程内事件通知

状态：v2.4.0 起提供。包路径 `pkg/frame/event`。示例见 `cmd/example/event` 与 `GET /test/event`。

## 1. 它是什么

业务代码只发布「发生了什么」，订阅者各自处理。发布方不知道有几个订阅者，订阅者失败也不影响接口结果。

```go
// 好友申请已入库，发一个事件，接口直接返回。
event.Publish(bus, ctx, FriendRequested{FromUID: fromUID, ToUserID: toID})
```

事件只在本进程内传递。要通知别的进程（例如长连接网关），由订阅者自己调用。

## 2. 会不会丢

**会丢。** 事件放在内存队列里，每个订阅者最多处理一次，失败不重试。

| 场景 | 结果 | 能否告警 |
| --- | --- | --- |
| 正常停机、发版 | 在排空时限内处理完，超时的丢弃 | 写日志，告警尽力发送 |
| 队列已满 | 丢弃新事件 | 能 |
| 处理报错、超时、panic | 放弃该事件 | 能 |
| 启动前发布 | 丢弃，计数保留到启动后上报 | 能 |
| 停止后发布 | 丢弃，限频 Warn（带累计计数） | 能 |
| 进程崩溃、`kill -9`、断电 | 排队中和处理中的全部丢失 | 不能 |

适合通知、行为统计、缓存预热。扣款、发货、积分、对账数据不能用，需要先随业务事务落库（Outbox）或写入消息队列。

## 3. 接口

```go
bus := event.New(event.WithDrainTimeout(5 * time.Second))
f.RegisterComponent(bus)

// 逐条处理
event.Subscribe(bus, "ws", func(ctx context.Context, e FriendRequested) error {
    return notifyWS(ctx, e)
},
    event.WithWorkers(4),                // 同时处理数
    event.WithQueueSize(1024),           // 排队上限
    event.WithTimeout(3*time.Second),    // 单次处理时限
)

// 批量处理
event.SubscribeBatch(bus, "track", func(ctx context.Context, items []PageViewed) error {
    return saveViews(ctx, items)
},
    event.WithBatchSize(500),
    event.WithFlushInterval(time.Second),
)

event.Publish(bus, ctx, FriendRequested{})
```

- 事件是普通结构体，按静态类型匹配订阅者。用 `any` 变量发布不会命中订阅者。
- 订阅只能在启动前完成，启动后订阅会 panic。订阅名全局唯一，只用固定字符串。
- 空名、重名、handler 为 nil 时订阅 panic。Workers、QueueSize、Timeout 等数值非法时 `Start` 返回 error。
- 没有订阅者时 `Publish` 什么也不做。
- `Bus` 是实例，框架不提供全局默认实例。

默认值：

| 选项 | 逐条 | 批量 |
| --- | --- | --- |
| 同时处理数 | 4 | 1 |
| 排队上限 | 1024 | 10000 |
| 处理时限 | 3 秒 | 3 秒 |
| 批大小、最长等待 | | 500、1 秒 |

停机排空时限是总线级选项，默认 5 秒，用 `WithDrainTimeout` 设置。`Bus` 必须用 `New` 创建。`Bus` 实现 `frame.Component`。指标用 `bus.Collectors()` 交给 Prometheus 注册。多个 `Bus` 注册进同一个 registry 时，用 `prometheus.WrapRegistererWith` 加标签，避免同名指标冲突。

## 4. 队列满了怎么办

先排队，队列也满了才丢。默认直接丢，接口速度不受影响。

个别订阅者可以设置满了等一会儿：

```go
event.WithBlockTimeout(100 * time.Millisecond)
```

`Publish` 最多等这么久，超时仍然丢。多个订阅者都设置时，等待时间会累加。停机时等待立即结束。

队列不设成无限：处理方变慢时内存会一直涨，直到进程崩溃。

## 5. 处理能力

每秒处理量约等于同时处理数除以单次耗时。

埋点这类高频事件必须用批量订阅。假设写一次库 10 毫秒（估算，需压测确认）：

| 写法 | 每秒约 |
| --- | --- |
| 逐条写，4 个并发 | 400 条 |
| 500 条一批，1 个并发 | 5 万条 |

其他注意：

- 处理里要查库时会和接口抢连接，并发总数应明显小于数据库最大连接数。
- 队列经常满，说明处理跟不上，加大并发或批量，或解决下游慢的问题。

## 6. 丢弃和失败通知

日志之外，默认走 `pkg/alert`，项目用 `alert.SetHook` 接飞书等渠道。

通知按订阅者合并，每分钟最多一次，避免队列满时刷屏：

```text
订阅者 track 丢弃 3200 条，原因 queue_full
```

某个订阅者需要别的处理方式时：

```go
event.WithOnDrop(func(ctx context.Context, r event.DropReport) {
    // r.Subscriber、r.Reason、r.Count
})
```

它替换该订阅者的默认告警，日志照写。原因取值：`queue_full`、`stopped`、`drain_timeout`、`failed`。停机时把未报告的数量补报一次。`DropReport` 只有数量，不含事件内容。

上报时先写完所有订阅者的日志，再调回调。回调带超时 `ctx`。同一订阅者同一时刻最多一个 `OnDrop` 在跑，避免 Restart 后堆积。

## 7. 处理函数里的 `ctx`

`ctx` 是全新的，不引用请求 `ctx`。框架把请求体挂在请求 `ctx` 上，沿用它会让排队期间的请求体无法回收。

| 内容 | 逐条 | 批量 |
| --- | --- | --- |
| 请求 ID、客户端 IP、User-Agent | 带 | 不带 |
| 应用自己放的值 | 默认不带 | 不带 |
| 时限、停机取消 | 有 | 有 |

处理方需要的数据放进事件字段里。很多订阅者都要读同一类应用值时，建总线时用 `event.WithCarry` 注册复制函数：

```go
event.WithCarry(func(src context.Context) func(context.Context) context.Context {
    rc := reqctx.FromContext(src)
    userID, _ := rc.Get("user_id") // 按值取出，不保留 src
    return func(dst context.Context) context.Context {
        copied := *reqctx.FromContext(dst)
        copied.Set("user_id", userID)
        return reqctx.NewContext(dst, &copied)
    }
})
```

`apply` 必须返回非 nil、且从 `dst` 派生的 ctx。

超时只能取消 `ctx`。处理函数里的数据库和网络调用必须传它，否则会一直占住并发名额。

## 8. 发布方要注意

- 事务**提交后**再发布。
- 事件字段传值。指针、切片、map 在发布后不要再改，多个订阅者共享它们。
- 不把 `*gin.Context`、请求体、事务对象放进事件。
- 不保证处理顺序。需要顺序的数据自己带序号。

## 9. 停机

注册顺序固定为：

```text
日志 → MySQL / Redis / ClickHouse → 处理函数依赖的客户端 → event → 定时任务 → Gin
```

停机按反序：先停 Gin 和定时任务，再处理完队列，最后关闭依赖。处理函数要用的任何客户端，都必须晚于事件总线关闭。

所有订阅者同时排空，共用一个时限，取传入 `Stop` 的 ctx 截止与 `DrainTimeout` 的较早者。超时后取消处理中的任务，再给一段很短的宽限（默认 50 毫秒）等 worker 把计数写完，然后丢弃仍排队的事件并补报。`Stop` 总耗时不超过上述时限加这段宽限。不等待不响应 ctx 的处理函数。并发的第二个 `Stop` 在等锁时也遵守自己的 ctx。排空期间处理函数再发布的事件按 `stopped` 丢弃。

### Docker

`docker restart` 和重建容器会先发 `SIGTERM`，默认只等 10 秒就强杀。

- 启动命令用 `CMD ["./app"]` 形式，保证进程收到信号。
- 等待时间要大于应用的停机时限，例如框架时限 30 秒时设 `stop_grace_period: 40s` 或 `--stop-timeout 40`。

## 10. 并发与内存要求

- worker、reporter 只在 `Start` 时创建，数量固定，不按事件创建。`OnDrop` 回调在独立 goroutine 里跑，同一订阅者同时最多一个。
- `Publish` 与 `Stop` 互斥，不会向已关闭的队列写入。`Stop` 先唤醒等待中的 `Publish`，避免互相等待。
- 每次 `Start` 新建队列和取消函数，支持 `Frame.Restart`，订阅关系保留。未上报的丢弃计数不清空。
- 排空超时后立刻再 `Start` 时，旧处理函数可能尚未返回，`event_workers_busy` 可能暂时超过 `Workers`。
- 每次处理结束调用 `cancel`。每批用新切片，不复用底层数组。
- 处理函数 panic 由框架 recover。
- 内存上限约为：每个订阅者的（队列容量 + 并发数 × 批大小）× 单个事件大小。

## 11. 指标

| 指标 | 类型 | 标签 |
| --- | --- | --- |
| `event_publish_total` | Counter | `event`, `subscriber`, `result` |
| `event_handle_total` | Counter | `subscriber`, `result` |
| `event_handle_duration_seconds` | Histogram | `subscriber` |
| `event_queue_depth` | Gauge | `subscriber` |
| `event_workers_busy` | Gauge | `subscriber` |

发布结果：`queued`、`full`、`stopped`。处理结果：`ok`、`error`、`timeout`、`panic`、`discarded`。批量订阅按事件条数计。`event` 标签是带包名的类型字符串。`event_queue_depth` 在采集时读队列长度。

## 12. 不做的事

重试、持久化、跨进程投递、同步订阅、按 key 排序、延迟事件。定时执行用 `pkg/frame/cron`。业务事件类型由应用定义。

## 13. 实现计划

### 阶段一：框架

`pkg/frame/event` 已实现逐条订阅、批量订阅、停机、告警、指标。测试覆盖多订阅者、队列满、`Publish` 与 `Stop` 并发、排空与重启、批量触发、通知合并、请求 `ctx` 回收和 goroutine 退出。

### 阶段二：示例与发版

`cmd/example` 已接逐条与批量各一个无害事件，`README.md` 已补说明。发版不在本文档范围。

### 阶段三：IM 接入

1. 把 `connpush.Shutdown` 从 `BeforeStop` 移到事件总线之后关闭。现在的写法早于 Gin 停止，停机期间的推送会丢。这一项不依赖框架，可以先做。
2. 部署配置加停机等待时间。
3. 好友事件作为第一个接入点，订阅者调用现有 `connpush`。
4. 消息推送暂不改。

`connpush` 自带队列且不返回错误，经它发送的失败不计入事件指标。
