package application_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/infrastructure"
)

// cancelOnAppendStore cancels the caller's context as soon as an Append has
// succeeded. It stands in for a request that ends after the events are stored
// (a gateway timeout, a client disconnect) but before they are dispatched.
type cancelOnAppendStore struct {
	*infrastructure.MemoryStore
	cancel context.CancelFunc
}

func (s *cancelOnAppendStore) Append(ctx context.Context, aggregateID string, expectedVersion int, events ...domain.EventEnvelope[any]) error {
	if err := s.MemoryStore.Append(ctx, aggregateID, expectedVersion, events...); err != nil {
		return err
	}
	s.cancel()
	return nil
}

type ctxKey struct{}

// seenEvent is what a dispatch handler observed for one event.
type seenEvent struct {
	eventType string
	ctxErr    error
	value     any
}

// dispatchFailure is what a dispatch error handler observed for one event.
type dispatchFailure struct {
	eventID   string
	eventType string
	ctxErr    error
	err       error
}

// recordTwoEntities tracks two entities on uow and records eventsPerEntity
// events on each, with event types "test.e0", "test.e1", ...
func recordTwoEntities(t *testing.T, uow *application.SimpleUnitOfWork, eventsPerEntity int) {
	t.Helper()
	entity1 := NewTestEntity("entity-1", "One", "one@example.com")
	entity2 := NewTestEntity("entity-2", "Two", "two@example.com")
	if err := uow.Track(entity1, entity2); err != nil {
		t.Fatalf("Failed to track entities: %v", err)
	}
	for _, entity := range []*TestEntity{entity1, entity2} {
		for i := 0; i < eventsPerEntity; i++ {
			eventType := "test.e" + strconv.Itoa(i)
			if err := entity.RecordEvent(map[string]string{"n": eventType}, eventType); err != nil {
				t.Fatalf("Failed to record event: %v", err)
			}
		}
	}
}

func TestCommit_DispatchOutlivesCallerContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		eventsPerEntity int
	}{
		{name: "one event per aggregate", eventsPerEntity: 1},
		{name: "several events per aggregate", eventsPerEntity: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "request-scoped"))
			defer cancel()
			store := &cancelOnAppendStore{MemoryStore: infrastructure.NewMemoryStore(), cancel: cancel}

			var mu sync.Mutex
			var seen []seenEvent
			dispatcher := domain.NewEventDispatcher()
			if err := dispatcher.SubscribeWildcard(func(hctx context.Context, env domain.EventEnvelope[any]) error {
				mu.Lock()
				defer mu.Unlock()
				seen = append(seen, seenEvent{eventType: env.EventType, ctxErr: hctx.Err(), value: hctx.Value(ctxKey{})})
				// A projection writing through ctx fails once ctx is cancelled.
				return hctx.Err()
			}); err != nil {
				t.Fatalf("Failed to subscribe: %v", err)
			}

			uow := application.NewSimpleUnitOfWork(store, dispatcher)
			var failures []dispatchFailure
			uow.SetDispatchErrorHandler(func(_ context.Context, env domain.EventEnvelope[any], err error) {
				mu.Lock()
				defer mu.Unlock()
				failures = append(failures, dispatchFailure{eventID: env.ID, err: err})
			})
			recordTwoEntities(t, uow, tt.eventsPerEntity)

			if err := uow.Commit(ctx); err != nil {
				t.Fatalf("Commit failed: %v", err)
			}
			if ctx.Err() == nil {
				t.Fatal("test setup: expected the caller's context to be cancelled by the Append")
			}

			mu.Lock()
			defer mu.Unlock()
			want := 2 * tt.eventsPerEntity
			if len(seen) != want {
				t.Fatalf("Expected handlers to receive %d events, got %d", want, len(seen))
			}
			for _, s := range seen {
				if s.ctxErr != nil {
					t.Errorf("Event %q was dispatched with a cancelled context: %v", s.eventType, s.ctxErr)
				}
				if s.value != "request-scoped" {
					t.Errorf("Event %q lost the caller's context values: got %v", s.eventType, s.value)
				}
			}
			if len(failures) != 0 {
				t.Errorf("Expected no dispatch failures, got %d: %v", len(failures), failures)
			}
		})
	}
}

func TestCommit_DispatchErrorsReachTheHook(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		eventsPerEntity int
		failingTypes    map[string]bool
		wantFailures    int
	}{
		{
			name:            "one failing event",
			eventsPerEntity: 2,
			failingTypes:    map[string]bool{"test.e1": true},
			wantFailures:    2, // test.e1 on each of the two aggregates
		},
		{
			name:            "every event fails and every failure is reported",
			eventsPerEntity: 3,
			failingTypes:    map[string]bool{"test.e0": true, "test.e1": true, "test.e2": true},
			wantFailures:    6,
		},
		{
			name:            "no event fails",
			eventsPerEntity: 2,
			failingTypes:    map[string]bool{},
			wantFailures:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			store := infrastructure.NewMemoryStore()
			handlerErr := errors.New("projection write failed")

			var mu sync.Mutex
			dispatched := 0
			dispatcher := domain.NewEventDispatcher()
			if err := dispatcher.SubscribeWildcard(func(_ context.Context, env domain.EventEnvelope[any]) error {
				mu.Lock()
				dispatched++
				mu.Unlock()
				if tt.failingTypes[env.EventType] {
					return handlerErr
				}
				return nil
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
			recordTwoEntities(t, uow, tt.eventsPerEntity)

			ctx := context.Background()
			if err := uow.Commit(ctx); err != nil {
				t.Fatalf("Commit must not fail on a dispatch error once events are stored: %v", err)
			}

			for _, id := range []string{"entity-1", "entity-2"} {
				events, err := store.GetEvents(ctx, id)
				if err != nil {
					t.Fatalf("Failed to get events for %s: %v", id, err)
				}
				if len(events) != tt.eventsPerEntity {
					t.Errorf("Expected %d stored events for %s, got %d", tt.eventsPerEntity, id, len(events))
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if want := 2 * tt.eventsPerEntity; dispatched != want {
				t.Errorf("Expected every event dispatched after a failure (%d), got %d", want, dispatched)
			}
			if len(failures) != tt.wantFailures {
				t.Fatalf("Expected %d dispatch failures reported, got %d: %v", tt.wantFailures, len(failures), failures)
			}
			ids := make(map[string]bool)
			for _, f := range failures {
				if !tt.failingTypes[f.eventType] {
					t.Errorf("Hook reported event type %q, which did not fail", f.eventType)
				}
				if f.err == nil || !strings.Contains(f.err.Error(), handlerErr.Error()) {
					t.Errorf("Hook error %v does not carry the handler's error", f.err)
				}
				if f.ctxErr != nil {
					t.Errorf("Hook received a cancelled context: %v", f.ctxErr)
				}
				if ids[f.eventID] {
					t.Errorf("Event %s reported more than once", f.eventID)
				}
				ids[f.eventID] = true
			}
		})
	}
}

// TestCommit_DispatchErrorLoggedByDefault swaps slog's default logger, which
// is process-global, so it cannot run in parallel. As a top-level sequential
// test it runs before any parallel test in the package is released.
func TestCommit_DispatchErrorLoggedByDefault(t *testing.T) {
	useDispatchDefaults(t, application.DispatchDefaults{})
	var buf bytes.Buffer
	var bufMu sync.Mutex
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &bufMu, w: &buf}, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	dispatcher := domain.NewEventDispatcher()
	if err := dispatcher.SubscribeWildcard(func(context.Context, domain.EventEnvelope[any]) error {
		return errors.New("projection write failed")
	}); err != nil {
		t.Fatalf("Failed to subscribe: %v", err)
	}

	uow := application.NewSimpleUnitOfWork(infrastructure.NewMemoryStore(), dispatcher)
	recordTwoEntities(t, uow, 1)

	if err := uow.Commit(context.Background()); err != nil {
		t.Fatalf("Commit failed: %v", err)
	}

	bufMu.Lock()
	out := buf.String()
	bufMu.Unlock()
	for _, want := range []string{"projection write failed", "aggregate_id=entity-1", "aggregate_id=entity-2", "event_type=test.e0"} {
		if !strings.Contains(out, want) {
			t.Errorf("Expected default dispatch-error log to contain %q, got:\n%s", want, out)
		}
	}
	if got := strings.Count(out, "level=ERROR"); got != 2 {
		t.Errorf("Expected one error log line per failed event (2), got %d:\n%s", got, out)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
