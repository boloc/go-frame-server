package event

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/boloc/go-frame-server/v2/pkg/frame/reqctx"
	"github.com/boloc/go-frame-server/v2/pkg/logger"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type ping struct {
	N int
}

type pong struct {
	N int
}

type heavy struct {
	buf []byte
}

type heavyKey struct{}

func startBus(t *testing.T, bus *Bus) {
	t.Helper()
	if err := bus.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		_ = bus.Stop(context.Background())
	})
}

func waitUntil(t *testing.T, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func counterValue(t *testing.T, vec *prometheus.CounterVec, labels ...string) float64 {
	t.Helper()
	m, err := vec.GetMetricWithLabelValues(labels...)
	if err != nil {
		t.Fatalf("metric: %v", err)
	}
	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		t.Fatalf("write metric: %v", err)
	}
	return pb.GetCounter().GetValue()
}

func TestSubscribePanic(t *testing.T) {
	bus := New()
	assertPanic(t, func() {
		Subscribe[ping](bus, "", func(context.Context, ping) error { return nil })
	})
	assertPanic(t, func() {
		Subscribe[ping](bus, "a", nil)
	})
	Subscribe[ping](bus, "a", func(context.Context, ping) error { return nil })
	assertPanic(t, func() {
		Subscribe[pong](bus, "a", func(context.Context, pong) error { return nil })
	})
	startBus(t, bus)
	assertPanic(t, func() {
		Subscribe[ping](bus, "b", func(context.Context, ping) error { return nil })
	})
}

func TestStartInvalidConfig(t *testing.T) {
	bus := New()
	Subscribe[ping](bus, "bad", func(context.Context, ping) error { return nil }, WithWorkers(0))
	if err := bus.Start(context.Background()); err == nil {
		t.Fatal("expected Start error for Workers=0")
	}
	Subscribe[ping](New(), "x", func(context.Context, ping) error { return nil })

	bus2 := New(WithDrainTimeout(-time.Second))
	if err := bus2.Start(context.Background()); err == nil {
		t.Fatal("expected Start error for negative DrainTimeout")
	}
}

func TestNoSubscriberPublishNoop(t *testing.T) {
	bus := New()
	startBus(t, bus)
	Publish(bus, context.Background(), ping{N: 1})
}

func TestMultipleSubscribersIndependentAndPanicContinues(t *testing.T) {
	bus := New()
	var a, b atomic.Int64
	Subscribe[ping](bus, "a", func(context.Context, ping) error {
		n := a.Add(1)
		if n == 1 {
			panic("boom")
		}
		return nil
	}, WithWorkers(1), WithQueueSize(8))
	Subscribe[ping](bus, "b", func(context.Context, ping) error {
		b.Add(1)
		return nil
	}, WithWorkers(1), WithQueueSize(8))
	startBus(t, bus)

	Publish(bus, context.Background(), ping{N: 1})
	Publish(bus, context.Background(), ping{N: 2})
	waitUntil(t, time.Second, func() bool { return a.Load() == 2 && b.Load() == 2 })
	if got := counterValue(t, bus.handleTotal, "a", resultPanic); got != 1 {
		t.Fatalf("panic count=%v", got)
	}
}

func TestQueueFullDropsImmediately(t *testing.T) {
	bus := New()
	block := make(chan struct{})
	started := make(chan struct{})
	Subscribe[ping](bus, "slow", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-block
		return nil
	}, WithWorkers(1), WithQueueSize(1))
	startBus(t, bus)

	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2}) // fills queue
	begin := time.Now()
	Publish(bus, context.Background(), ping{N: 3})
	if time.Since(begin) > 50*time.Millisecond {
		t.Fatalf("default full path blocked for %s", time.Since(begin))
	}
	if got := counterValue(t, bus.publishTotal, "event.ping", "slow", resultFull); got != 1 {
		t.Fatalf("full=%v", got)
	}
	close(block)
}

func TestBlockTimeoutThenDrop(t *testing.T) {
	bus := New()
	block := make(chan struct{})
	started := make(chan struct{})
	Subscribe[ping](bus, "slow", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-block
		return nil
	}, WithWorkers(1), WithQueueSize(1), WithBlockTimeout(80*time.Millisecond))
	startBus(t, bus)

	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})
	begin := time.Now()
	Publish(bus, context.Background(), ping{N: 3})
	elapsed := time.Since(begin)
	if elapsed < 60*time.Millisecond {
		t.Fatalf("blocked too short: %s", elapsed)
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("blocked too long: %s", elapsed)
	}
	if got := counterValue(t, bus.publishTotal, "event.ping", "slow", resultFull); got != 1 {
		t.Fatalf("full=%v", got)
	}
	close(block)
}

func TestPublishStopConcurrentIncludingBlockedPublish(t *testing.T) {
	bus := New(WithDrainTimeout(200 * time.Millisecond))
	block := make(chan struct{})
	started := make(chan struct{})
	Subscribe[ping](bus, "slow", func(ctx context.Context, _ ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-block:
		case <-ctx.Done():
		}
		return nil
	}, WithWorkers(1), WithQueueSize(1), WithBlockTimeout(2*time.Second), WithTimeout(time.Second))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})

	blocked := make(chan struct{})
	go func() {
		close(blocked)
		Publish(bus, context.Background(), ping{N: 3})
	}()
	<-blocked
	time.Sleep(20 * time.Millisecond)

	stopDone := make(chan struct{})
	go func() {
		_ = bus.Stop(context.Background())
		close(stopDone)
	}()

	select {
	case <-stopDone:
	case <-time.After(time.Second):
		close(block)
		t.Fatal("Stop deadlocked with blocked Publish")
	}
	close(block)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			Publish(bus, context.Background(), ping{N: 4})
		})
	}
	wg.Wait()
}

func TestDrainAndRestart(t *testing.T) {
	bus := New(WithDrainTimeout(time.Second))
	var n atomic.Int64
	Subscribe[ping](bus, "drain", func(context.Context, ping) error {
		time.Sleep(20 * time.Millisecond)
		n.Add(1)
		return nil
	}, WithWorkers(1), WithQueueSize(8))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		Publish(bus, context.Background(), ping{N: i})
	}
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 3 {
		t.Fatalf("drained %d, want 3", n.Load())
	}

	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 9})
	waitUntil(t, time.Second, func() bool { return n.Load() == 4 })
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestDrainTimeoutDiscardsAndDoesNotWaitForever(t *testing.T) {
	bus := New(WithDrainTimeout(40 * time.Millisecond))
	bus.reportInterval = 20 * time.Millisecond
	started := make(chan struct{})
	Subscribe[ping](bus, "hang", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		time.Sleep(400 * time.Millisecond) // 故意不听 ctx
		return nil
	}, WithWorkers(1), WithQueueSize(4), WithTimeout(time.Second))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})
	Publish(bus, context.Background(), ping{N: 3})

	// 用足够长的 ctx，去掉 DrainTimeout 时这条用例必须失败。
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	begin := time.Now()
	if err := bus.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) > 250*time.Millisecond {
		t.Fatalf("Stop waited too long: %s", time.Since(begin))
	}
	if got := counterValue(t, bus.handleTotal, "hang", resultDiscarded); got < 1 {
		t.Fatalf("discarded=%v", got)
	}
	time.Sleep(450 * time.Millisecond) // 等故意不听 ctx 的处理函数自己结束，避免干扰后续泄漏检查
}

func TestStopStartIdempotent(t *testing.T) {
	bus := New()
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestBatchBySizeAndIntervalAndStopFlush(t *testing.T) {
	bus := New()
	var mu sync.Mutex
	var batches [][]int
	SubscribeBatch[ping](bus, "batch", func(_ context.Context, items []ping) error {
		mu.Lock()
		defer mu.Unlock()
		ns := make([]int, len(items))
		for i, it := range items {
			ns[i] = it.N
		}
		batches = append(batches, ns)
		return nil
	}, WithWorkers(1), WithBatchSize(3), WithFlushInterval(40*time.Millisecond), WithQueueSize(16))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	Publish(bus, context.Background(), ping{N: 1})
	Publish(bus, context.Background(), ping{N: 2})
	Publish(bus, context.Background(), ping{N: 3})
	waitUntil(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(batches) == 1 && len(batches[0]) == 3
	})

	Publish(bus, context.Background(), ping{N: 4})
	waitUntil(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(batches) == 2 && len(batches[1]) == 1 && batches[1][0] == 4
	})

	Publish(bus, context.Background(), ping{N: 5})
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(batches) != 3 || len(batches[2]) != 1 || batches[2][0] != 5 {
		t.Fatalf("stop flush batches=%v", batches)
	}
}

func TestBatchWorkersGreaterThanOne(t *testing.T) {
	bus := New()
	var n atomic.Int64
	SubscribeBatch[ping](bus, "batch2", func(_ context.Context, items []ping) error {
		n.Add(int64(len(items)))
		return nil
	}, WithWorkers(2), WithBatchSize(2), WithFlushInterval(30*time.Millisecond), WithQueueSize(32))
	startBus(t, bus)
	for i := range 10 {
		Publish(bus, context.Background(), ping{N: i})
	}
	waitUntil(t, time.Second, func() bool { return n.Load() == 10 })
}

func TestBatchFailureCountsPerItem(t *testing.T) {
	bus := New()
	SubscribeBatch[ping](bus, "failbatch", func(context.Context, []ping) error {
		return errors.New("write failed")
	}, WithBatchSize(2), WithFlushInterval(time.Second), WithQueueSize(8))
	startBus(t, bus)
	Publish(bus, context.Background(), ping{N: 1})
	Publish(bus, context.Background(), ping{N: 2})
	waitUntil(t, time.Second, func() bool {
		return counterValue(t, bus.handleTotal, "failbatch", resultError) == 2
	})
}

func TestDropNotifyMerged(t *testing.T) {
	bus := New()
	bus.reportInterval = 40 * time.Millisecond
	var mu sync.Mutex
	var reports []DropReport
	block := make(chan struct{})
	started := make(chan struct{})
	Subscribe[ping](bus, "drop", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-block
		return nil
	}, WithWorkers(1), WithQueueSize(1), WithOnDrop(func(_ context.Context, r DropReport) {
		mu.Lock()
		reports = append(reports, r)
		mu.Unlock()
	}))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})
	for i := range 5 {
		Publish(bus, context.Background(), ping{N: 10 + i})
	}

	waitUntil(t, time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reports) >= 1
	})
	mu.Lock()
	first := len(reports)
	mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	if len(reports) != first {
		mu.Unlock()
		t.Fatalf("notify not merged, reports=%v", reports)
	}
	if reports[0].Reason != reasonQueueFull || reports[0].Count != 5 || reports[0].Subscriber != "drop" {
		mu.Unlock()
		t.Fatalf("report=%+v", reports[0])
	}
	mu.Unlock()

	close(block)
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestOnDropPanicRecovered(t *testing.T) {
	bus := New()
	bus.reportInterval = 20 * time.Millisecond
	block := make(chan struct{})
	started := make(chan struct{})
	Subscribe[ping](bus, "ondrop", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-block
		return nil
	}, WithWorkers(1), WithQueueSize(1), WithOnDrop(func(context.Context, DropReport) {
		panic("drop hook")
	}))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})
	Publish(bus, context.Background(), ping{N: 3})
	time.Sleep(50 * time.Millisecond)
	close(block)
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestHandlerFailureLogsScope(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(logger.Replace(zap.New(core)))

	bus := New()
	Subscribe[ping](bus, "log", func(ctx context.Context, _ ping) error {
		logger.AddToScope(ctx, logger.String("order_id", "42"))
		return errors.New("boom")
	}, WithWorkers(1))
	startBus(t, bus)
	Publish(bus, context.Background(), ping{N: 1})
	waitUntil(t, time.Second, func() bool {
		for _, e := range logs.All() {
			if e.Message == "event: handler failed" {
				return true
			}
		}
		return false
	})
	found := false
	for _, e := range logs.All() {
		if e.Message != "event: handler failed" {
			continue
		}
		found = true
		fields := e.ContextMap()
		if fields["subscriber"] != "log" || fields["order_id"] != "42" || fields["error"] != "boom" {
			t.Fatalf("fields=%v", fields)
		}
	}
	if !found {
		t.Fatalf("missing failure log: %+v", logs.All())
	}
}

func TestTaskContextDoesNotHoldPublisherAndCopiesReq(t *testing.T) {
	bus := New(WithCarry(func(src context.Context) func(context.Context) context.Context {
		v, _ := src.Value(heavyKey{}).(string)
		return func(dst context.Context) context.Context {
			return context.WithValue(dst, heavyKey{}, v)
		}
	}))
	type snap struct {
		err     error
		req     reqctx.RequestContext
		carried string
	}
	got := make(chan snap, 1)
	Subscribe[ping](bus, "ctx", func(ctx context.Context, _ ping) error {
		rc := reqctx.FromContext(ctx)
		v, _ := ctx.Value(heavyKey{}).(string)
		got <- snap{err: ctx.Err(), req: *rc, carried: v}
		return nil
	}, WithWorkers(1))
	startBus(t, bus)

	pub, cancel := context.WithCancel(context.Background())
	pub = reqctx.NewContext(pub, &reqctx.RequestContext{
		RequestID:   "rid-1",
		ClientIP:    "203.0.113.8",
		UserAgent:   "test-agent",
		RequestBody: []byte("secret-body"),
		CustomData:  map[string]any{"k": "v"},
	})
	pub = context.WithValue(pub, heavyKey{}, "carried")
	Publish(bus, pub, ping{N: 1})
	cancel()

	var task snap
	select {
	case task = <-got:
	case <-time.After(time.Second):
		t.Fatal("handler not called")
	}
	if task.err != nil {
		t.Fatalf("task ctx cancelled with publisher: %v", task.err)
	}
	if task.req.RequestID != "rid-1" || task.req.ClientIP != "203.0.113.8" || task.req.UserAgent != "test-agent" {
		t.Fatalf("req snapshot=%+v", task.req)
	}
	if task.req.GinContext != nil || task.req.RequestBody != nil || task.req.RequestQuery != nil || task.req.CustomData != nil {
		t.Fatalf("copied forbidden request fields: %+v", task.req)
	}
	if task.carried != "carried" {
		t.Fatalf("carry=%v", task.carried)
	}
}

func TestBatchContextHasNoRequestInfo(t *testing.T) {
	bus := New()
	got := make(chan *reqctx.RequestContext, 1)
	SubscribeBatch[ping](bus, "batchctx", func(ctx context.Context, _ []ping) error {
		got <- reqctx.FromContext(ctx)
		return nil
	}, WithBatchSize(1), WithFlushInterval(time.Second))
	startBus(t, bus)
	pub := reqctx.NewContext(context.Background(), &reqctx.RequestContext{RequestID: "rid"})
	Publish(bus, pub, ping{N: 1})
	select {
	case rc := <-got:
		if rc.RequestID != "" {
			t.Fatalf("batch ctx carried request id %q", rc.RequestID)
		}
	case <-time.After(time.Second):
		t.Fatal("batch handler not called")
	}
}

func TestRequestCtxObjectCanBeGC(t *testing.T) {
	bus := New()
	started := make(chan struct{})
	release := make(chan struct{})
	Subscribe[ping](bus, "gc", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return nil
	}, WithWorkers(1), WithQueueSize(4))
	startBus(t, bus)

	wp := publishHeavy(bus)
	<-started
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if wp.Value() == nil {
			close(release)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	t.Fatal("request ctx object was not collected while handler still running")
}

func publishHeavy(bus *Bus) weak.Pointer[heavy] {
	h := &heavy{buf: make([]byte, 1<<20)}
	ctx := context.WithValue(context.Background(), heavyKey{}, h)
	ctx = reqctx.NewContext(ctx, &reqctx.RequestContext{
		RequestID:   "rid",
		RequestBody: h.buf,
		GinContext:  nil,
	})
	Publish(bus, ctx, ping{N: 1})
	return weak.Make(h)
}

func TestStopExitsGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()
	bus := New()
	Subscribe[ping](bus, "g", func(context.Context, ping) error { return nil }, WithWorkers(2))
	SubscribeBatch[ping](bus, "gb", func(context.Context, []ping) error { return nil })
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, time.Second, func() bool {
		runtime.GC()
		return runtime.NumGoroutine() <= before
	})
}

func TestPublishAfterStopCountsStopped(t *testing.T) {
	bus := New()
	bus.stoppedWarnEvery = time.Hour
	Subscribe[ping](bus, "late", func(context.Context, ping) error { return nil })
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	if got := counterValue(t, bus.publishTotal, "event.ping", "late", resultStopped); got != 1 {
		t.Fatalf("stopped=%v", got)
	}
}

func TestTimeoutResult(t *testing.T) {
	bus := New()
	Subscribe[ping](bus, "slowh", func(ctx context.Context, _ ping) error {
		<-ctx.Done()
		return ctx.Err()
	}, WithWorkers(1), WithTimeout(30*time.Millisecond))
	startBus(t, bus)
	Publish(bus, context.Background(), ping{N: 1})
	waitUntil(t, time.Second, func() bool {
		return counterValue(t, bus.handleTotal, "slowh", resultTimeout) == 1
	})
}

func TestCollectorsPresent(t *testing.T) {
	bus := New()
	if n := len(bus.Collectors()); n != 5 {
		t.Fatalf("collectors=%d", n)
	}
}

func assertPanic(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()
	fn()
}
