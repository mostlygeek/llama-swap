package main

import (
	"context"
	"sync"
)

type requestDrainGate struct {
	mu       sync.Mutex
	draining bool
	active   int
	changed  chan struct{}
}

func newRequestDrainGate() *requestDrainGate {
	return &requestDrainGate{changed: make(chan struct{})}
}

func (g *requestDrainGate) enter(ctx context.Context) (func(), error) {
	for {
		g.mu.Lock()
		if !g.draining {
			g.active++
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					g.active--
					g.signalLocked()
					g.mu.Unlock()
				})
			}, nil
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (g *requestDrainGate) beginDrain(ctx context.Context) bool {
	g.mu.Lock()
	g.draining = true
	g.signalLocked()
	g.mu.Unlock()
	for {
		g.mu.Lock()
		if g.active == 0 {
			g.mu.Unlock()
			return true
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

func (g *requestDrainGate) endDrain() {
	g.mu.Lock()
	g.draining = false
	g.signalLocked()
	g.mu.Unlock()
}

func (g *requestDrainGate) signalLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}
