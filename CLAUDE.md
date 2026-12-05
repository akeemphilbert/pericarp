# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What This Is

Pericarp is a Go library implementing Event Sourcing and DDD primitives. It provides base types for aggregates, event envelopes, event stores, a unit of work, and an event dispatcher. It is the core library used by vine-os microservices.

## Constitution

[`CONSTITUTION.md`](CONSTITUTION.md) holds the non-negotiable rules for this repository.
On conflict, an article of the constitution outranks this file, `CONTRIBUTING.md`, `docs/`,
the journal, and any skill. Read it before an architectural change, and name the article
when you must work against one.

## Commands

```bash
# Development cycle (format → lint → test)
make dev-test

# Run all tests with race detection
make test

# Run a single test
go test -v -race -run TestEventEnvelope ./pkg/eventsourcing/domain/

# Lint
make lint

# Build
make build

# Full CI pipeline (deps → format → lint → test)
make ci

# Install golangci-lint
make install-tools
```

## Architecture

```
pkg/
├── ddd/                              # BaseEntity — embed in aggregates
├── eventsourcing/
│   ├── domain/                       # Interfaces and core types
│   │   ├── event.go                  # Event interface, EventEnvelope[T], BasicTripleEvent
│   │   ├── eventstore.go             # EventStore interface, sentinel errors, ToAnyEnvelope
│   │   ├── event_dispatcher.go       # EventDispatcher with pattern-matching subscriptions
│   │   ├── event_type.go             # EventTypeFor() helper, standard type constants
│   │   └── entity.go                 # Entity interface (for UnitOfWork tracking)
│   ├── infrastructure/               # EventStore implementations
│   │   ├── memory_eventstore.go      # In-memory store (testing)
│   │   └── file_eventstore.go        # File-based JSON store (development)
│   ├── application/                  # UnitOfWork
│   │   └── unit_of_work.go           # SimpleUnitOfWork — tracks entities, atomic commit
│   ├── compaction/                   # Collapse history to one full-state event per aggregate
│   │   └── compaction.go             # Compact() — archive, fsync, append snapshot, then delete
│   └── subscriptions/                # Opt-in crash-safe background subscriber runtime
│       ├── subscriber.go             # Subscriber loop over EventStore.ReadAfter
│       ├── checkpoint.go             # CheckpointStore/Batch interfaces
│       ├── gorm_checkpoint.go        # Transactional checkpoints; TxFromContext for handlers, ContextWithTx for callers grouping appends
│       ├── parking.go                # Poison-event ParkingLot (park, list, replay)
│       └── postgres_listener.go      # LISTEN/NOTIFY wake signals (pgx)
```

### Key Types and Their Relationships

**BaseEntity** (`pkg/ddd/entity.go`) — Embed in your aggregate root. Manages aggregate ID, sequence numbers, uncommitted events. Call `RecordEvent(payload, eventType)` to record new events, `ApplyEvent(ctx, envelope)` to replay from store.

**EventEnvelope[T]** (`domain/event.go`) — Generic wrapper around event payloads. Fields: `ID`, `AggregateID`, `EventType`, `Payload`, `Created`, `SequenceNo`, `Metadata`. Created via `NewEventEnvelope(payload, aggregateID, eventType, sequenceNo)`.

**EventStore** (`domain/eventstore.go`) — Interface for persistence. `Append()` uses optimistic concurrency (`expectedVersion`). Two implementations: `MemoryStore` (tests) and `FileStore` (dev).

**SimpleUnitOfWork** (`application/unit_of_work.go`) — Tracks multiple entities, commits their uncommitted events atomically to an EventStore. Optionally dispatches events to an EventDispatcher after commit.

**Compact** (`compaction/compaction.go`) — Collapses an event store's history at or below a watermark into one full-state event per surviving aggregate and moves the retired events to a JSONL archive. Per batch: write the archive, fsync, append the compaction events, then delete-and-record-the-manifest in one transaction. Stores opt in via `domain.CompactableEventStore` (`MemoryStore` and `GormEventStore` do; `FileStore` and `DynamoEventStore` do not, and are refused).

**EventDispatcher** (`domain/event_dispatcher.go`) — Subscribe to event types with pattern matching (`user.created`, `user.*`, `*.created`, `*.*`). Handlers run in parallel via `errgroup`.

**Subscriber** (`subscriptions/subscriber.go`) — Opt-in background worker over the store's global ordered feed (`EventStore.ReadAfter` + `Position`). Remembers one checkpoint per subscriber name; with `GormCheckpointStore`, handler writes through `TxFromContext` commit atomically with the checkpoint (exactly-once). Poison events are retried with backoff then parked (`WithParkingLot`); replicas coordinate via `FOR UPDATE SKIP LOCKED`; commits wake subscribers via Postgres LISTEN/NOTIFY or `InProcessNotifier`, with polling as the floor. Postgres 13+ required for the commit-visibility guard (`xid8`).

### Event Flow

1. Aggregate calls `BaseEntity.RecordEvent(payload, eventType)` — creates envelope, increments sequence number, adds to uncommitted list
2. `SimpleUnitOfWork.Track(entity)` registers the aggregate
3. `SimpleUnitOfWork.Commit(ctx)` calls `EventStore.Append()` with optimistic concurrency, then optionally dispatches to `EventDispatcher`

### Sequence Numbers

- New aggregates start at sequence 0 (no events); first event gets sequence 1
- Strict ordering enforced (no gaps)
- `expectedVersion` in `Append()` uses the sequence number before the new events

### Generics Pattern

`EventEnvelope[T]` is generic, but `EventStore` operates on `EventEnvelope[any]`. Use `ToAnyEnvelope[T]()` to convert typed envelopes for storage.

## Dependencies

Core: `github.com/segmentio/ksuid` (event IDs) and `golang.org/x/sync` (errgroup for parallel dispatch). Persistence/runtime: `gorm.io/gorm` (+ `glebarez/sqlite`, `gorm.io/driver/postgres`), `github.com/jackc/pgx/v5` (Postgres LISTEN/NOTIFY), AWS SDK (DynamoDB store). Auth (`pkg/auth`): `golang-jwt/jwt/v5`, `casbin`, `gorilla/sessions`, `golang.org/x/crypto`. Tests: `testcontainers-go`. Go 1.25+.

## Testing Conventions

- Table-driven tests with `t.Parallel()`
- Race detection enabled (`-race` flag)
- Tests colocated with source files
- `MemoryStore` used as the default test EventStore

## Architecture Decision Records

Architectural decisions are recorded as MADR documents in `docs/decisions/`, indexed in `docs/decisions/index.md`. Constitution Article XII says when one is required.

**When to read them:** At the start of any major task (new feature, architectural change, new package) read the index and the records that touch the packages you will change, so you do not contradict a prior decision. When you must reverse one, write a new record that supersedes it — do not edit the old one.

**When to write one:** A new package, a change to the event or store contract, a new store capability, a swapped foundational dependency, a breaking change to the exported surface, or a reversed decision. Not for routine bug fixes, test additions, or minor refactors.

**How:** Copy `docs/decisions/0000-adr-template.md` to the next number, fill every section — a record with one considered option is a note, not a decision — add the index row, and name the record in the pull request body. Status is `proposed` while the PR is open and `accepted` when it merges.

The former journal at `.claude/journal.md` is frozen history; do not append to it.