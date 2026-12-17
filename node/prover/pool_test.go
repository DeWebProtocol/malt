package prover

import (
	"context"
	"errors"
	"testing"
	"time"
)

func waitStats(t *testing.T, p *Pool, match func(Stats) bool) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if match(p.Stats()) {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("executor state: %+v", p.Stats())
		case <-tick.C:
		}
	}
}

func TestQueueFullCancellationAndExpiration(t *testing.T) {
	p, err := New(Config{Workers: 1, QueueCapacity: 1, MaxQueueWait: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	active := make(chan error, 1)
	go func() {
		active <- p.Run(context.Background(), func(context.Context) error { close(entered); <-release; return nil })
	}()
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	queued := make(chan error, 1)
	go func() {
		queued <- p.Run(ctx, func(context.Context) error { t.Error("canceled job executed"); return nil })
	}()
	waitStats(t, p, func(s Stats) bool { return s.Queued == 1 })
	if err := p.Run(context.Background(), func(context.Context) error { return nil }); !errors.Is(err, ErrFull) {
		t.Fatal(err)
	}
	cancel()
	if err := <-queued; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if s := p.Stats(); s.Queued != 0 || s.Active != 1 {
		t.Fatal(s)
	}
	if err := p.Run(context.Background(), func(context.Context) error { t.Error("expired job executed"); return nil }); !errors.Is(err, ErrQueueTimeout) {
		t.Fatal(err)
	}
	close(release)
	if err := <-active; err != nil {
		t.Fatal(err)
	}
	s := p.Stats()
	if s.Completed != 1 || s.Rejected != 1 || s.Expired != 1 || s.Canceled != 1 || s.Active != 0 || s.Queued != 0 {
		t.Fatal(s)
	}
}

func TestStartedCancellationRetainsSlotAndCallerLifetime(t *testing.T) {
	p, _ := New(Config{Workers: 1, QueueCapacity: 0, MaxQueueWait: time.Second})
	defer p.Close()
	ctx, cancel := context.WithCancel(context.Background())
	entered, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	completed := make(chan error, 1)
	go func() { completed <- p.Run(ctx, func(context.Context) error { close(entered); <-release; return nil }) }()
	<-entered
	cancel()
	if err := p.Run(context.Background(), func(context.Context) error { t.Error("excess worker started"); return nil }); !errors.Is(err, ErrFull) {
		t.Fatal(err)
	}
	select {
	case <-completed:
		t.Fatal("Run released caller resources before actual completion")
	default:
	}
	closed := make(chan struct{})
	go func() { _ = p.Close(); close(closed) }()
	select {
	case <-closed:
		t.Fatal("Close returned during computation")
	default:
	}
	close(release)
	if err := <-completed; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-closed
	if err := p.Run(context.Background(), func(context.Context) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestQueueRemainsFIFO(t *testing.T) {
	p, _ := New(Config{Workers: 1, QueueCapacity: 2, MaxQueueWait: time.Second})
	defer p.Close()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 3)
	order := make(chan int, 2)
	go func() {
		done <- p.Run(context.Background(), func(context.Context) error { close(entered); <-release; return nil })
	}()
	<-entered
	for i := 1; i <= 2; i++ {
		go func() { done <- p.Run(context.Background(), func(context.Context) error { order <- i; return nil }) }()
		waitStats(t, p, func(s Stats) bool { return s.Queued == i })
	}
	close(release)
	for range 3 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if first, second := <-order, <-order; first != 1 || second != 2 {
		t.Fatal(first, second)
	}
}
