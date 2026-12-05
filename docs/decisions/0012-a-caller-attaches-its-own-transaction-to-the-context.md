---
layout: default
title: "0012. Caller-attached transaction"
parent: Decisions
nav_order: 12
status: proposed
date: 2026-12-05
decision-makers: aphilbert
---

# 0012. A caller attaches its own transaction to the context, and the GORM store's appends join it

## Context and problem statement

`GormEventStore.Append` already joins a transaction it finds on the context
(`subscriptions.TxFromContext`), behind a savepoint per append, when that
transaction belongs to the store's own connection pool. That seam was built for
subscriber handlers ([0008](0008-crash-safe-subscriber-runtime.md)), and only a
`GormCheckpointStore` batch or a parking-lot replay could attach a transaction,
because the context key is unexported. A caller that writes many aggregates in
one burst — several `SimpleUnitOfWork` commits in a row — wants one transaction
and one commit for the group, and had no way to ask for it. The question was
how to let that caller in without changing the store contract.

## Decision drivers

- Additive only: no exported name changes, no interface gains a method
  ([Article X](../../CONSTITUTION.md#article-x--the-exported-surface-is-a-contract)).
  A caller that attaches nothing must see exactly the old behaviour.
- One join path. The store already has a tested ambient-transaction join with
  savepoints and a pool guard; a second mechanism would drift from it.
- Dependencies point inward ([Article II](../../CONSTITUTION.md#article-ii--dependencies-point-inward)):
  `domain` and `application` must not learn about GORM.
- `SimpleUnitOfWork.Commit` already passes its context to `Append`, so a
  context-carried transaction reaches every append without touching the unit of
  work.

## Considered options

1. **Export the attach half of the existing seam** — `subscriptions.ContextWithTx`
   beside the already-exported `TxFromContext`, using the same key.
2. **A store-scoped handle** — `GormEventStore.WithTx(tx) *GormEventStore`,
   returning a store bound to one transaction.
3. **A transactional method on the store contract** — for example
   `EventStore.AppendMany` or a `Transactional` capability interface in `domain`.
4. **Leave it unexported** — callers write their own GORM inserts into the
   events table inside their transaction.

## Decision outcome

Chosen option: **option 1**, because it is one new function over a join path
that already exists and is already tested, it changes no existing signature,
and the unit of work carries it for free through the context it already
passes.

### Consequences

- Good: a caller groups any number of appends — direct, or through several
  units of work — in one transaction it owns, and commits once.
- Good: subscriber batches and parking-lot replays now attach through the same
  function, so there is one place that writes the key.
- Bad: the function lives in `subscriptions`, a package named for the
  background runtime, because that is where the key and `TxFromContext` already
  live; a caller with no subscriber imports it for this alone.
- Bad: `SimpleUnitOfWork.Commit` dispatches once its appends return, which under
  a caller's transaction is before the caller commits. A dispatch handler that
  writes outside the transaction is not undone by the caller's rollback. This
  is documented on `ContextWithTx` and in the how-to, not changed.
- Neutral: only GORM-backed writers honour the attachment. `MemoryStore`,
  `FileStore` and `DynamoEventStore` ignore it; a later record may add a
  declared capability (option 3) if a second store needs grouping.

### Confirmation

`pkg/eventsourcing/subscriptions/tx_context_test.go`, under `make test`: two
direct appends, and two unit-of-work commits, under one attached transaction
are invisible until the caller ends it, then commit together or roll back
together; a transaction on a foreign database is not joined; and a context with
none attached returns nil. The existing ambient-append suite
(`gorm_ambient_append_test.go`) still covers the savepoint bracketing.

## Pros and cons of the options

### Option 1 — export the attach half

- Good, because it is additive and reuses the tested join, pool guard and
  savepoints.
- Good, because the unit of work needs no change.
- Bad, because the transaction is implicit in the context, so a caller can
  forget it is attached; the pool guard limits the damage to the store's own
  database.

### Option 2 — a store-scoped handle

- Good, because the binding is explicit in the value the caller holds.
- Bad, because the unit of work is built with one store, so a caller grouping
  several units of work builds each against a new handle; and the handle is a
  second join path beside the context one the store keeps for subscribers.

### Option 3 — a transactional method on the store contract

- Good, because every store could declare whether it can group appends.
- Bad, because adding a method to `EventStore` breaks every consumer that
  implements it (Article X), and a new capability interface is a contract change
  (Article XII) for a need only the GORM store can meet today.

### Option 4 — leave it unexported

- Good, because nothing changes here.
- Bad, because callers would write rows into the events table themselves,
  bypassing the append contract — sequence checks, conflict errors, positions
  ([0001](0001-event-sourcing-append-contract.md)).

## More information

Code: `pkg/eventsourcing/subscriptions/gorm_checkpoint.go` (`ContextWithTx`,
`TxFromContext`), `pkg/eventsourcing/infrastructure/gorm_store.go` (`Append`,
`appendInTx`), `pkg/eventsourcing/subscriptions/gorm_parking.go`. Tracked as
bead wm-pyiix0. Usage: [How to append to several aggregates in one database
transaction](../how-to.md#how-to-append-to-several-aggregates-in-one-database-transaction).
