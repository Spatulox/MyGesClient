package backend

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// waitUntil fails the test if cond is still false after a second.
func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSingleFlightSharesRunningFetch(t *testing.T) {
	var g singleFlight[int]
	var runs atomic.Int32
	release := make(chan struct{})
	wantErr := errors.New("boom")

	fn := func() (int, error) {
		runs.Add(1)
		<-release
		return 42, wantErr
	}

	const callers = 10
	var wg sync.WaitGroup
	vals := make([]int, callers)
	errs := make([]error, callers)

	wg.Add(1)
	go func() {
		defer wg.Done()
		vals[0], errs[0] = g.do("k", fn)
	}()
	waitUntil(t, func() bool { return runs.Load() == 1 })

	for i := 1; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			vals[i], errs[i] = g.do("k", fn)
		}(i)
	}
	// Leave the other callers the time to join the running fetch
	time.Sleep(20 * time.Millisecond)
	if !g.active() {
		t.Fatal("active() = false while a fetch is running")
	}
	close(release)
	wg.Wait()

	if n := runs.Load(); n != 1 {
		t.Fatalf("fn ran %d times, want 1", n)
	}
	for i := range callers {
		if vals[i] != 42 || !errors.Is(errs[i], wantErr) {
			t.Errorf("caller %d got (%d, %v), want (42, %v)", i, vals[i], errs[i], wantErr)
		}
	}
	if g.active() {
		t.Fatal("active() = true after the fetch ended")
	}
}

func TestSingleFlightDifferentKeysRunInParallel(t *testing.T) {
	var g singleFlight[string]
	var running atomic.Int32
	release := make(chan struct{})

	fn := func(v string) func() (string, error) {
		return func() (string, error) {
			running.Add(1)
			<-release
			return v, nil
		}
	}

	var wg sync.WaitGroup
	results := make([]string, 2)
	for i, key := range []string{"2025", "2026"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], _ = g.do(key, fn(key))
		}()
	}
	// Both run at the same time: none waits for the other
	waitUntil(t, func() bool { return running.Load() == 2 })
	close(release)
	wg.Wait()

	if results[0] != "2025" || results[1] != "2026" {
		t.Fatalf("results = %v, want [2025 2026]", results)
	}
}

func TestSingleFlightSequentialCallsRunAgain(t *testing.T) {
	var g singleFlight[int]
	runs := 0
	for range 3 {
		if _, err := g.do("k", func() (int, error) { runs++; return runs, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if runs != 3 {
		t.Fatalf("fn ran %d times, want 3 (a finished fetch is not reused)", runs)
	}
}

func TestSingleFlightPanicReleasesKey(t *testing.T) {
	var g singleFlight[int]
	release := make(chan struct{})
	started := make(chan struct{})

	// The first caller panics while a second one waits for it
	go func() {
		defer func() { _ = recover() }()
		_, _ = g.do("k", func() (int, error) {
			close(started)
			<-release
			panic("fetch failed")
		})
	}()
	<-started

	waiterErr := make(chan error, 1)
	go func() {
		_, err := g.do("k", func() (int, error) { return 0, nil })
		waiterErr <- err
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)

	select {
	case err := <-waiterErr:
		if !errors.Is(err, errFetchAborted) {
			t.Fatalf("waiter got %v, want %v", err, errFetchAborted)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter still blocked after the fetch panicked")
	}

	waitUntil(t, func() bool { return !g.active() })
	v, err := g.do("k", func() (int, error) { return 7, nil })
	if v != 7 || err != nil {
		t.Fatalf("next fetch got (%d, %v), want (7, <nil>)", v, err)
	}
}
