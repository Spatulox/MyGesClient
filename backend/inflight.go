package backend

import (
	"errors"
	"sync"
)

// errFetchAborted is the result of a fetch whose function panicked.
var errFetchAborted = errors.New("fetch aborted")

// singleFlight runs one fetch per key at a time: callers asking for a key
// already being fetched wait for it and share its result, instead of failing.
// The zero value is ready to use.
type singleFlight[T any] struct {
	mu    sync.Mutex
	calls map[string]*flightCall[T]
}

type flightCall[T any] struct {
	done chan struct{} // closed when val and err are set
	val  T
	err  error
}

// do runs fn for key, or waits for the fetch of key already running and
// returns its result.
func (g *singleFlight[T]) do(key string, fn func() (T, error)) (T, error) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = make(map[string]*flightCall[T])
	}
	if call, ok := g.calls[key]; ok {
		g.mu.Unlock()
		<-call.done
		return call.val, call.err
	}
	call := &flightCall[T]{done: make(chan struct{}), err: errFetchAborted}
	g.calls[key] = call
	g.mu.Unlock()

	// Deferred: if fn panics, the waiting callers get errFetchAborted
	// instead of being blocked forever, and the key can be fetched again.
	defer func() {
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		close(call.done)
	}()

	call.val, call.err = fn()
	return call.val, call.err
}

// active reports whether a fetch is running.
func (g *singleFlight[T]) active() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.calls) > 0
}
