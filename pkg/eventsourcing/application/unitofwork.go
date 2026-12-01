package application

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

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
// that event was stored; err carries every handler error for that event. ctx
// is the context the event was dispatched under: the caller's values, without
// its cancellation or deadline.
//
// The handler runs synchronously inside Commit, so it must not block for long.
type DispatchErrorHandler func(ctx context.Context, event domain.EventEnvelope[any], err error)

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
// dispatch failed after a successful commit. A nil handler restores the
// default, which logs every such failure at error level through
// slog.Default(), so a failed projection is visible without any setup.
func (uow *SimpleUnitOfWork) SetDispatchErrorHandler(handler DispatchErrorHandler) {
	uow.mu.Lock()
	defer uow.mu.Unlock()
	uow.onDispatchError = handler
}

// logDispatchError is the default DispatchErrorHandler.
func logDispatchError(ctx context.Context, event domain.EventEnvelope[any], err error) {
	slog.Default().ErrorContext(ctx, "pericarp: event stored but dispatch failed; projections may be behind the event store",
		slog.String("event_id", event.ID),
		slog.String("event_type", event.EventType),
		slog.String("aggregate_id", event.AggregateID),
		slog.Int("sequence_no", event.SequenceNo),
		slog.String("transaction_id", event.TransactionID),
		slog.Any("error", err),
	)
}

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
		dispatchCommitted(ctx, dispatcher, onDispatchError, allEvents)
	}

	return nil
}

// dispatchCommitted dispatches events that are already stored.
//
// The events are dispatched under context.WithoutCancel(ctx). Once the Append
// has succeeded the events exist, and a caller that goes away now (a gateway
// timeout, a client disconnect) must not cancel the synchronous handlers that
// bring projections up to date with them. The caller's values still reach the
// handlers.
//
// A dispatch failure does not fail the commit: the events are persisted, and
// failing Commit would invite the caller to retry a write that already
// happened. Every event is dispatched even when an earlier one failed, and
// every failure goes to onDispatchError — or, when that is nil, to
// logDispatchError.
func dispatchCommitted(ctx context.Context, dispatcher *domain.EventDispatcher, onDispatchError DispatchErrorHandler, events []domain.EventEnvelope[any]) {
	dispatchCtx := context.WithoutCancel(ctx)
	if onDispatchError == nil {
		onDispatchError = logDispatchError
	}
	for _, event := range events {
		if err := dispatcher.Dispatch(dispatchCtx, event); err != nil {
			onDispatchError(dispatchCtx, event, err)
		}
	}
}

// Rollback clears the tracking of entities without clearing their uncommitted events.
func (uow *SimpleUnitOfWork) Rollback() error {
	uow.mu.Lock()
	defer uow.mu.Unlock()

	uow.entities = make(map[string]domain.Entity)
	uow.expectedVersions = make(map[string]int)

	return nil
}
