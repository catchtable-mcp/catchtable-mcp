package worker

import (
	"runtime"
	"runtime/debug"
	"sync"
)

// GCGuard coordinates disabling and restoring Go garbage collection across concurrent sniper workers.
type GCGuard struct {
	mu          sync.Mutex
	activeCount int
	prevPercent int
}

// NewGCGuard creates a reference-counted GC freeze guard.
func NewGCGuard() *GCGuard {
	return &GCGuard{prevPercent: 100}
}

// Acquire runs one GC cycle and disables automatic GC for the first active worker.
// Callers MUST pair every Acquire with defer Release().
func (g *GCGuard) Acquire() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.activeCount == 0 {
		runtime.GC()
		prev := debug.SetGCPercent(-1)
		if prev <= 0 {
			prev = 100
		}
		g.prevPercent = prev
	}
	g.activeCount++
}

// Release decrements the active worker count and restores the original GC percentage when it reaches zero.
func (g *GCGuard) Release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.activeCount == 0 {
		return
	}
	g.activeCount--
	if g.activeCount == 0 {
		debug.SetGCPercent(g.prevPercent)
	}
}
