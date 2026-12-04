package controller

import (
	"context"
	"sync"

	"github.com/bpineau/katafygio/internal/archive"
)

// pending fences informer intake on shutdown. A key becomes durable only when its latest
// accepted revision has reconciled; a retry or a second event keeps the key outstanding.
type pending struct {
	mu       sync.Mutex
	revision uint64
	keys     map[archive.Key]uint64
	draining bool
	drained  chan struct{}
}

func (p *pending) add(q queue, k archive.Key) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.draining {
		return
	}
	p.revision++
	p.keys[k] = p.revision
	q.Add(k)
}

func (p *pending) current(k archive.Key) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.keys[k]
}

func (p *pending) complete(k archive.Key, rev uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.keys[k] == rev {
		delete(p.keys, k)
	}
	if p.draining && len(p.keys) == 0 && p.drained != nil {
		close(p.drained)
		p.drained = nil
	}
}

func (p *pending) drain(ctx context.Context) error {
	p.mu.Lock()
	p.draining = true
	if len(p.keys) == 0 {
		p.mu.Unlock()
		return nil
	}
	ch := make(chan struct{})
	p.drained = ch
	p.mu.Unlock()
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
