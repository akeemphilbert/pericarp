package application

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/segmentio/ksuid"
)

// UnitOfWork is an interface for managing transactions across multiple entities.
// It provides atomic persistence of uncommitted events from tracked entities.
type UnitOfWork interface {
	// Track registers one or more entities to be included in the unit of work.
	// The expected version for optimistic concurrency is computed by subtracting
	// uncommitted events from the current sequence number, so Track works correctly
	// regardless of whether RecordEvent was called before or after Track.
	// If any entity is invalid or already tracked, an error is returned and no entities are tracked.
	Track(entities ...domain.Entity) error

	// Commit persists all uncommitted events from all tracked entities atomically.
	// If any entity fails to persist, the entire commit fails and rollback occurs.
	// After successful persistence, events are optionally dispatched via EventDispatcher.
	// A dispatch failure does not fail a commit whose events are already stored.
	Commit(ctx context.Context) error

	// Rollback clears the tracking of entities without clearing their uncommitted events.
	// This allows entities to be retried in a new unit of work.
	Rollback() error
}

// DispatchErrorHandler receives a dispatch failure from SimpleUnitOfWork.Commit.
// It is called once for every event whose dispatch returned an error, after
// that event was stored. err wraps the error of each handler that failed for
// that event, so errors.Is and errors.As match any of them; it does not say
// which handler failed. When a dispatch timeout cut the event off, err also
// matches context.DeadlineExceeded (provided the handler returned its
// context's error) and its message names the timeout.
//
// ctx carries the caller's values, without its cancellation, its deadline or
// the dispatch timeout, so the handler can still do its own I/O.
//
// The handler runs synchronously inside Commit, so it must not block for long.
// A panic in it is recovered: the original dispatch error and the panic are
// both logged through slog.Default(), and Commit still returns nil.
type DispatchErrorHandler func(ctx context.Context, event domain.EventEnvelope[any], err error)

// DispatchDefaults configures dispatch for every SimpleUnitOfWork, including
// ones built before the defaults were set: Commit reads them each time it
// dispatches. The zero value is the built-in behavior.
type DispatchDefaults struct {
	// ErrorHandler receives every dispatch failure of a unit of work that has
	// no handler of its own (see SimpleUnitOfWork.SetDispatchErrorHandler).
	// nil logs each failure at error level through slog.Default().
	ErrorHandler DispatchErrorHandler

	// Timeout bounds the dispatch of each committed event. When it is greater
	// than zero, the event's handlers run under a context that expires after
	// Timeout, and a handler cut off by it is reported to the error handler
	// like any other failure. Zero or less means no timeout. The bound works
	// through the context: a handler that ignores its ctx is not cut off.
	Timeout time.Duration
}

// dispatchDefaults holds the package-level DispatchDefaults. nil means the
// zero value.
var dispatchDefaults atomic.Pointer[DispatchDefaults]

// SetDispatchDefaults sets the dispatch defaults for every SimpleUnitOfWork in
// the process and returns the previous ones. It is safe to call concurrently
// with Commit; a Commit already dispatching keeps the defaults it started with.
// Call it once at startup:
//
//	application.SetDispatchDefaults(application.DispatchDefaults{
//		ErrorHandler: application.NewSlogDispatchErrorHandler(logger),
//		Timeout:      30 * time.Second,
//	})
func SetDispatchDefaults(defaults DispatchDefaults) DispatchDefaults {
	previous := dispatchDefaults.Swap(&defaults)
	if previous == nil {
		return DispatchDefaults{}
	}
	return *previous
}

// CurrentDispatchDefaults returns the dispatch defaults in effect.
func CurrentDispatchDefaults() DispatchDefaults {
	if current := dispatchDefaults.Load(); current != nil {
		return *current
	}
	return DispatchDefaults{}
}

// NewSlogDispatchErrorHandler returns a DispatchErrorHandler that logs each
// failure at error level through logger, with the event's id, type,
// aggregate id, sequence number and transaction id. A nil logger logs through
// slog.Default() at the time of each failure, which is the built-in default.
func NewSlogDispatchErrorHandler(logger *slog.Logger) DispatchErrorHandler {
	return func(ctx context.Context, event domain.EventEnvelope[any], err error) {
		l := logger
		if l == nil {
			l = slog.Default()
		}
		l.ErrorContext(ctx, "pericarp: event stored but dispatch failed; projections may be behind the event store",
			slog.String("event_id", event.ID),
			slog.String("event_type", event.EventType),
			slog.String("aggregate_id", event.AggregateID),
			slog.Int("sequence_no", event.SequenceNo),
			slog.String("transaction_id", event.TransactionID),
			slog.Any("error", err),
		)
	}
}

// SimpleUnitOfWork is the default implementation of UnitOfWork.
// It provides atomic event persistence across multiple entities with optimistic concurrency control.
type SimpleUnitOfWork struct {
	eventStore       domain.EventStore
	dispatcher       *domain.EventDispatcher
	onDispatchError  DispatchErrorHandler
	entities         map[string]domain.Entity
	expectedVersions map[string]int
	mu               sync.RWMutex
}

// NewSimpleUnitOfWork creates a new SimpleUnitOfWork instance.
// eventStore is required for persisting events.
// dispatcher is optional and can be nil if event dispatch is not needed.
func NewSimpleUnitOfWork(eventStore domain.EventStore, dispatcher *domain.EventDispatcher) *SimpleUnitOfWork {
	return &SimpleUnitOfWork{
		eventStore:       eventStore,
		dispatcher:       dispatcher,
		entities:         make(map[string]domain.Entity),
		expectedVersions: make(map[string]int),
	}
}

// SetDispatchErrorHandler sets the handler that receives each event whose
// dispatch failed after a successful commit of this unit of work. It overrides
// DispatchDefaults.ErrorHandler for this unit only. A nil handler restores the
// fallback: the package default handler when one is set, and otherwise logging
// at error level through slog.Default(), so a failed projection is visible
// without any setup.
func (uow *SimpleUnitOfWork) SetDispatchErrorHandler(handler DispatchErrorHandler) {
	uow.mu.Lock()
	defer uow.mu.Unlock()
	uow.onDispatchError = handler
}

// logDispatchError is the built-in DispatchErrorHandler.
var logDispatchError = NewSlogDispatchErrorHandler(nil)

// Track registers one or more entities to be included in the unit of work.
func (uow *SimpleUnitOfWork) Track(entities ...domain.Entity) error {
	if len(entities) == 0 {
		return nil // No entities to track, nothing to do
	}

	uow.mu.Lock()
	defer uow.mu.Unlock()

	// Validate all entities first before tracking any
	for _, entity := range entities {
		if entity == nil {
			return fmt.Errorf("entity cannot be nil")
		}

		aggregateID := entity.GetID()
		if aggregateID == "" {
			return fmt.Errorf("entity must have a non-empty aggregate ID")
		}

		// Check if entity is already tracked (either in this batch or previously tracked)
		if _, exists := uow.entities[aggregateID]; exists {
			return fmt.Errorf("entity with aggregate ID %q is already tracked", aggregateID)
		}
	}

	// Check for duplicates within the batch
	seen := make(map[string]bool)
	for _, entity := range entities {
		aggregateID := entity.GetID()
		if seen[aggregateID] {
			return fmt.Errorf("duplicate entity with aggregate ID %q in batch", aggregateID)
		}
		seen[aggregateID] = true
	}

	// All validations passed, now track all entities
	for _, entity := range entities {
		aggregateID := entity.GetID()
		uow.entities[aggregateID] = entity
		// Compute the version before any uncommitted events, so Track works
		// regardless of whether RecordEvent was called before or after Track.
		uow.expectedVersions[aggregateID] = entity.GetSequenceNo() - len(entity.GetUncommittedEvents())
	}

	return nil
}

// Commit persists all uncommitted events from all tracked entities atomically.
func (uow *SimpleUnitOfWork) Commit(ctx context.Context) error {
	uow.mu.Lock()

	// Collect all uncommitted events from all tracked entities
	eventsByAggregate := make(map[string][]domain.EventEnvelope[any])

	for aggregateID, entity := range uow.entities {
		uncommitted := entity.GetUncommittedEvents()
		if len(uncommitted) > 0 {
			eventsByAggregate[aggregateID] = uncommitted
		}
	}

	// If no events to commit, just clear tracking
	if len(eventsByAggregate) == 0 {
		uow.entities = make(map[string]domain.Entity)
		uow.expectedVersions = make(map[string]int)
		uow.mu.Unlock()
		return nil
	}

	// Stamp all events with the same transaction ID, then build allEvents from the stamped slices
	transactionID := ksuid.New().String()
	var allEvents []domain.EventEnvelope[any]
	for _, events := range eventsByAggregate {
		for i := range events {
			events[i].TransactionID = transactionID
		}
		allEvents = append(allEvents, events...)
	}

	// Store references before unlocking
	entities := make(map[string]domain.Entity, len(uow.entities))
	for k, v := range uow.entities {
		entities[k] = v
	}
	expectedVersions := make(map[string]int, len(uow.expectedVersions))
	for k, v := range uow.expectedVersions {
		expectedVersions[k] = v
	}
	dispatcher := uow.dispatcher
	onDispatchError := uow.onDispatchError
	uow.mu.Unlock()

	// Persist events for each aggregate with optimistic concurrency control
	for aggregateID, events := range eventsByAggregate {
		expectedVersion := expectedVersions[aggregateID]

		// Append events to event store with expected version
		if err := uow.eventStore.Append(ctx, aggregateID, expectedVersion, events...); err != nil {
			// Rollback on failure
			_ = uow.Rollback()
			return fmt.Errorf("failed to persist events for aggregate %q: %w", aggregateID, err)
		}
	}

	// Clear uncommitted events from all entities
	uow.mu.Lock()
	for _, entity := range entities {
		entity.ClearUncommittedEvents()
	}
	// Clear tracking
	uow.entities = make(map[string]domain.Entity)
	uow.expectedVersions = make(map[string]int)
	uow.mu.Unlock()

	if dispatcher != nil && len(allEvents) > 0 {
		defaults := CurrentDispatchDefaults()
		if onDispatchError == nil {
			onDispatchError = defaults.ErrorHandler
		}
		dispatchCommitted(ctx, dispatcher, onDispatchError, defaults.Timeout, allEvents)
	}

	return nil
}

// dispatchCommitted dispatches events that are already stored.
//
// The events are dispatched under context.WithoutCancel(ctx). Once the Append
// has succeeded the events exist, and a caller that goes away now (a gateway
// timeout, a client disconnect) must not cancel the synchronous handlers that
// bring projections up to date with them. The caller's values still reach the
// handlers. Dropping the caller's deadline also drops its bound, so a timeout
// greater than zero puts a bound of its own on each event's dispatch.
//
// A dispatch failure does not fail the commit: the events are persisted, and
// failing Commit would invite the caller to retry a write that already
// happened. Every event is dispatched even when an earlier one failed, and
// every failure goes to onDispatchError — or, when that is nil, to
// logDispatchError.
func dispatchCommitted(ctx context.Context, dispatcher *domain.EventDispatcher, onDispatchError DispatchErrorHandler, timeout time.Duration, events []domain.EventEnvelope[any]) {
	detached := context.WithoutCancel(ctx)
	if onDispatchError == nil {
		onDispatchError = logDispatchError
	}
	for _, event := range events {
		if err := dispatchOne(detached, dispatcher, timeout, event); err != nil {
			reportDispatchError(detached, onDispatchError, event, err)
		}
	}
}

// dispatchOne dispatches one event under detached, bounded by timeout when it
// is greater than zero.
func dispatchOne(detached context.Context, dispatcher *domain.EventDispatcher, timeout time.Duration, event domain.EventEnvelope[any]) error {
	if timeout <= 0 {
		return dispatcher.Dispatch(detached, event)
	}
	dispatchCtx, cancel := context.WithTimeout(detached, timeout)
	defer cancel()
	err := dispatcher.Dispatch(dispatchCtx, event)
	if err != nil && dispatchCtx.Err() != nil {
		return fmt.Errorf("%w (dispatch timeout of %s exceeded)", err, timeout)
	}
	return err
}

// reportDispatchError passes one dispatch failure to handler. The event is
// already stored, so a panic in handler must not escape Commit: it would turn
// a saved write into a failed request and invite a retry. A panic is
// recovered, and the original failure and the panic are both logged through
// slog.Default().
func reportDispatchError(ctx context.Context, handler DispatchErrorHandler, event domain.EventEnvelope[any], err error) {
	defer func() {
		if r := recover(); r != nil {
			logDispatchError(ctx, event, err)
			slog.Default().ErrorContext(ctx, "pericarp: dispatch error handler panicked; the dispatch error was logged by default in its place",
				slog.String("event_id", event.ID),
				slog.String("event_type", event.EventType),
				slog.String("aggregate_id", event.AggregateID),
				slog.Any("panic", r),
				slog.String("stack", string(debug.Stack())),
			)
		}
	}()
	handler(ctx, event, err)
}

// Rollback clears the tracking of entities without clearing their uncommitted events.
func (uow *SimpleUnitOfWork) Rollback() error {
	uow.mu.Lock()
	defer uow.mu.Unlock()

	uow.entities = make(map[string]domain.Entity)
	uow.expectedVersions = make(map[string]int)

	return nil
}
