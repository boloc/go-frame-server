package event

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/boloc/go-frame-server/v2/pkg/frame/reqctx"
	"github.com/boloc/go-frame-server/v2/pkg/logger"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestSlowOnDropDoesNotUnboundedStop(t *testing.T) {
	bus := New(WithDrainTimeout(40 * time.Millisecond))
	bus.reportInterval = time.Hour
	bus.stopGrace = 40 * time.Millisecond
	block := make(chan struct{})
	started := make(chan struct{})
	var other atomic.Int64
	Subscribe[ping](bus, "slowdrop", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-block
		return nil
	}, WithWorkers(1), WithQueueSize(1), WithOnDrop(func(ctx context.Context, _ DropReport) {
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
		}
	}))
	Subscribe[ping](bus, "fastdrop", func(context.Context, ping) error { return nil },
		WithOnDrop(func(context.Context, DropReport) { other.Add(1) }))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})
	Publish(bus, context.Background(), ping{N: 3}) // queue_full on slowdrop

	begin := time.Now()
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) > 300*time.Millisecond {
		t.Fatalf("Stop blocked on slow OnDrop: %s", time.Since(begin))
	}
	close(block)
}

func TestOnDropLogsAllSubscribersFirst(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(logger.Replace(zap.New(core)))

	bus := New()
	bus.reportInterval = time.Hour
	var sawLogs atomic.Bool
	check := func() {
		n := 0
		for _, e := range logs.All() {
			if e.Message == "event: subscriber drops" {
				n++
			}
		}
		if n >= 2 {
			sawLogs.Store(true)
		}
	}
	Subscribe[ping](bus, "one", func(context.Context, ping) error { return nil },
		WithOnDrop(func(context.Context, DropReport) { check() }))
	Subscribe[ping](bus, "two", func(context.Context, ping) error { return nil },
		WithOnDrop(func(context.Context, DropReport) { check() }))
	Publish(bus, context.Background(), ping{N: 1})
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !sawLogs.Load() {
		t.Fatalf("OnDrop ran before both subscriber logs: %+v", logs.All())
	}
}

func TestRestartDoesNotStackOnDrop(t *testing.T) {
	bus := New(WithDrainTimeout(30 * time.Millisecond))
	bus.reportInterval = 15 * time.Millisecond
	bus.stopGrace = 20 * time.Millisecond
	var inflight, max atomic.Int64
	Subscribe[ping](bus, "stack", func(context.Context, ping) error { return nil },
		WithOnDrop(func(context.Context, DropReport) {
			n := inflight.Add(1)
			for {
				old := max.Load()
				if n <= old || max.CompareAndSwap(old, n) {
					break
				}
			}
			time.Sleep(80 * time.Millisecond)
			inflight.Add(-1)
		}))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		_ = bus.Stop(context.Background())
		Publish(bus, context.Background(), ping{N: 1})
		if err := bus.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		Publish(bus, context.Background(), ping{N: 2})
		time.Sleep(20 * time.Millisecond)
	}
	_ = bus.Stop(context.Background())
	time.Sleep(100 * time.Millisecond)
	if max.Load() > 1 {
		t.Fatalf("concurrent OnDrop=%d", max.Load())
	}
}

func TestCarryApplyPanicAndNilCtxKeepWorker(t *testing.T) {
	var n atomic.Int64
	bus := New(WithCarry(func(context.Context) func(context.Context) context.Context {
		return func(dst context.Context) context.Context {
			if n.Add(1) == 1 {
				panic("carry apply")
			}
			if n.Load() == 2 {
				return nil
			}
			return dst
		}
	}))
	Subscribe[ping](bus, "carry", func(context.Context, ping) error { return nil }, WithWorkers(1))
	startBus(t, bus)
	Publish(bus, context.Background(), ping{N: 1})
	Publish(bus, context.Background(), ping{N: 2})
	Publish(bus, context.Background(), ping{N: 3})
	waitUntil(t, time.Second, func() bool {
		return counterValue(t, bus.handleTotal, "carry", resultPanic) == 2 &&
			counterValue(t, bus.handleTotal, "carry", resultOK) == 1
	})
}

func TestCarryPublishDuringStopNoDeadlock(t *testing.T) {
	var bus *Bus
	var nested atomic.Bool
	bus = New(WithDrainTimeout(200*time.Millisecond), WithCarry(func(src context.Context) func(context.Context) context.Context {
		if nested.CompareAndSwap(false, true) {
			Publish(bus, src, pong{N: 99})
		}
		return func(dst context.Context) context.Context { return dst }
	}))
	Subscribe[ping](bus, "reenter", func(context.Context, ping) error { return nil })
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		Publish(bus, context.Background(), ping{N: 1})
		close(done)
	}()
	stopDone := make(chan struct{})
	go func() {
		_ = bus.Stop(context.Background())
		close(stopDone)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Publish deadlocked in WithCarry")
	}
	select {
	case <-stopDone:
	case <-time.After(time.Second):
		t.Fatal("Stop deadlocked with carry Publish")
	}
}

func TestDrainTimeoutFinalReportIncludesInflight(t *testing.T) {
	bus := New(WithDrainTimeout(40 * time.Millisecond))
	bus.reportInterval = time.Hour
	bus.stopGrace = 80 * time.Millisecond
	var mu sync.Mutex
	var reports []DropReport
	started := make(chan struct{})
	Subscribe[ping](bus, "late", func(ctx context.Context, _ ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-ctx.Done()
		return ctx.Err()
	}, WithWorkers(1), WithQueueSize(4), WithTimeout(time.Second), WithOnDrop(func(_ context.Context, r DropReport) {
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
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var n int64
	for _, r := range reports {
		if r.Reason == reasonDrainTimeout {
			n += r.Count
		}
	}
	if n < 1 {
		t.Fatalf("final drain_timeout report missing: %+v", reports)
	}
}

func TestStartKeepsUnreportedDrops(t *testing.T) {
	bus := New()
	bus.reportInterval = 20 * time.Millisecond
	got := make(chan DropReport, 4)
	Subscribe[ping](bus, "keep", func(context.Context, ping) error { return nil },
		WithOnDrop(func(_ context.Context, r DropReport) { got <- r }))
	Publish(bus, context.Background(), ping{N: 1})
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-got:
		if r.Reason != reasonStopped || r.Count < 1 {
			t.Fatalf("report=%+v", r)
		}
	case <-time.After(time.Second):
		t.Fatal("pre-start drops were cleared or never reported")
	}
	_ = bus.Stop(context.Background())
}

func TestStoppedPublishWarnsWithCount(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(logger.Replace(zap.New(core)))

	bus := New()
	bus.stoppedWarnEvery = time.Hour
	Subscribe[ping](bus, "warn", func(context.Context, ping) error { return nil })
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	Publish(bus, context.Background(), ping{N: 2})
	found := false
	for _, e := range logs.All() {
		if e.Message != "event: publish while bus is not running" {
			continue
		}
		found = true
		if e.ContextMap()["count"] == nil {
			t.Fatalf("warn missing count: %v", e.ContextMap())
		}
	}
	if !found {
		t.Fatal("missing stopped warn")
	}
}

func TestSecondStopHonorsOwnContext(t *testing.T) {
	bus := New(WithDrainTimeout(300 * time.Millisecond))
	started := make(chan struct{})
	Subscribe[ping](bus, "hold", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		time.Sleep(250 * time.Millisecond)
		return nil
	}, WithWorkers(1), WithTimeout(time.Second))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	<-started

	firstDone := make(chan struct{})
	go func() {
		_ = bus.Stop(context.Background())
		close(firstDone)
	}()
	time.Sleep(20 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	begin := time.Now()
	err := bus.Stop(ctx)
	if time.Since(begin) > 120*time.Millisecond {
		t.Fatalf("second Stop ignored its ctx: %s", time.Since(begin))
	}
	if err != ctx.Err() {
		t.Fatalf("second Stop err=%v, want %v", err, ctx.Err())
	}
	<-firstDone
}

func TestWorkersBusyNotForcedToZero(t *testing.T) {
	bus := New(WithDrainTimeout(30 * time.Millisecond))
	bus.stopGrace = 20 * time.Millisecond
	started := make(chan struct{})
	release := make(chan struct{})
	Subscribe[ping](bus, "busy", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		return nil
	}, WithWorkers(1), WithTimeout(time.Second))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	<-started
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := gaugeValue(t, bus.workersBusy, "busy"); got != 1 {
		t.Fatalf("workers_busy=%v, want 1 while handler still running", got)
	}
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(release)
	waitUntil(t, time.Second, func() bool { return gaugeValue(t, bus.workersBusy, "busy") == 0 })
	_ = bus.Stop(context.Background())
}

func TestConcurrentPublishSubscribeBeforeStart(t *testing.T) {
	bus := New()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			name := "s" + string(rune('a'+i))
			Subscribe[ping](bus, name, func(context.Context, ping) error { return nil })
		})
		wg.Go(func() {
			Publish(bus, context.Background(), ping{N: i})
		})
	}
	wg.Wait()
}

func TestHandlerPanicLogsStack(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(logger.Replace(zap.New(core)))

	bus := New()
	Subscribe[ping](bus, "stack", func(context.Context, ping) error {
		panic("boom")
	}, WithWorkers(1))
	startBus(t, bus)
	Publish(bus, context.Background(), ping{N: 1})
	waitUntil(t, time.Second, func() bool {
		for _, e := range logs.All() {
			if e.Message == "event: handler failed" && e.ContextMap()["stack"] != nil {
				return true
			}
		}
		return false
	})
}

func TestQueueDepthCollectedFromLen(t *testing.T) {
	bus := New()
	block := make(chan struct{})
	started := make(chan struct{})
	Subscribe[ping](bus, "depth", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-block
		return nil
	}, WithWorkers(1), WithQueueSize(4))
	startBus(t, bus)
	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})
	Publish(bus, context.Background(), ping{N: 3})
	if got := collectQueueDepth(t, bus, "depth"); got != 2 {
		t.Fatalf("queue depth=%v, want 2", got)
	}
	close(block)
}

func TestHandleCountIdentity(t *testing.T) {
	bus := New()
	Subscribe[ping](bus, "id", func(_ context.Context, e ping) error {
		if e.N%2 == 0 {
			return nil
		}
		panic("odd")
	}, WithWorkers(2), WithQueueSize(16))
	startBus(t, bus)
	for i := range 10 {
		Publish(bus, context.Background(), ping{N: i})
	}
	waitUntil(t, time.Second, func() bool {
		queued := counterValue(t, bus.publishTotal, "event.ping", "id", resultQueued)
		sum := counterValue(t, bus.handleTotal, "id", resultOK) +
			counterValue(t, bus.handleTotal, "id", resultError) +
			counterValue(t, bus.handleTotal, "id", resultTimeout) +
			counterValue(t, bus.handleTotal, "id", resultPanic) +
			counterValue(t, bus.handleTotal, "id", resultDiscarded)
		return queued == 10 && sum == queued
	})
}

func TestBatchFlushUnderSteadySmallTraffic(t *testing.T) {
	bus := New()
	var n atomic.Int64
	SubscribeBatch[ping](bus, "steady", func(_ context.Context, items []ping) error {
		n.Add(int64(len(items)))
		return nil
	}, WithBatchSize(100), WithFlushInterval(30*time.Millisecond), WithQueueSize(32))
	startBus(t, bus)
	deadline := time.Now().Add(120 * time.Millisecond)
	sent := 0
	for time.Now().Before(deadline) {
		Publish(bus, context.Background(), ping{N: sent})
		sent++
		time.Sleep(15 * time.Millisecond)
	}
	waitUntil(t, time.Second, func() bool { return n.Load() == int64(sent) })
}

func TestStartStopConcurrent(t *testing.T) {
	bus := New(WithDrainTimeout(50 * time.Millisecond))
	Subscribe[ping](bus, "life", func(context.Context, ping) error { return nil })
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_ = bus.Start(context.Background())
			Publish(bus, context.Background(), ping{N: 1})
			_ = bus.Stop(context.Background())
		})
	}
	wg.Wait()
	_ = bus.Stop(context.Background())
}

func TestStopFinalReportOnDrop(t *testing.T) {
	bus := New()
	bus.reportInterval = time.Hour
	got := make(chan DropReport, 2)
	block := make(chan struct{})
	started := make(chan struct{})
	Subscribe[ping](bus, "final", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-block
		return nil
	}, WithWorkers(1), WithQueueSize(1), WithOnDrop(func(_ context.Context, r DropReport) {
		got <- r
	}))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})
	Publish(bus, context.Background(), ping{N: 3})
	close(block)
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-got:
		if r.Reason != reasonQueueFull || r.Count != 1 {
			t.Fatalf("final report=%+v", r)
		}
	case <-time.After(time.Second):
		t.Fatal("Stop did not flush unreported drops")
	}
}

func gaugeValue(t *testing.T, vec *prometheus.GaugeVec, labels ...string) float64 {
	t.Helper()
	m, err := vec.GetMetricWithLabelValues(labels...)
	if err != nil {
		t.Fatalf("gauge: %v", err)
	}
	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		t.Fatalf("write gauge: %v", err)
	}
	return pb.GetGauge().GetValue()
}

func collectQueueDepth(t *testing.T, bus *Bus, sub string) float64 {
	t.Helper()
	ch := make(chan prometheus.Metric, 8)
	go func() {
		bus.queueDepth.Collect(ch)
		close(ch)
	}()
	for m := range ch {
		var pb dto.Metric
		if err := m.Write(&pb); err != nil {
			t.Fatal(err)
		}
		if len(pb.Label) == 1 && pb.Label[0].GetValue() == sub {
			return pb.GetGauge().GetValue()
		}
	}
	t.Fatalf("missing queue depth for %s", sub)
	return 0
}

func TestEachSubscriberGetsOwnRequestContext(t *testing.T) {
	bus := New()
	started := make(chan *reqctx.RequestContext, 2)
	release := make(chan struct{})
	hold := func(ctx context.Context, _ ping) error {
		started <- reqctx.FromContext(ctx)
		<-release
		return nil
	}
	Subscribe[ping](bus, "rc1", hold, WithWorkers(1))
	Subscribe[ping](bus, "rc2", hold, WithWorkers(1))
	startBus(t, bus)

	pub := reqctx.NewContext(context.Background(), &reqctx.RequestContext{RequestID: "rid"})
	Publish(bus, pub, ping{N: 1})
	a := <-started
	b := <-started
	if a == b {
		close(release)
		t.Fatal("subscribers shared the same RequestContext")
	}
	a.Set("k", "a")
	b.Set("k", "b")
	if got, _ := a.GetString("k"); got != "a" {
		t.Fatalf("a=%q", got)
	}
	close(release)
}

func TestShortStopCtxStillFinalReport(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(logger.Replace(zap.New(core)))

	bus := New(WithDrainTimeout(time.Second))
	bus.reportInterval = time.Hour
	bus.stopGrace = 40 * time.Millisecond
	got := make(chan DropReport, 2)
	block := make(chan struct{})
	started := make(chan struct{})
	Subscribe[ping](bus, "short", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-block
		return nil
	}, WithWorkers(1), WithQueueSize(1), WithOnDrop(func(_ context.Context, r DropReport) { got <- r }))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})
	Publish(bus, context.Background(), ping{N: 3}) // queue_full

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	time.Sleep(10 * time.Millisecond)
	_ = bus.Stop(ctx)
	close(block)

	foundLog := false
	for _, e := range logs.All() {
		if e.Message == "event: subscriber drops" && e.ContextMap()["subscriber"] == "short" {
			foundLog = true
		}
	}
	if !foundLog {
		t.Fatal("final drop log missing after short Stop ctx")
	}
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("final OnDrop missing after short Stop ctx")
	}
}

func TestStopFinalReportsAllReasonsPerSubscriber(t *testing.T) {
	bus := New()
	bus.reportInterval = time.Hour
	bus.stopGrace = 80 * time.Millisecond
	var mu sync.Mutex
	var reasons []string
	block := make(chan struct{})
	started := make(chan struct{})
	Subscribe[ping](bus, "multi", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-block
		return errors.New("fail")
	}, WithWorkers(1), WithQueueSize(1), WithOnDrop(func(ctx context.Context, r DropReport) {
		if r.Reason == reasonFailed {
			select {
			case <-time.After(30 * time.Millisecond):
			case <-ctx.Done():
			}
		}
		mu.Lock()
		reasons = append(reasons, r.Reason)
		mu.Unlock()
	}))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})
	Publish(bus, context.Background(), ping{N: 3}) // queue_full
	close(block)
	waitUntil(t, time.Second, func() bool {
		return counterValue(t, bus.handleTotal, "multi", resultError) >= 1
	})
	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	seen := map[string]bool{}
	for _, r := range reasons {
		seen[r] = true
	}
	if !seen[reasonFailed] || !seen[reasonQueueFull] {
		t.Fatalf("final reports=%v, want failed and queue_full", reasons)
	}
}

func TestStopWaitsFinalLogDespiteSlowPeriodicOnDrop(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(logger.Replace(zap.New(core)))

	bus := New()
	bus.reportInterval = 20 * time.Millisecond
	bus.stopGrace = 50 * time.Millisecond
	block := make(chan struct{})
	started := make(chan struct{})
	Subscribe[ping](bus, "period", func(context.Context, ping) error {
		select {
		case <-started:
		default:
			close(started)
		}
		<-block
		return nil
	}, WithWorkers(1), WithQueueSize(1), WithOnDrop(func(ctx context.Context, _ DropReport) {
		select {
		case <-time.After(400 * time.Millisecond):
		case <-ctx.Done():
		}
	}))
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	Publish(bus, context.Background(), ping{N: 1})
	<-started
	Publish(bus, context.Background(), ping{N: 2})
	Publish(bus, context.Background(), ping{N: 3})
	time.Sleep(40 * time.Millisecond) // 让周期上报进入慢回调

	if err := bus.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range logs.All() {
		if e.Message == "event: subscriber drops" && e.ContextMap()["subscriber"] == "period" {
			found = true
		}
	}
	close(block)
	if !found {
		t.Fatal("Stop returned before final drop log")
	}
}

func TestZeroBusPanics(t *testing.T) {
	var bus Bus
	assertPanic(t, func() {
		Subscribe[ping](&bus, "z", func(context.Context, ping) error { return nil })
	})
	assertPanic(t, func() {
		_ = bus.Stop(context.Background())
	})
}

func TestPublishMetricUsesPackageTypeName(t *testing.T) {
	bus := New()
	Subscribe[ping](bus, "tn", func(context.Context, ping) error { return nil })
	startBus(t, bus)
	Publish(bus, context.Background(), ping{N: 1})
	waitUntil(t, time.Second, func() bool {
		return counterValue(t, bus.publishTotal, "event.ping", "tn", resultQueued) == 1
	})
}
