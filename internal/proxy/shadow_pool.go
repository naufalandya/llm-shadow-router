package proxy

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/naufalandya/llm-shadow-router/internal/domain"
)

// ShadowJob encapsulates everything needed to replay and evaluate a sampled request asynchronously.
type ShadowJob struct {
	Route            domain.RouteConfig
	RawRequestBody   []byte
	ParsedRequest    domain.ChatCompletionRequest
	AuthHeader       string
	PrimaryStatus    int
	PrimaryBody      []byte
	PrimaryLatencyUs int64
	ProxyOverheadUs  int64
}

// ShadowPool executes shadow upstream calls and evaluations on a fixed bounded worker pool.
// When the queue is full, Submit drops jobs immediately rather than blocking production requests.
type ShadowPool struct {
	jobs    chan ShadowJob
	handler func(context.Context, ShadowJob)

	mu     sync.RWMutex
	closed bool

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	dropped   atomic.Int64
	processed atomic.Int64
}

// NewShadowPool starts workers goroutines reading from a bounded channel of size queueSize.
func NewShadowPool(workers, queueSize int, handler func(context.Context, ShadowJob)) *ShadowPool {
	if workers <= 0 {
		workers = 16
	}
	if queueSize <= 0 {
		queueSize = 1024
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &ShadowPool{
		jobs:    make(chan ShadowJob, queueSize),
		handler: handler,
		ctx:     ctx,
		cancel:  cancel,
	}

	p.wg.Add(workers)
	for range workers {
		go p.worker()
	}
	return p
}

func (p *ShadowPool) worker() {
	defer p.wg.Done()
	for job := range p.jobs {
		p.handler(p.ctx, job)
		p.processed.Add(1)
	}
}

// Submit attempts a non-blocking enqueue. Returns false if the pool is full or shut down.
func (p *ShadowPool) Submit(job ShadowJob) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if p.closed {
		p.dropped.Add(1)
		return false
	}

	select {
	case p.jobs <- job:
		return true
	default:
		p.dropped.Add(1)
		return false
	}
}

// QueueDepth returns the current number of queued shadow jobs.
func (p *ShadowPool) QueueDepth() int {
	return len(p.jobs)
}

// QueueCapacity returns the configured maximum queue capacity.
func (p *ShadowPool) QueueCapacity() int {
	return cap(p.jobs)
}

// Dropped returns total jobs shed due to backpressure.
func (p *ShadowPool) Dropped() int64 {
	return p.dropped.Load()
}

// Processed returns total shadow jobs completed by workers.
func (p *ShadowPool) Processed() int64 {
	return p.processed.Load()
}

// Shutdown closes the submission queue and waits for queued shadow jobs to finish
// until ctx expires, preventing goroutine leaks.
func (p *ShadowPool) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.jobs)
	}
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		p.cancel()
		return nil
	case <-ctx.Done():
		p.cancel()
		<-done
		return ctx.Err()
	}
}
