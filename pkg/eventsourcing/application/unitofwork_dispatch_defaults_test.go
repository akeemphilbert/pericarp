package application_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/infrastructure"
)

// The package-level dispatch defaults are process-global. A test that sets
// them cannot run in parallel with any test that commits with a dispatcher, so
// every such test below is a top-level sequential test: Go runs those to
// completion before it releases any paused parallel top-level test. Each one
// restores the previous defaults through useDispatchDefaults.

// useDispatchDefaults sets the package-level dispatch defaults for the rest of
// the test and restores the previous ones when it ends.
func useDispatchDefaults(t *testing.T, d application.DispatchDefaults) {
	t.Helper()
	previous := application.SetDispatchDefaults(d)
	t.Cleanup(func() { application.SetDispatchDefaults(previous) })
}

// useBufferedSlogDefault points slog.Default at a buffer for the rest of the
// test and returns a reader for what was logged.
func useBufferedSlogDefault(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &mu, w: &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
}

// failingDispatcher returns a dispatcher whose one wildcard handler returns err.
func failingDispatcher(t *testing.T, err error) *domain.EventDispatcher {
	t.Helper()
	d := domain.NewEventDispatcher()
	if subErr := d.SubscribeWildcard(func(context.Context, domain.EventEnvelope[any]) error {
		return err
	}); subErr != nil {
		t.Fatalf("Failed to subscribe: %v", subErr)
	}
	return d
}

// countingHandler is a DispatchErrorHandler that counts its calls.
type countingHandler struct{ n atomic.Int64 }

func (c *countingHandler) handle(context.Context, domain.EventEnvelope[any], error) { c.n.Add(1) }

func TestSetDispatchDefaults_ErrorHandlerResolution(t *testing.T) {
	tests := []struct {
		name string
		// setPackage sets the package default handler before the commit.
		setPackage bool
		// setInstance sets a per-instance handler.
		setInstance bool
		// resetInstance sets the per-instance handler back to nil afterwards.
		resetInstance bool
		// setPackageAfterConstruction sets the package default after
		// NewSimpleUnitOfWork, to prove Commit reads it at commit time.
		setPackageAfterConstruction bool
		wantPackage                 int64
		wantInstance                int64
	}{
		{name: "the package handler receives failures for a unit with none", setPackage: true, wantPackage: 2},
		{name: "an instance handler overrides the package handler", setPackage: true, setInstance: true, wantInstance: 2},
		{name: "a nil instance handler falls back to the package handler", setPackage: true, setInstance: true, resetInstance: true, wantPackage: 2},
		{name: "package defaults set after construction apply at commit", setPackageAfterConstruction: true, wantPackage: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var pkg, inst countingHandler
			useDispatchDefaults(t, application.DispatchDefaults{})
			if tt.setPackage {
				application.SetDispatchDefaults(application.DispatchDefaults{ErrorHandler: pkg.handle})
			}

			uow := application.NewSimpleUnitOfWork(infrastructure.NewMemoryStore(), failingDispatcher(t, errors.New("projection write failed")))
			if tt.setInstance {
				uow.SetDispatchErrorHandler(inst.handle)
			}
			if tt.resetInstance {
				uow.SetDispatchErrorHandler(nil)
			}
			if tt.setPackageAfterConstruction {
				application.SetDispatchDefaults(application.DispatchDefaults{ErrorHandler: pkg.handle})
			}
			recordTwoEntities(t, uow, 1)

			if err := uow.Commit(context.Background()); err != nil {
				t.Fatalf("Commit failed: %v", err)
			}
			if got := pkg.n.Load(); got != tt.wantPackage {
				t.Errorf("Package handler calls = %d, want %d", got, tt.wantPackage)
			}
			if got := inst.n.Load(); got != tt.wantInstance {
				t.Errorf("Instance handler calls = %d, want %d", got, tt.wantInstance)
			}
		})
	}
}

func TestSetDispatchDefaults_ReturnsThePreviousDefaults(t *testing.T) {
	useDispatchDefaults(t, application.DispatchDefaults{})

	var h countingHandler
	first := application.DispatchDefaults{ErrorHandler: h.handle, Timeout: 30 * time.Second}
	if previous := application.SetDispatchDefaults(first); previous.ErrorHandler != nil || previous.Timeout != 0 {
		t.Errorf("Expected zero previous defaults, got %+v", previous)
	}
	current := application.CurrentDispatchDefaults()
	if current.ErrorHandler == nil || current.Timeout != 30*time.Second {
		t.Errorf("CurrentDispatchDefaults = %+v, want the handler and a 30s timeout", current)
	}
	previous := application.SetDispatchDefaults(application.DispatchDefaults{})
	if previous.ErrorHandler == nil || previous.Timeout != 30*time.Second {
		t.Errorf("SetDispatchDefaults returned %+v, want the handler and a 30s timeout", previous)
	}
	if current := application.CurrentDispatchDefaults(); current.ErrorHandler != nil || current.Timeout != 0 {
		t.Errorf("Expected zero defaults after reset, got %+v", current)
	}
}

// TestCommit_DispatchTimeout covers the package-level dispatch timeout.
func TestCommit_DispatchTimeout(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		// callerDeadline gives the caller's context a deadline of its own.
		callerDeadline bool
		// blockUntilDone makes the dispatch handler wait for its ctx to end.
		blockUntilDone bool
		wantFailures   int
		wantDeadline   bool
	}{
		{
			name:           "a handler that waits on ctx is cut off at the timeout and reported",
			timeout:        50 * time.Millisecond,
			blockUntilDone: true,
			wantFailures:   2,
			wantDeadline:   true,
		},
		{
			name:         "a handler that finishes in time is not reported",
			timeout:      time.Minute,
			wantFailures: 0,
			wantDeadline: true,
		},
		{
			name:           "a zero timeout leaves dispatch without a deadline",
			timeout:        0,
			callerDeadline: true,
			wantFailures:   0,
			wantDeadline:   false,
		},
		{
			name:           "the timeout replaces the caller's deadline, it does not inherit it",
			timeout:        time.Minute,
			callerDeadline: true,
			wantFailures:   0,
			wantDeadline:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useDispatchDefaults(t, application.DispatchDefaults{Timeout: tt.timeout})

			ctx := context.WithValue(context.Background(), ctxKey{}, "request-scoped")
			var cancel context.CancelFunc
			if tt.callerDeadline {
				ctx, cancel = context.WithTimeout(ctx, time.Hour)
			} else {
				ctx, cancel = context.WithCancel(ctx)
			}
			defer cancel()
			// The caller goes away as soon as the events are stored.
			store := &cancelOnAppendStore{MemoryStore: infrastructure.NewMemoryStore(), cancel: cancel}

			type seen struct {
				deadline    time.Time
				hasDeadline bool
				value       any
			}
			var mu sync.Mutex
			var handled []seen
			dispatcher := domain.NewEventDispatcher()
			if err := dispatcher.SubscribeWildcard(func(hctx context.Context, _ domain.EventEnvelope[any]) error {
				d, ok := hctx.Deadline()
				mu.Lock()
				handled = append(handled, seen{deadline: d, hasDeadline: ok, value: hctx.Value(ctxKey{})})
				mu.Unlock()
				if tt.blockUntilDone {
					<-hctx.Done()
				}
				return hctx.Err()
			}); err != nil {
				t.Fatalf("Failed to subscribe: %v", err)
			}

			uow := application.NewSimpleUnitOfWork(store, dispatcher)
			var failures []dispatchFailure
			uow.SetDispatchErrorHandler(func(hctx context.Context, env domain.EventEnvelope[any], err error) {
				mu.Lock()
				defer mu.Unlock()
				failures = append(failures, dispatchFailure{eventID: env.ID, eventType: env.EventType, ctxErr: hctx.Err(), err: err})
			})
			recordTwoEntities(t, uow, 1)

			start := time.Now()
			if err := uow.Commit(ctx); err != nil {
				t.Fatalf("Commit must not fail once the events are stored: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Errorf("Commit took %s; the dispatch timeout did not bound it", elapsed)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(handled) != 2 {
				t.Fatalf("Expected 2 dispatched events, got %d", len(handled))
			}
			for _, h := range handled {
				if h.hasDeadline != tt.wantDeadline {
					t.Errorf("Handler ctx has deadline = %v, want %v", h.hasDeadline, tt.wantDeadline)
				}
				if h.hasDeadline && time.Until(h.deadline) > tt.timeout {
					t.Errorf("Handler deadline %s away is beyond the %s timeout", time.Until(h.deadline), tt.timeout)
				}
				if h.value != "request-scoped" {
					t.Errorf("Handler lost the caller's context values: got %v", h.value)
				}
			}
			if len(failures) != tt.wantFailures {
				t.Fatalf("Expected %d reported failures, got %d: %v", tt.wantFailures, len(failures), failures)
			}
			for _, f := range failures {
				if !errors.Is(f.err, context.DeadlineExceeded) {
					t.Errorf("Expected the reported error to match context.DeadlineExceeded, got %v", f.err)
				}
				if !strings.Contains(f.err.Error(), "dispatch timeout of 50ms exceeded") {
					t.Errorf("Expected the reported error to name the dispatch timeout, got %v", f.err)
				}
				if f.ctxErr != nil {
					t.Errorf("The error handler must get a live context, got %v", f.ctxErr)
				}
			}
		})
	}
}

// TestCommit_DispatchErrorHandlerPanic swaps slog.Default and sets the package
// defaults, so it is sequential.
func TestCommit_DispatchErrorHandlerPanic(t *testing.T) {
	tests := []struct {
		name       string
		onInstance bool
	}{
		{name: "an instance handler panics", onInstance: true},
		{name: "the package default handler panics", onInstance: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logged := useBufferedSlogDefault(t)
			useDispatchDefaults(t, application.DispatchDefaults{})

			var calls atomic.Int64
			panicky := func(context.Context, domain.EventEnvelope[any], error) {
				calls.Add(1)
				panic("handler exploded")
			}

			store := infrastructure.NewMemoryStore()
			uow := application.NewSimpleUnitOfWork(store, failingDispatcher(t, errors.New("projection write failed")))
			if tt.onInstance {
				uow.SetDispatchErrorHandler(panicky)
			} else {
				application.SetDispatchDefaults(application.DispatchDefaults{ErrorHandler: panicky})
			}
			recordTwoEntities(t, uow, 1)

			var commitErr error
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Fatalf("A panic in the dispatch error handler escaped Commit: %v", r)
					}
				}()
				commitErr = uow.Commit(context.Background())
			}()
			if commitErr != nil {
				t.Fatalf("Commit must return nil once the events are stored: %v", commitErr)
			}

			if got := calls.Load(); got != 2 {
				t.Errorf("Expected the handler to be called for both failed events after a panic, got %d", got)
			}
			for _, id := range []string{"entity-1", "entity-2"} {
				events, err := store.GetEvents(context.Background(), id)
				if err != nil || len(events) != 1 {
					t.Errorf("Expected 1 stored event for %s, got %d (err %v)", id, len(events), err)
				}
			}

			out := logged()
			if got := strings.Count(out, "event stored but dispatch failed"); got != 2 {
				t.Errorf("Expected the original dispatch error logged once per event (2), got %d:\n%s", got, out)
			}
			if got := strings.Count(out, "dispatch error handler panicked"); got != 2 {
				t.Errorf("Expected the panic logged once per event (2), got %d:\n%s", got, out)
			}
			for _, want := range []string{"projection write failed", "handler exploded", "aggregate_id=entity-1", "aggregate_id=entity-2"} {
				if !strings.Contains(out, want) {
					t.Errorf("Expected the fallback log to contain %q, got:\n%s", want, out)
				}
			}
		})
	}
}

// runCommitsWhile commits on every unit of work from its own goroutine while
// mutate runs repeatedly on another, and returns how many failed events were
// committed in total. Every handler always fails, so each committed event is
// one dispatch failure that some error handler must receive.
func runCommitsWhile(t *testing.T, uows []*application.SimpleUnitOfWork, commitsPerUnit int, mutate func(i int)) int64 {
	t.Helper()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	mutated := make(chan struct{})
	go func() {
		defer close(mutated)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				mutate(i)
			}
		}
	}()

	var committed atomic.Int64
	for w, uow := range uows {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := 0; c < commitsPerUnit; c++ {
				entity := NewTestEntity(fmt.Sprintf("w%d-c%d", w, c), "Racer", "racer@example.com")
				if err := entity.RecordEvent(map[string]string{"n": "1"}, "test.race"); err != nil {
					t.Errorf("Failed to record event: %v", err)
					return
				}
				if err := uow.Track(entity); err != nil {
					t.Errorf("Failed to track entity: %v", err)
					return
				}
				if err := uow.Commit(context.Background()); err != nil {
					t.Errorf("Commit failed: %v", err)
					return
				}
				committed.Add(1)
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-mutated
	return committed.Load()
}

func newRaceUnits(t *testing.T, n int) []*application.SimpleUnitOfWork {
	t.Helper()
	dispatcher := failingDispatcher(t, errors.New("projection write failed"))
	uows := make([]*application.SimpleUnitOfWork, n)
	for i := range uows {
		uows[i] = application.NewSimpleUnitOfWork(infrastructure.NewMemoryStore(), dispatcher)
	}
	return uows
}

// TestCommit_SetDispatchErrorHandlerRace changes each unit's own handler while
// Commits run on it. It touches no package-level state, so it runs in parallel.
func TestCommit_SetDispatchErrorHandlerRace(t *testing.T) {
	t.Parallel()

	var a, b countingHandler
	uows := newRaceUnits(t, 4)
	for _, uow := range uows {
		uow.SetDispatchErrorHandler(a.handle)
	}
	committed := runCommitsWhile(t, uows, 50, func(i int) {
		h := a.handle
		if i%2 == 1 {
			h = b.handle
		}
		uows[i%len(uows)].SetDispatchErrorHandler(h)
	})

	if got := a.n.Load() + b.n.Load(); got != committed {
		t.Errorf("Expected every one of %d failed events reported exactly once, got %d", committed, got)
	}
}

// TestCommit_DispatchDefaultsRace changes the package-level defaults and each
// unit's own handler while Commits run. It sets package-level state, so it is
// sequential.
func TestCommit_DispatchDefaultsRace(t *testing.T) {
	var pkgA, pkgB, inst countingHandler
	useDispatchDefaults(t, application.DispatchDefaults{ErrorHandler: pkgA.handle})

	uows := newRaceUnits(t, 4)
	committed := runCommitsWhile(t, uows, 50, func(i int) {
		switch i % 4 {
		case 0:
			application.SetDispatchDefaults(application.DispatchDefaults{ErrorHandler: pkgA.handle, Timeout: time.Minute})
		case 1:
			application.SetDispatchDefaults(application.DispatchDefaults{ErrorHandler: pkgB.handle})
		case 2:
			uows[i%len(uows)].SetDispatchErrorHandler(inst.handle)
		default:
			// A nil instance handler falls back to the package default.
			uows[i%len(uows)].SetDispatchErrorHandler(nil)
		}
		_ = application.CurrentDispatchDefaults() // a reader racing the writers
	})

	if got := pkgA.n.Load() + pkgB.n.Load() + inst.n.Load(); got != committed {
		t.Errorf("Expected every one of %d failed events reported exactly once, got %d", committed, got)
	}
}

// TestCommit_DispatchErrorsUnwrapThroughTheHook pins that a handler's own
// error reaches the DispatchErrorHandler where errors.Is and errors.As find it.
func TestCommit_DispatchErrorsUnwrapThroughTheHook(t *testing.T) {
	t.Parallel()

	errRow := errors.New("resource row write failed")
	errGraph := errors.New("graph write failed")

	tests := []struct {
		name        string
		handlerErrs []error
		wantIs      []error
	}{
		{
			name:        "one handler fails with a wrapped sentinel",
			handlerErrs: []error{fmt.Errorf("upsert resources: %w", errRow)},
			wantIs:      []error{errRow},
		},
		{
			name:        "two handlers fail with different sentinels",
			handlerErrs: []error{errRow, errGraph},
			wantIs:      []error{errRow, errGraph},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dispatcher := domain.NewEventDispatcher()
			for _, herr := range tt.handlerErrs {
				if err := dispatcher.SubscribeWildcard(func(context.Context, domain.EventEnvelope[any]) error {
					return herr
				}); err != nil {
					t.Fatalf("Failed to subscribe: %v", err)
				}
			}

			uow := application.NewSimpleUnitOfWork(infrastructure.NewMemoryStore(), dispatcher)
			var mu sync.Mutex
			var reported []error
			uow.SetDispatchErrorHandler(func(_ context.Context, _ domain.EventEnvelope[any], err error) {
				mu.Lock()
				defer mu.Unlock()
				reported = append(reported, err)
			})
			recordTwoEntities(t, uow, 1)
			if err := uow.Commit(context.Background()); err != nil {
				t.Fatalf("Commit failed: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(reported) != 2 {
				t.Fatalf("Expected 2 reported failures, got %d", len(reported))
			}
			for _, err := range reported {
				for _, want := range tt.wantIs {
					if !errors.Is(err, want) {
						t.Errorf("errors.Is(reported, %q) = false; reported = %v", want, err)
					}
				}
			}
		})
	}
}

// TestNewSlogDispatchErrorHandler routes dispatch failures to a given logger,
// which is how a service keeps them in its own log stream.
func TestNewSlogDispatchErrorHandler(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	var mu sync.Mutex
	logger := slog.New(slog.NewJSONHandler(&lockedWriter{mu: &mu, w: &buf}, nil))

	uow := application.NewSimpleUnitOfWork(infrastructure.NewMemoryStore(), failingDispatcher(t, errors.New("projection write failed")))
	uow.SetDispatchErrorHandler(application.NewSlogDispatchErrorHandler(logger))
	recordTwoEntities(t, uow, 1)
	if err := uow.Commit(context.Background()); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	mu.Lock()
	out := buf.String()
	mu.Unlock()
	if got := strings.Count(out, `"level":"ERROR"`); got != 2 {
		t.Errorf("Expected one error record per failed event (2), got %d:\n%s", got, out)
	}
	for _, want := range []string{`"aggregate_id":"entity-1"`, `"aggregate_id":"entity-2"`, `"event_type":"test.e0"`, "projection write failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("Expected the logger's output to contain %q, got:\n%s", want, out)
		}
	}
}
