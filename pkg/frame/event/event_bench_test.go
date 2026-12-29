package event

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
)

func BenchmarkPublish(b *testing.B) {
	bus := New()
	var handled atomic.Int64
	Subscribe[ping](bus, "bench", func(context.Context, ping) error {
		handled.Add(1)
		return nil
	}, WithWorkers(4), WithQueueSize(1<<20))
	if err := bus.Start(context.Background()); err != nil {
		b.Fatal(err)
	}
	defer bus.Stop(context.Background())

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		Publish(bus, ctx, ping{N: i})
	}
	queued := int64(benchCounter(bus, "event.ping", "bench", resultQueued))
	waitHandled(b, &handled, queued)
}

func BenchmarkPublishParallel(b *testing.B) {
	bus := New()
	var handled atomic.Int64
	Subscribe[ping](bus, "benchp", func(context.Context, ping) error {
		handled.Add(1)
		return nil
	}, WithWorkers(8), WithQueueSize(1<<20))
	if err := bus.Start(context.Background()); err != nil {
		b.Fatal(err)
	}
	defer bus.Stop(context.Background())

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			Publish(bus, ctx, ping{N: i})
			i++
		}
	})
	queued := int64(benchCounter(bus, "event.ping", "benchp", resultQueued))
	waitHandled(b, &handled, queued)
}

func BenchmarkBatchThroughput(b *testing.B) {
	bus := New()
	var handled atomic.Int64
	SubscribeBatch[ping](bus, "batchbench", func(_ context.Context, items []ping) error {
		handled.Add(int64(len(items)))
		return nil
	}, WithWorkers(1), WithBatchSize(500), WithFlushInterval(time.Millisecond), WithQueueSize(1<<20))
	if err := bus.Start(context.Background()); err != nil {
		b.Fatal(err)
	}
	defer bus.Stop(context.Background())

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		Publish(bus, ctx, ping{N: i})
	}
	queued := int64(benchCounter(bus, "event.ping", "batchbench", resultQueued))
	waitHandled(b, &handled, queued)
}

func waitHandled(b *testing.B, handled *atomic.Int64, want int64) {
	b.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for handled.Load() < want && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	b.StopTimer()
	if handled.Load() < want {
		b.Fatalf("handled %d of %d", handled.Load(), want)
	}
}

func benchCounter(bus *Bus, labels ...string) float64 {
	m, err := bus.publishTotal.GetMetricWithLabelValues(labels...)
	if err != nil {
		return 0
	}
	var pb dto.Metric
	if err := m.Write(&pb); err != nil {
		return 0
	}
	return pb.GetCounter().GetValue()
}
