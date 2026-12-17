// Package prover owns Gateway proof execution limits, independently of Core
// proof semantics and device-specific MSM implementations.
package prover

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"
)

var ErrFull = errors.New("prove queue is full")
var ErrQueueTimeout = errors.New("prove queue wait exceeded")
var ErrClosed = errors.New("prove executor is closed")

type Executor interface {
	Run(context.Context, func(context.Context) error) error
}

type Config struct {
	Workers       int
	QueueCapacity int           // May be zero: reject when every worker is occupied.
	MaxQueueWait  time.Duration // Positive; does not interrupt started arithmetic.
}

type Stats struct {
	Active, Queued                         int
	Completed, Rejected, Expired, Canceled uint64
	QueueTime, ExecutionTime               time.Duration // Totals for completed work.
}

type task struct {
	ctx                 context.Context
	cancel              context.CancelFunc
	fn                  func(context.Context) error
	result              chan error
	queuedAt, startedAt time.Time
	element             *list.Element
}

// Pool is shared by all scopes of one Runtime. It bounds actual simultaneous
// work, including CPU/CUDA calls that do not observe context cancellation.
type Pool struct {
	cfg    Config
	mu     sync.Mutex
	queue  list.List
	active map[*task]struct{}
	stats  Stats
	closed bool
	wg     sync.WaitGroup
}

func New(cfg Config) (*Pool, error) {
	if cfg.Workers < 1 || cfg.QueueCapacity < 0 || cfg.MaxQueueWait <= 0 {
		return nil, errors.New("invalid prove executor configuration")
	}
	return &Pool{cfg: cfg, active: make(map[*task]struct{})}, nil
}

// Run admits one independent proof job. A queued cancellation immediately
// frees its queue slot. Once started, Run waits for actual completion before
// returning, even after cancellation: callers may own resources used by fn.
func (p *Pool) Run(ctx context.Context, fn func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("nil prove job")
	}
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	j := &task{ctx: jobCtx, cancel: cancel, fn: fn, result: make(chan error, 1), queuedAt: time.Now()}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return ErrClosed
	}
	if len(p.active) < p.cfg.Workers && p.queue.Len() == 0 {
		p.startLocked(j)
	} else {
		if p.queue.Len() >= p.cfg.QueueCapacity {
			p.stats.Rejected++
			p.mu.Unlock()
			return ErrFull
		}
		j.element = p.queue.PushBack(j)
	}
	p.mu.Unlock()
	timer := time.NewTimer(p.cfg.MaxQueueWait)
	defer timer.Stop()
	for {
		select {
		case err := <-j.result:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		case <-ctx.Done():
			if p.removeQueued(j, ctx.Err()) {
				return ctx.Err()
			}
			// The arithmetic still owns its slot and caller resources.
			<-j.result
			return ctx.Err()
		case <-timer.C:
			if p.removeQueued(j, ErrQueueTimeout) {
				return ErrQueueTimeout
			}
			// It has started: the queue deadline is no longer applicable.
		}
	}
}

func (p *Pool) removeQueued(j *task, reason error) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if j.element == nil {
		return false
	}
	p.queue.Remove(j.element)
	j.element = nil
	if errors.Is(reason, ErrQueueTimeout) {
		p.stats.Expired++
	} else {
		p.stats.Canceled++
	}
	return true
}

func (p *Pool) startLocked(j *task) {
	j.startedAt = time.Now()
	p.active[j] = struct{}{}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		err := j.ctx.Err()
		if err == nil {
			err = j.fn(j.ctx)
		}
		p.mu.Lock()
		delete(p.active, j)
		p.stats.Completed++
		p.stats.QueueTime += j.startedAt.Sub(j.queuedAt)
		p.stats.ExecutionTime += time.Since(j.startedAt)
		for !p.closed && len(p.active) < p.cfg.Workers && p.queue.Len() > 0 {
			element := p.queue.Front()
			next := element.Value.(*task)
			p.queue.Remove(element)
			next.element = nil
			if err := next.ctx.Err(); err != nil {
				p.stats.Canceled++
				next.result <- err
				continue
			}
			if time.Since(next.queuedAt) >= p.cfg.MaxQueueWait {
				p.stats.Expired++
				next.result <- ErrQueueTimeout
				continue
			}
			p.startLocked(next)
		}
		p.mu.Unlock()
		j.result <- err
	}()
}

func (p *Pool) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.stats
	s.Active = len(p.active)
	s.Queued = p.queue.Len()
	return s
}

// Close cancels queued/active jobs and joins actual computation before the
// Runtime closes shared caches and storage. It is safe to call concurrently.
func (p *Pool) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	p.closed = true
	for element := p.queue.Front(); element != nil; {
		next := element.Next()
		j := element.Value.(*task)
		p.queue.Remove(element)
		j.element = nil
		j.cancel()
		p.stats.Canceled++
		j.result <- ErrClosed
		element = next
	}
	for j := range p.active {
		j.cancel()
	}
	p.mu.Unlock()
	p.wg.Wait()
	return nil
}
