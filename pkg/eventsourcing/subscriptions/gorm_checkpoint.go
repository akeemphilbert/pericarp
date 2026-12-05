package subscriptions

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// GormCheckpointModel is the GORM model for subscriber checkpoints. The table
// is owned and auto-migrated by pericarp.
type GormCheckpointModel struct {
	Subscriber string    `gorm:"primaryKey;column:subscriber"`
	Position   int64     `gorm:"column:position;not null"`
	UpdatedAt  time.Time `gorm:"column:updated_at"`
}

// TableName returns the table name for the checkpoint model.
func (GormCheckpointModel) TableName() string {
	return "subscriber_checkpoints"
}

// GormCheckpointStore is a database-backed CheckpointStore. Each batch runs
// inside one database transaction: handlers that write to the same database
// through the batch transaction (TxFromContext) commit atomically with the
// checkpoint advance — exactly-once processing for same-database handlers.
//
// On Postgres the checkpoint row is locked with FOR UPDATE SKIP LOCKED, so N
// processes running the same subscriber coordinate as active/passive
// replicas: one wins each cycle, the others skip. SQLite relies on its
// serialized writers (single process).
type GormCheckpointStore struct {
	db       *gorm.DB
	postgres bool
	// ensured memoizes subscribers whose checkpoint row has been confirmed to
	// exist for this store's lifetime, so ensure() runs once per subscriber
	// instead of on every Acquire (see ensureOnce).
	ensured sync.Map
	// ensuring collapses concurrent first-time ensures for the same subscriber
	// into a single flight, so a concurrent wake burst can't slip N goroutines
	// past the ensured memo and fire N redundant INSERTs (see ensureOnce).
	ensuring singleflight.Group
}

var _ CheckpointStore = (*GormCheckpointStore)(nil)

// NewGormCheckpointStore creates a checkpoint store and auto-migrates the
// subscriber_checkpoints table. Like the event feed itself, it supports
// Postgres and SQLite: replica coordination relies on row locking (Postgres)
// or serialized writers (SQLite), and other engines would silently
// double-process events.
func NewGormCheckpointStore(db *gorm.DB) (*GormCheckpointStore, error) {
	dialect := db.Name()
	if dialect != "postgres" && dialect != "sqlite" {
		return nil, fmt.Errorf("checkpoint store supports postgres and sqlite, got dialect %q", dialect)
	}
	if err := db.AutoMigrate(&GormCheckpointModel{}); err != nil {
		return nil, fmt.Errorf("failed to auto-migrate subscriber_checkpoints table: %w", err)
	}
	return &GormCheckpointStore{db: db, postgres: dialect == "postgres"}, nil
}

// Acquire begins a batch transaction holding the subscriber's checkpoint row.
// On Postgres, acquired is false when another process holds the row.
func (g *GormCheckpointStore) Acquire(ctx context.Context, subscriber string) (Batch, bool, error) {
	// Ensure the row exists before locking it, at most once per subscriber for
	// this store's lifetime (see ensureOnce). Runs outside the batch
	// transaction so a no-op conflict never interacts with row locks.
	if err := g.ensureOnce(ctx, subscriber); err != nil {
		return nil, false, err
	}

	// The transaction deliberately outlives ctx: its lifecycle is owned by
	// Batch.Commit/Rollback, and a batch in flight when the subscriber's run
	// context is cancelled must drain — database/sql would otherwise
	// auto-rollback the transaction the moment ctx is cancelled, silently
	// discarding handler writes and the checkpoint advance.
	tx := g.db.WithContext(context.WithoutCancel(ctx)).Begin()
	if tx.Error != nil {
		return nil, false, fmt.Errorf("failed to begin batch transaction: %w", tx.Error)
	}

	query := tx.Model(&GormCheckpointModel{}).Where("subscriber = ?", subscriber)
	if g.postgres {
		query = query.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
	}
	var rows []GormCheckpointModel
	if err := query.Find(&rows).Error; err != nil {
		_ = tx.Rollback()
		return nil, false, fmt.Errorf("failed to lock checkpoint row: %w", err)
	}
	if len(rows) == 0 {
		if err := tx.Rollback().Error; err != nil {
			return nil, false, fmt.Errorf("failed to release batch transaction: %w", err)
		}
		if g.postgres {
			// The row exists (ensured above) but is locked by another
			// process — skip this cycle.
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("checkpoint row for subscriber %q disappeared", subscriber)
	}

	return &gormBatch{tx: tx, subscriber: subscriber, position: rows[0].Position}, true, nil
}

// Position returns the subscriber's committed checkpoint (0 if unknown).
func (g *GormCheckpointStore) Position(ctx context.Context, subscriber string) (int64, error) {
	var rows []GormCheckpointModel
	if err := g.db.WithContext(ctx).Where("subscriber = ?", subscriber).Find(&rows).Error; err != nil {
		return 0, fmt.Errorf("failed to read checkpoint: %w", err)
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rows[0].Position, nil
}

// Reset sets the subscriber's checkpoint, creating the row if needed. On
// Postgres it blocks until any in-flight batch for the subscriber finishes
// (the batch transaction holds the row). On SQLite a concurrent in-flight
// batch is not blocked; instead its Commit detects that the checkpoint moved
// and aborts, so the reset always wins and processing resumes from the reset
// position.
func (g *GormCheckpointStore) Reset(ctx context.Context, subscriber string, position int64) error {
	return g.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "subscriber"}},
		DoUpdates: clause.Assignments(map[string]any{"position": position, "updated_at": time.Now()}),
	}).Create(&GormCheckpointModel{Subscriber: subscriber, Position: position, UpdatedAt: time.Now()}).Error
}

// ensureOnce runs ensure() at most once per subscriber for this store's
// lifetime, memoizing the result so the INSERT ... ON CONFLICT DO NOTHING no
// longer runs on every Acquire — that redundant write transaction per
// subscriber wake is gone after the first one.
//
// Concurrency: a plain Load-then-ensure would let two goroutines racing the
// first Acquire (e.g. a concurrent wake burst) both miss the memo and both run
// ensure(), re-introducing the write amplification this removes. The
// singleflight collapses them into one execution. The memo is set only on
// success, so a failed ensure leaves nothing memoized and the next Acquire
// retries.
//
// Cancellation: each caller waits on the flight via DoChan and its own
// ctx.Done, so a caller whose ctx is cancelled returns promptly instead of
// blocking behind another goroutine's in-flight ensure (which may be sitting
// on a DB lock for the whole busy_timeout). The flight itself runs on a
// WithoutCancel context: singleflight hands the first caller's ctx to the
// shared work, and letting that caller's cancellation fail the INSERT would
// poison the result for every joined waiter (the same pattern as the
// registration singleflight in auth/infrastructure/providers/mastodon.go).
//
// Behaviour change from healing every cycle: a checkpoint row DELETEd out from
// under a running store is no longer recreated by the next Acquire. Acquire
// then fails with "checkpoint row ... disappeared" on SQLite, or skips the
// cycle on Postgres (an absent row is indistinguishable from one locked by
// another replica). Reset() remains the supported way to move or recreate a
// checkpoint, and a fresh store — e.g. after a process restart — re-ensures
// the row on first Acquire.
func (g *GormCheckpointStore) ensureOnce(ctx context.Context, subscriber string) error {
	if _, ok := g.ensured.Load(subscriber); ok {
		return nil
	}
	sharedCtx := context.WithoutCancel(ctx)
	ch := g.ensuring.DoChan(subscriber, func() (any, error) {
		// Re-check inside the flight: a prior flight for this subscriber may
		// have already ensured the row while this call was queued.
		if _, ok := g.ensured.Load(subscriber); ok {
			return nil, nil
		}
		if err := g.ensure(sharedCtx, subscriber, 0); err != nil {
			return nil, err
		}
		g.ensured.Store(subscriber, struct{}{})
		return nil, nil
	})
	select {
	case res := <-ch:
		return res.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ensure creates the checkpoint row at the given position if it doesn't exist.
func (g *GormCheckpointStore) ensure(ctx context.Context, subscriber string, position int64) error {
	err := g.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "subscriber"}},
		DoNothing: true,
	}).Create(&GormCheckpointModel{Subscriber: subscriber, Position: position, UpdatedAt: time.Now()}).Error
	if err != nil {
		return fmt.Errorf("failed to ensure checkpoint row: %w", err)
	}
	return nil
}

type gormBatch struct {
	tx         *gorm.DB
	subscriber string
	position   int64
	done       bool
}

func (b *gormBatch) Position() int64 { return b.position }

// HandlerContext attaches the batch transaction so handlers can join it via
// TxFromContext.
func (b *gormBatch) HandlerContext(ctx context.Context) context.Context {
	return ContextWithTx(ctx, b.tx)
}

// Commit advances the checkpoint and commits the batch transaction, making
// the checkpoint advance and any handler writes through the transaction
// atomic.
func (b *gormBatch) Commit(ctx context.Context, position int64) error {
	if b.done {
		return fmt.Errorf("batch for subscriber %q already finished", b.subscriber)
	}
	b.done = true

	// The position guard makes the advance conditional on the checkpoint not
	// having moved since acquisition. On Postgres the row lock makes that a
	// given; on SQLite (no row lock) it detects a concurrent Reset, in which
	// case the whole batch aborts rather than silently clobbering the reset.
	res := b.tx.Model(&GormCheckpointModel{}).
		Where("subscriber = ? AND position = ?", b.subscriber, b.position).
		Updates(map[string]any{"position": position, "updated_at": time.Now()})
	if res.Error != nil {
		_ = b.tx.Rollback()
		return fmt.Errorf("failed to advance checkpoint: %w", res.Error)
	}
	if res.RowsAffected != 1 {
		_ = b.tx.Rollback()
		return fmt.Errorf("checkpoint for subscriber %q moved during the batch (concurrent reset?); batch abandoned", b.subscriber)
	}
	if err := b.tx.Commit().Error; err != nil {
		return fmt.Errorf("failed to commit batch: %w", err)
	}
	return nil
}

// Rollback abandons the batch; the checkpoint stays where it was.
func (b *gormBatch) Rollback() error {
	if b.done {
		return nil
	}
	b.done = true
	return b.tx.Rollback().Error
}

// Savepoint marks a rollback point inside the batch transaction.
func (b *gormBatch) Savepoint(ctx context.Context, name string) error {
	return b.tx.SavePoint(name).Error
}

// RollbackToSavepoint discards writes made through the batch transaction
// after the named savepoint.
func (b *gormBatch) RollbackToSavepoint(ctx context.Context, name string) error {
	return b.tx.RollbackTo(name).Error
}

type txContextKey struct{}

// ContextWithTx returns a copy of ctx that carries tx, so that writes made
// under the returned context join tx instead of opening transactions of their
// own. It is the same attachment a GormCheckpointStore batch makes for its
// handlers, offered to any caller that opens its own transaction: one that
// writes many aggregates in one burst can attach a single transaction, make
// every append under the returned context, and commit or roll back the whole
// group once.
//
// The writers that honour an attached transaction are the ones that read it
// with TxFromContext. infrastructure.GormEventStore.Append joins tx only when
// tx is a transaction (the handle Begin returned) begun on the same connection
// pool as the store's *gorm.DB; each joined append runs behind a savepoint of
// its own, so a failed append — a version conflict, say — rolls back only
// itself and leaves tx usable. Append refuses, with an error, a handle on its
// pool that is not a transaction. It does not join a transaction on another
// pool — another database, or a session opened with PrepareStmt, which GORM
// gives a pool wrapper of its own — and then commits each append on its own
// and logs that once per store, at warn level, through the GORM logger of the
// store's *gorm.DB. GormParkingLot.Park writes through tx when tx is on its
// own pool and ignores it, without logging, otherwise. Stores that are not
// GORM-backed ignore the attachment.
//
// The caller owns tx: it begins it, and it alone commits or rolls it back.
// Until then nothing written through it is visible to other connections, and
// the store's reads (GetEvents, GetCurrentVersion, GetEventByID, and so any
// repository load built on them) do not join it either: they do not see the
// group's own writes. Keep each aggregate in memory across the group instead
// of reloading it.
//
// Use the returned context from one goroutine at a time. Every joined append
// opens and releases a savepoint on tx, and two appends running at once
// interleave them: one append's rollback to its savepoint can undo the
// other's insert, and one append's release can commit the other's insert into
// tx while the other still returns an error. That includes dispatch handlers:
// an EventDispatcher runs an event's handlers in parallel, so no more than one
// handler of an event may write through TxFromContext.
//
// The returned context outlives tx. Once the caller commits or rolls back, a
// write under the context fails; context.WithoutCancel and the dispatch
// contexts derived from it keep the value, so do not reuse the context, or
// one derived from it, after tx ends.
//
// SimpleUnitOfWork.Commit dispatches its events once its appends return, which
// under an attached transaction is before the caller commits, and it clears
// each tracked aggregate's uncommitted events. If the caller later rolls tx
// back, the handlers have already run and their effects outside tx stand, and
// every aggregate the unit of work committed is ahead of the store: reload it
// before a retry. A caller that may roll back can build its units of work with
// a nil dispatcher for the group and dispatch the events once, after its own
// commit.
//
// A nil tx detaches: TxFromContext on the returned context returns nil, even
// when ctx carried a transaction, and the writers behave as they do with none
// attached.
func ContextWithTx(ctx context.Context, tx *gorm.DB) context.Context {
	return context.WithValue(ctx, txContextKey{}, tx)
}

// TxFromContext returns the transaction attached to ctx — by ContextWithTx, or
// by a GormCheckpointStore batch for its handlers — or nil when none is
// attached. Handlers that write projections to the same database should write
// through this transaction: those writes then commit atomically with the
// checkpoint advance (exactly-once), instead of relying on at-least-once
// redelivery.
func TxFromContext(ctx context.Context) *gorm.DB {
	tx, _ := ctx.Value(txContextKey{}).(*gorm.DB)
	return tx
}
