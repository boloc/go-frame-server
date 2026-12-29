package event

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/boloc/go-frame-server/v2/pkg/alert"
	"github.com/boloc/go-frame-server/v2/pkg/frame/reqctx"
	"github.com/boloc/go-frame-server/v2/pkg/logger"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	defaultDrainTimeout   = 5 * time.Second
	defaultStopGrace      = 50 * time.Millisecond
	defaultOnDropTimeout  = time.Second
	defaultWorkers        = 4
	defaultQueueSize      = 1024
	defaultTimeout        = 3 * time.Second
	defaultBatchWorkers   = 1
	defaultBatchQueueSize = 10000
	defaultBatchSize      = 500
	defaultFlushInterval  = time.Second
	defaultReportInterval = time.Minute
	defaultStoppedWarn    = time.Minute

	reasonQueueFull    = "queue_full"
	reasonStopped      = "stopped"
	reasonDrainTimeout = "drain_timeout"
	reasonFailed       = "failed"

	resultQueued    = "queued"
	resultFull      = "full"
	resultStopped   = "stopped"
	resultOK        = "ok"
	resultError     = "error"
	resultTimeout   = "timeout"
	resultPanic     = "panic"
	resultDiscarded = "discarded"
)

// CarryFunc 在 Publish 协程里从发布方 ctx 取值，返回的函数在处理时应用到任务 ctx。
// 返回的函数不得再引用 src。apply 必须返回非 nil 的 dst 派生 ctx。
type CarryFunc func(src context.Context) func(dst context.Context) context.Context

// DropReport 一次合并后的丢弃或失败通知，只有数量，不含事件内容。
type DropReport struct {
	Subscriber string // 订阅名
	Reason     string // queue_full / stopped / drain_timeout / failed
	Count      int64  // 合并后的条数
}

// DropHandler 替换某个订阅者的默认告警。日志仍会写。回调带超时 ctx，应尽快返回。
type DropHandler func(ctx context.Context, r DropReport)

// Option 配置 Bus。
type Option func(*Bus)

// SubOption 配置单个订阅者。
type SubOption func(*subscriber)

// WithDrainTimeout 设置停机排空时限。未设置时默认 5 秒。实际等待取传入 ctx 截止与该时限的较早者。
func WithDrainTimeout(d time.Duration) Option {
	return func(b *Bus) {
		b.drainTimeout = d
		b.drainSet = true
	}
}

// WithCarry 注册从发布方 ctx 复制应用值的函数。可多次调用，按注册顺序应用。
// 取值发生在 Publish 协程、总线锁外，处理时再写到任务 ctx 上。批量订阅不应用。
func WithCarry(fn CarryFunc) Option {
	return func(b *Bus) {
		if fn != nil {
			b.carry = append(b.carry, fn)
		}
	}
}

// WithWorkers 设置同时处理数。逐条默认 4，批量默认 1。
func WithWorkers(n int) SubOption {
	return func(s *subscriber) {
		s.workers = n
		s.workersSet = true
	}
}

// WithQueueSize 设置排队上限。逐条默认 1024，批量默认 10000。
func WithQueueSize(n int) SubOption {
	return func(s *subscriber) {
		s.queueSize = n
		s.queueSet = true
	}
}

// WithTimeout 设置单次处理时限。默认 3 秒。超时只取消任务 ctx。
func WithTimeout(d time.Duration) SubOption {
	return func(s *subscriber) {
		s.timeout = d
		s.timeoutSet = true
	}
}

// WithBatchSize 设置批量订阅的批大小。默认 500。逐条订阅忽略该选项。
func WithBatchSize(n int) SubOption {
	return func(s *subscriber) {
		s.batchSize = n
		s.batchSet = true
	}
}

// WithFlushInterval 设置批量订阅未满一批时的最长等待。默认 1 秒。逐条订阅忽略该选项。
func WithFlushInterval(d time.Duration) SubOption {
	return func(s *subscriber) {
		s.flushInterval = d
		s.flushSet = true
	}
}

// WithBlockTimeout 设置队列满时 Publish 最多再等多久。默认 0，满了立即丢弃。
// 多个订阅者都设置时，等待时间会累加。停机时等待立即结束。
func WithBlockTimeout(d time.Duration) SubOption {
	return func(s *subscriber) {
		s.blockTimeout = d
		s.blockSet = true
	}
}

// WithOnDrop 替换该订阅者的默认告警。日志照写。
func WithOnDrop(fn DropHandler) SubOption {
	return func(s *subscriber) {
		s.onDrop = fn
	}
}

// Bus 进程内事件总线，实现 frame.Component。
type Bus struct {
	drainTimeout time.Duration
	drainSet     bool
	carry        []CarryFunc

	gate chan struct{}
	mu   sync.RWMutex

	started bool
	running bool
	run     *runState

	subs   []*subscriber
	byType map[reflect.Type][]*subscriber
	names  map[string]struct{}

	reportInterval    time.Duration
	stoppedWarnEvery  time.Duration
	stopGrace         time.Duration
	onDropTimeout     time.Duration
	lastStoppedWarnNs atomic.Int64
	stoppedDrops      atomic.Int64

	publishTotal  *prometheus.CounterVec
	handleTotal   *prometheus.CounterVec
	handleSeconds *prometheus.HistogramVec
	queueDepth    prometheus.Collector
	workersBusy   *prometheus.GaugeVec
}

// runState 一次 Start 的运行状态。Stop 后再 Start 会换一套。队列归本次运行所有。
type runState struct {
	stopping chan struct{}
	stopOnce sync.Once

	taskCtx    context.Context
	taskCancel context.CancelFunc

	discard atomic.Bool
	queues  map[*subscriber]chan job

	wg          sync.WaitGroup
	workersDone chan struct{}

	reportStop   chan struct{}
	reportDone   chan struct{}
	reportBudget atomic.Int64
}

type job struct {
	payload any
	req     *reqctx.RequestContext
	applies []func(context.Context) context.Context
}

type dropAcc struct {
	mu     sync.Mutex
	counts map[string]int64
}

type subscriber struct {
	name      string
	eventName string
	batch     bool

	workers       int
	workersSet    bool
	queueSize     int
	queueSet      bool
	timeout       time.Duration
	timeoutSet    bool
	batchSize     int
	batchSet      bool
	flushInterval time.Duration
	flushSet      bool
	blockTimeout  time.Duration
	blockSet      bool
	onDrop        DropHandler

	handle      func(ctx context.Context, payload any) error
	handleBatch func(ctx context.Context, payloads []any) error

	drops dropAcc

	onDropMu   sync.Mutex
	onDropBusy bool

	bus *Bus
}

type queueDepthCollector struct {
	bus  *Bus
	desc *prometheus.Desc
}

func (c *queueDepthCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.desc
}

func (c *queueDepthCollector) Collect(ch chan<- prometheus.Metric) {
	c.bus.mu.RLock()
	defer c.bus.mu.RUnlock()
	run := c.bus.run
	for _, s := range c.bus.subs {
		depth := 0.0
		if run != nil {
			if q := run.queues[s]; q != nil {
				depth = float64(len(q))
			}
		}
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, depth, s.name)
	}
}

// New 创建事件总线。drainTimeout 未设置时默认 5 秒。
func New(opts ...Option) *Bus {
	b := &Bus{
		drainTimeout:     defaultDrainTimeout,
		gate:             make(chan struct{}, 1),
		byType:           make(map[reflect.Type][]*subscriber),
		names:            make(map[string]struct{}),
		reportInterval:   defaultReportInterval,
		stoppedWarnEvery: defaultStoppedWarn,
		stopGrace:        defaultStopGrace,
		onDropTimeout:    defaultOnDropTimeout,
		publishTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "event_publish_total",
			Help: "事件发布次数，按 event、subscriber、result(queued/full/stopped) 分类",
		}, []string{"event", "subscriber", "result"}),
		handleTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "event_handle_total",
			Help: "事件处理次数，按 subscriber、result(ok/error/timeout/panic/discarded) 分类；批量按条数计",
		}, []string{"subscriber", "result"}),
		handleSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "event_handle_duration_seconds",
			Help:    "订阅者单次处理耗时（秒）；批量按一批一次",
			Buckets: prometheus.DefBuckets,
		}, []string{"subscriber"}),
		workersBusy: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "event_workers_busy",
			Help: "订阅者当前正在处理的并发数。排空超时后立刻 Start 时，旧处理函数可能尚未返回，读数可能暂时超过 Workers",
		}, []string{"subscriber"}),
	}
	b.gate <- struct{}{}
	b.queueDepth = &queueDepthCollector{
		bus: b,
		desc: prometheus.NewDesc(
			"event_queue_depth",
			"订阅者当前排队事件数",
			[]string{"subscriber"},
			nil,
		),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// Collectors 返回需要注册到 Prometheus 的采集器。
func (b *Bus) Collectors() []prometheus.Collector {
	b.mustNew()
	return []prometheus.Collector{
		b.publishTotal,
		b.handleTotal,
		b.handleSeconds,
		b.queueDepth,
		b.workersBusy,
	}
}

// Subscribe 注册逐条处理的订阅者。name 全局唯一。只能在首次 Start 之前调用。
// 空名、重名、handler 为 nil 时 panic。
func Subscribe[T any](bus *Bus, name string, handler func(ctx context.Context, evt T) error, opts ...SubOption) {
	if handler == nil {
		panic("event: handler is nil")
	}
	s := newSubscriber(bus, name, false, opts)
	s.handle = func(ctx context.Context, payload any) error {
		return handler(ctx, payload.(T))
	}
	bus.addSubscriber(s, reflect.TypeFor[T]())
}

// SubscribeBatch 注册批量处理的订阅者。默认 1 个并发。只能在首次 Start 之前调用。
// 空名、重名、handler 为 nil 时 panic。批量任务 ctx 不带请求信息。
func SubscribeBatch[T any](bus *Bus, name string, handler func(ctx context.Context, items []T) error, opts ...SubOption) {
	if handler == nil {
		panic("event: handler is nil")
	}
	s := newSubscriber(bus, name, true, opts)
	s.handleBatch = func(ctx context.Context, payloads []any) error {
		items := make([]T, len(payloads))
		for i, p := range payloads {
			items[i] = p.(T)
		}
		return handler(ctx, items)
	}
	bus.addSubscriber(s, reflect.TypeFor[T]())
}

func newSubscriber(bus *Bus, name string, batch bool, opts []SubOption) *subscriber {
	if bus == nil {
		panic("event: bus is nil")
	}
	if name == "" {
		panic("event: subscriber name is empty")
	}
	s := &subscriber{
		name:  name,
		batch: batch,
		bus:   bus,
		drops: dropAcc{counts: make(map[string]int64)},
	}
	if batch {
		s.workers = defaultBatchWorkers
		s.queueSize = defaultBatchQueueSize
		s.batchSize = defaultBatchSize
		s.flushInterval = defaultFlushInterval
	} else {
		s.workers = defaultWorkers
		s.queueSize = defaultQueueSize
	}
	s.timeout = defaultTimeout
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (b *Bus) addSubscriber(s *subscriber, typ reflect.Type) {
	b.mustNew()
	if !b.lockGate(context.Background()) {
		panic("event: subscribe blocked")
	}
	defer b.unlockGate()
	if b.started {
		panic("event: subscribe after start")
	}
	if _, exists := b.names[s.name]; exists {
		panic("event: subscriber name " + s.name + " already registered")
	}
	s.eventName = typeName(typ)
	b.mu.Lock()
	b.names[s.name] = struct{}{}
	b.subs = append(b.subs, s)
	b.byType[typ] = append(b.byType[typ], s)
	b.mu.Unlock()
}

func typeName(t reflect.Type) string {
	if t == nil {
		return ""
	}
	return t.String()
}

func (b *Bus) mustNew() {
	if b == nil || b.gate == nil || b.byType == nil || b.names == nil {
		panic("event: Bus must be created with New")
	}
}

func (s *subscriber) validate() error {
	if s.workersSet && s.workers <= 0 {
		return fmt.Errorf("event: 订阅者 %q 的 Workers 必须大于 0", s.name)
	}
	if s.queueSet && s.queueSize <= 0 {
		return fmt.Errorf("event: 订阅者 %q 的 QueueSize 必须大于 0", s.name)
	}
	if s.timeoutSet && s.timeout <= 0 {
		return fmt.Errorf("event: 订阅者 %q 的 Timeout 必须大于 0", s.name)
	}
	if s.blockSet && s.blockTimeout < 0 {
		return fmt.Errorf("event: 订阅者 %q 的 BlockTimeout 不能为负数", s.name)
	}
	if s.batch {
		if s.batchSet && s.batchSize <= 0 {
			return fmt.Errorf("event: 订阅者 %q 的 BatchSize 必须大于 0", s.name)
		}
		if s.flushSet && s.flushInterval <= 0 {
			return fmt.Errorf("event: 订阅者 %q 的 FlushInterval 必须大于 0", s.name)
		}
	}
	if s.workers <= 0 || s.queueSize <= 0 || s.timeout <= 0 {
		return fmt.Errorf("event: 订阅者 %q 的配置非法", s.name)
	}
	if s.batch && (s.batchSize <= 0 || s.flushInterval <= 0) {
		return fmt.Errorf("event: 订阅者 %q 的批量配置非法", s.name)
	}
	return nil
}

func (b *Bus) lockGate(ctx context.Context) bool {
	select {
	case <-b.gate:
		return true
	default:
	}
	select {
	case <-b.gate:
		return true
	case <-ctx.Done():
		return false
	}
}

func (b *Bus) unlockGate() {
	b.gate <- struct{}{}
}

// Start 校验订阅配置并拉起固定数量的 worker 与 reporter。重复 Start 安全。
// 不清空尚未上报的丢弃计数。
func (b *Bus) Start(context.Context) error {
	b.mustNew()
	if !b.lockGate(context.Background()) {
		return fmt.Errorf("event: Start 未能取得生命周期锁")
	}
	defer b.unlockGate()
	if b.running {
		return nil
	}
	if b.drainSet && b.drainTimeout <= 0 {
		return fmt.Errorf("event: DrainTimeout 必须大于 0")
	}
	if b.drainTimeout <= 0 {
		b.drainTimeout = defaultDrainTimeout
	}
	for _, s := range b.subs {
		if err := s.validate(); err != nil {
			return err
		}
	}

	taskCtx, taskCancel := context.WithCancel(context.Background())
	run := &runState{
		stopping:    make(chan struct{}),
		taskCtx:     taskCtx,
		taskCancel:  taskCancel,
		queues:      make(map[*subscriber]chan job, len(b.subs)),
		workersDone: make(chan struct{}),
		reportStop:  make(chan struct{}),
		reportDone:  make(chan struct{}),
	}

	b.mu.Lock()
	for _, s := range b.subs {
		run.queues[s] = make(chan job, s.queueSize)
	}
	b.run = run
	b.running = true
	b.started = true
	subs := append([]*subscriber(nil), b.subs...)
	b.mu.Unlock()

	for _, s := range subs {
		q := run.queues[s]
		for range s.workers {
			run.wg.Go(func() {
				s.serve(run, q)
			})
		}
	}
	go func() {
		run.wg.Wait()
		close(run.workersDone)
	}()
	go b.reportLoop(run)

	logger.Info("event: bus started", logger.Int("subscribers", len(subs)))
	return nil
}

// Stop 停止接收新事件并排空队列。从未 Start、重复 Stop 均安全。
// 总耗时受 min(传入 ctx 截止, DrainTimeout) 加一段很短宽限约束。
// 并发的第二个 Stop 在等锁时也遵守自己的 ctx。
func (b *Bus) Stop(ctx context.Context) error {
	b.mustNew()
	if ctx == nil {
		ctx = context.Background()
	}
	if !b.lockGate(ctx) {
		return ctx.Err()
	}
	defer b.unlockGate()
	if !b.running || b.run == nil {
		return nil
	}
	run := b.run

	// 先唤醒持读锁等待中的 Publish，再拿写锁关队列，否则会死锁。
	run.stopOnce.Do(func() { close(run.stopping) })

	b.mu.Lock()
	b.running = false
	subs := b.subs
	for _, q := range run.queues {
		close(q)
	}
	b.mu.Unlock()

	drainWait := b.drainTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem < drainWait {
			drainWait = rem
		}
	}
	if drainWait < 0 {
		drainWait = 0
	}
	grace := b.stopGrace
	if grace <= 0 {
		grace = defaultStopGrace
	}
	deadline := time.Now().Add(drainWait + grace)
	// 宽限和补报不再跟随已经结束的调用方 ctx，但仍以宽限为上限。
	hold := context.WithoutCancel(ctx)

	if !waitDone(run.workersDone, drainWait, ctx) {
		run.discard.Store(true)
		run.taskCancel()
		_ = waitDone(run.workersDone, grace, hold)
		b.discardLeftover(run, subs)
	}

	remain := time.Until(deadline)
	if remain < grace {
		remain = grace
	}
	run.reportBudget.Store(int64(remain))
	close(run.reportStop)
	_ = waitDone(run.reportDone, remain, hold)

	run.taskCancel()

	b.mu.Lock()
	if b.run == run {
		b.run = nil
	}
	b.mu.Unlock()

	logger.Info("event: bus stopped")
	return nil
}

func waitDone(done <-chan struct{}, wait time.Duration, ctx context.Context) bool {
	if wait < 0 {
		wait = 0
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
}

func (b *Bus) discardLeftover(run *runState, subs []*subscriber) {
	for _, s := range subs {
		q := run.queues[s]
		if q == nil {
			continue
		}
		n := 0
		for {
			select {
			case _, ok := <-q:
				if !ok {
					if n > 0 {
						s.markDiscarded(n)
					}
					goto next
				}
				n++
			default:
				if n > 0 {
					s.markDiscarded(n)
				}
				goto next
			}
		}
	next:
	}
}

// Publish 把事件投递给该类型的全部订阅者。没有订阅者时什么也不做。
// 参数顺序是 bus、ctx、evt。任务 ctx 不引用这里的 ctx。
func Publish[T any](bus *Bus, ctx context.Context, evt T) {
	if bus == nil {
		return
	}
	bus.publish(ctx, evt)
}

func (b *Bus) publish[T any](ctx context.Context, evt T) {
	b.mustNew()
	typ := reflect.TypeFor[T]()

	// 用户 Carry 回调放在锁外，避免回调里再 Publish 或碰上 Stop 时递归读锁。
	var snapReq *reqctx.RequestContext
	var applies []func(context.Context) context.Context
	if len(b.carry) > 0 {
		snapReq = snapshotRequest(ctx)
		applies = b.captureCarry(ctx)
	}

	b.mu.RLock()
	defer b.mu.RUnlock()

	subs := b.byType[typ]
	if len(subs) == 0 {
		return
	}

	needSnap := false
	for _, s := range subs {
		if !s.batch {
			needSnap = true
			break
		}
	}
	if needSnap && snapReq == nil {
		snapReq = snapshotRequest(ctx)
	}

	run := b.run
	if !b.running || run == nil {
		b.dropStopped(subs, typeName(typ), 1)
		b.warnStopped()
		return
	}
	select {
	case <-run.stopping:
		b.dropStopped(subs, typeName(typ), 1)
		return
	default:
	}

	for _, s := range subs {
		j := job{payload: evt}
		if !s.batch {
			if snapReq != nil {
				copied := *snapReq
				j.req = &copied
			}
			j.applies = applies
		}
		s.enqueue(run, run.queues[s], j)
	}
}

func snapshotRequest(ctx context.Context) *reqctx.RequestContext {
	src := reqctx.FromContext(ctx)
	return &reqctx.RequestContext{
		RequestID: src.RequestID,
		ClientIP:  src.ClientIP,
		UserAgent: src.UserAgent,
	}
}

func (b *Bus) captureCarry(ctx context.Context) []func(context.Context) context.Context {
	if len(b.carry) == 0 {
		return nil
	}
	out := make([]func(context.Context) context.Context, 0, len(b.carry))
	for _, fn := range b.carry {
		apply := captureOneCarry(fn, ctx)
		if apply != nil {
			out = append(out, apply)
		}
	}
	return out
}

func captureOneCarry(fn CarryFunc, ctx context.Context) (apply func(context.Context) context.Context) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("event: WithCarry panicked",
				logger.Any("panic", r), logger.String("stack", string(debug.Stack())))
			apply = nil
		}
	}()
	return fn(ctx)
}

func (b *Bus) dropStopped(subs []*subscriber, eventName string, n int) {
	for _, s := range subs {
		b.publishTotal.WithLabelValues(eventName, s.name, resultStopped).Add(float64(n))
		s.addDrop(reasonStopped, int64(n))
	}
	b.stoppedDrops.Add(int64(n) * int64(len(subs)))
}

func (b *Bus) warnStopped() {
	every := b.stoppedWarnEvery
	if every <= 0 {
		every = defaultStoppedWarn
	}
	now := time.Now().UnixNano()
	last := b.lastStoppedWarnNs.Load()
	if last != 0 && now-last < every.Nanoseconds() {
		return
	}
	if !b.lastStoppedWarnNs.CompareAndSwap(last, now) {
		return
	}
	logger.Warn("event: publish while bus is not running",
		logger.Int64("count", b.stoppedDrops.Load()))
}

func (s *subscriber) enqueue(run *runState, q chan job, j job) {
	if q == nil {
		s.bus.publishTotal.WithLabelValues(s.eventName, s.name, resultStopped).Inc()
		s.addDrop(reasonStopped, 1)
		return
	}
	if trySend(q, j) {
		s.bus.publishTotal.WithLabelValues(s.eventName, s.name, resultQueued).Inc()
		return
	}
	if s.blockTimeout <= 0 {
		s.bus.publishTotal.WithLabelValues(s.eventName, s.name, resultFull).Inc()
		s.addDrop(reasonQueueFull, 1)
		return
	}

	timer := time.NewTimer(s.blockTimeout)
	defer timer.Stop()
	select {
	case q <- j:
		s.bus.publishTotal.WithLabelValues(s.eventName, s.name, resultQueued).Inc()
	case <-run.stopping:
		s.bus.publishTotal.WithLabelValues(s.eventName, s.name, resultStopped).Inc()
		s.addDrop(reasonStopped, 1)
	case <-timer.C:
		s.bus.publishTotal.WithLabelValues(s.eventName, s.name, resultFull).Inc()
		s.addDrop(reasonQueueFull, 1)
	}
}

func trySend(q chan job, j job) bool {
	select {
	case q <- j:
		return true
	default:
		return false
	}
}

func (s *subscriber) serve(run *runState, q <-chan job) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("event: worker panicked",
				logger.String("subscriber", s.name),
				logger.Any("panic", r),
				logger.String("stack", string(debug.Stack())))
		}
	}()
	if s.batch {
		s.serveBatch(run, q)
		return
	}
	s.serveOne(run, q)
}

func (s *subscriber) serveOne(run *runState, q <-chan job) {
	for j := range q {
		if run.discard.Load() {
			s.markDiscarded(1)
			continue
		}
		s.invokeOne(run, j)
	}
}

func (s *subscriber) serveBatch(run *runState, q <-chan job) {
	batch := make([]any, 0, s.batchSize)
	timer := time.NewTimer(s.flushInterval)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timerOn := false

	stopTimer := func() {
		if !timerOn {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timerOn = false
	}
	startTimer := func() {
		stopTimer()
		timer.Reset(s.flushInterval)
		timerOn = true
	}
	flush := func() {
		if len(batch) == 0 {
			return
		}
		items := batch
		batch = make([]any, 0, s.batchSize)
		stopTimer()
		if run.discard.Load() {
			s.markDiscarded(len(items))
			return
		}
		s.invokeBatch(run, items)
	}
	dropRest := func() {
		if len(batch) > 0 {
			s.markDiscarded(len(batch))
			batch = nil
		}
		for range q {
			s.markDiscarded(1)
		}
		stopTimer()
	}

	for {
		if run.discard.Load() {
			dropRest()
			return
		}

		select {
		case j, ok := <-q:
			if !ok {
				flush()
				stopTimer()
				return
			}
			if run.discard.Load() {
				s.markDiscarded(1)
				continue
			}
			batch = append(batch, j.payload)
			if len(batch) == 1 {
				startTimer()
			}
			if len(batch) >= s.batchSize {
				flush()
			}
		case <-timer.C:
			timerOn = false
			flush()
		case <-run.taskCtx.Done():
			dropRest()
			return
		}
	}
}

func (s *subscriber) invokeOne(run *runState, j job) {
	s.bus.workersBusy.WithLabelValues(s.name).Inc()
	start := time.Now()
	result, err, pan, stack, ctx := s.callOne(run, j)
	elapsed := time.Since(start)
	s.bus.workersBusy.WithLabelValues(s.name).Dec()
	s.bus.handleSeconds.WithLabelValues(s.name).Observe(elapsed.Seconds())
	s.finishHandle(run, ctx, result, err, pan, stack, elapsed, 1)
}

func (s *subscriber) invokeBatch(run *runState, items []any) {
	s.bus.workersBusy.WithLabelValues(s.name).Inc()
	start := time.Now()
	result, err, pan, stack, ctx := s.callBatch(run, items)
	elapsed := time.Since(start)
	s.bus.workersBusy.WithLabelValues(s.name).Dec()
	s.bus.handleSeconds.WithLabelValues(s.name).Observe(elapsed.Seconds())
	s.finishHandle(run, ctx, result, err, pan, stack, elapsed, len(items))
}

func (s *subscriber) taskContext(run *runState, j job) (context.Context, context.CancelFunc) {
	// 从本次运行的 taskCtx 派生：值挂在这条链上，取消由标准库转发，不再套自定义父 ctx。
	ctx := run.taskCtx
	if !s.batch {
		if j.req != nil {
			ctx = reqctx.NewContext(ctx, j.req)
		}
		for _, apply := range j.applies {
			if apply == nil {
				continue
			}
			next := apply(ctx)
			if next == nil {
				panic("event: WithCarry apply returned nil context")
			}
			ctx = next
		}
	}
	ctx = logger.NewScope(ctx)
	return context.WithTimeout(ctx, s.timeout)
}

func (s *subscriber) callOne(run *runState, j job) (result string, err error, pan any, stack []byte, ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			pan = r
			stack = debug.Stack()
			result = resultPanic
		}
	}()
	var cancel context.CancelFunc
	ctx, cancel = s.taskContext(run, j)
	defer cancel()
	err = s.handle(ctx, j.payload)
	if err == nil {
		return resultOK, nil, nil, nil, ctx
	}
	return classifyErr(ctx, err), err, nil, nil, ctx
}

func (s *subscriber) callBatch(run *runState, payloads []any) (result string, err error, pan any, stack []byte, ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			pan = r
			stack = debug.Stack()
			result = resultPanic
		}
	}()
	var cancel context.CancelFunc
	ctx, cancel = s.taskContext(run, job{})
	defer cancel()
	err = s.handleBatch(ctx, payloads)
	if err == nil {
		return resultOK, nil, nil, nil, ctx
	}
	return classifyErr(ctx, err), err, nil, nil, ctx
}

func classifyErr(ctx context.Context, err error) string {
	if ctx != nil && (errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded)) {
		return resultTimeout
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return resultTimeout
	}
	if ctx != nil && (errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled)) {
		return resultDiscarded
	}
	if errors.Is(err, context.Canceled) {
		return resultDiscarded
	}
	return resultError
}

func (s *subscriber) finishHandle(run *runState, ctx context.Context, result string, err error, pan any, stack []byte, elapsed time.Duration, n int) {
	if n <= 0 {
		return
	}
	if result == resultDiscarded && (run.discard.Load() || run.taskCtx.Err() != nil) {
		s.bus.handleTotal.WithLabelValues(s.name, resultDiscarded).Add(float64(n))
		s.addDrop(reasonDrainTimeout, int64(n))
		return
	}
	if result == resultDiscarded {
		result = resultError
	}

	s.bus.handleTotal.WithLabelValues(s.name, result).Add(float64(n))
	if result == resultOK {
		if ctx != nil {
			logger.EndScope(ctx)
		}
		return
	}

	var scopeFields []logger.Field
	if ctx != nil {
		scopeFields = logger.EndScope(ctx)
	}
	fields := []logger.Field{
		logger.String("subscriber", s.name),
		logger.Duration("elapsed", elapsed),
		logger.Int("count", n),
		logger.String("result", result),
	}
	if pan != nil {
		fields = append(fields, logger.Any("panic", pan))
		if len(stack) > 0 {
			fields = append(fields, logger.String("stack", string(stack)))
		}
	} else {
		fields = append(fields, logger.Err(err))
	}
	fields = append(fields, scopeFields...)
	logger.Error("event: handler failed", fields...)
	s.addDrop(reasonFailed, int64(n))
}

func (s *subscriber) markDiscarded(n int) {
	if n <= 0 {
		return
	}
	s.bus.handleTotal.WithLabelValues(s.name, resultDiscarded).Add(float64(n))
	s.addDrop(reasonDrainTimeout, int64(n))
}

func (s *subscriber) addDrop(reason string, n int64) {
	if n <= 0 {
		return
	}
	s.drops.mu.Lock()
	s.drops.counts[reason] += n
	s.drops.mu.Unlock()
}

func (s *subscriber) takeDrops() map[string]int64 {
	s.drops.mu.Lock()
	defer s.drops.mu.Unlock()
	if len(s.drops.counts) == 0 {
		return nil
	}
	out := s.drops.counts
	s.drops.counts = make(map[string]int64)
	return out
}

func (b *Bus) reportLoop(run *runState) {
	defer close(run.reportDone)
	interval := b.reportInterval
	if interval <= 0 {
		interval = defaultReportInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			b.flushReports(false, run.reportStop, 0)
		case <-run.reportStop:
			budget := time.Duration(run.reportBudget.Load())
			b.flushReports(true, nil, budget)
			return
		}
	}
}

func (b *Bus) flushReports(final bool, abort <-chan struct{}, budget time.Duration) {
	b.mu.RLock()
	subs := append([]*subscriber(nil), b.subs...)
	b.mu.RUnlock()

	grouped := make(map[*subscriber][]DropReport, len(subs))
	for _, s := range subs {
		counts := s.takeDrops()
		for reason, n := range counts {
			if n <= 0 {
				continue
			}
			report := DropReport{Subscriber: s.name, Reason: reason, Count: n}
			logger.Warn("event: subscriber drops",
				logger.String("subscriber", s.name),
				logger.String("reason", reason),
				logger.Int64("count", n))
			grouped[s] = append(grouped[s], report)
		}
	}
	if len(grouped) == 0 {
		return
	}

	timeout := b.onDropTimeout
	if timeout <= 0 {
		timeout = defaultOnDropTimeout
	}
	if final {
		if budget > 0 {
			timeout = budget
		} else if b.stopGrace > 0 {
			timeout = b.stopGrace
		}
	}

	var wg sync.WaitGroup
	for s, reports := range grouped {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			s.deliverDrops(ctx, reports, abort)
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-abort:
	}
}

func (s *subscriber) deliverDrops(ctx context.Context, reports []DropReport, abort <-chan struct{}) {
	if s.onDrop == nil {
		for _, report := range reports {
			alert.Notify(ctx, alert.Event{
				Scope:   "event",
				Name:    s.name,
				Message: fmt.Sprintf("订阅者 %s 丢弃 %d 条，原因 %s", s.name, report.Count, report.Reason),
				Fields: map[string]any{
					"reason": report.Reason,
					"count":  report.Count,
				},
			})
		}
		return
	}

	s.onDropMu.Lock()
	if s.onDropBusy {
		s.onDropMu.Unlock()
		for _, report := range reports {
			s.addDrop(report.Reason, report.Count)
		}
		return
	}
	s.onDropBusy = true
	s.onDropMu.Unlock()

	var next atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			s.onDropMu.Lock()
			s.onDropBusy = false
			s.onDropMu.Unlock()
		}()
		for i, report := range reports {
			if ctx.Err() != nil || aborted(abort) {
				next.Store(int64(i))
				return
			}
			s.invokeOnDrop(ctx, report)
			next.Store(int64(i + 1))
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	case <-abort:
	}
	for _, left := range reports[next.Load():] {
		s.addDrop(left.Reason, left.Count)
	}
}

func aborted(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (s *subscriber) invokeOnDrop(ctx context.Context, report DropReport) {
	defer func() {
		if r := recover(); r != nil {
			logger.Error("event: OnDrop panicked",
				logger.String("subscriber", s.name),
				logger.Any("panic", r),
				logger.String("stack", string(debug.Stack())))
		}
	}()
	s.onDrop(ctx, report)
}
