package subscriptions_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/akeemphilbert/pericarp/pkg/ddd"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/infrastructure"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
)

// TestContextWithTx_RoundTrip pins the attach/read pair: TxFromContext returns
// exactly the transaction ContextWithTx attached, and nil when none is
// attached, so a context with no transaction keeps its old meaning.
func TestContextWithTx_RoundTrip(t *testing.T) {
	t.Parallel()

	db, _, _ := newGormFixture(t)
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatalf("failed to begin transaction: %v", tx.Error)
	}
	t.Cleanup(func() {
		// The transaction was only attached, never written through; rolling
		// it back releases its connection and has nothing to report.
		_ = tx.Rollback()
	})

	tests := []struct {
		name string
		ctx  context.Context
		want *gorm.DB
	}{
		{name: "no transaction attached", ctx: context.Background(), want: nil},
		{name: "transaction attached", ctx: subscriptions.ContextWithTx(context.Background(), tx), want: tx},
		{name: "nil transaction attached", ctx: subscriptions.ContextWithTx(context.Background(), nil), want: nil},
		{
			name: "nil transaction attached over a transaction",
			ctx:  subscriptions.ContextWithTx(subscriptions.ContextWithTx(context.Background(), tx), nil),
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := subscriptions.TxFromContext(tt.ctx); got != tt.want {
				t.Fatalf("TxFromContext() = %p, want %p", got, tt.want)
			}
		})
	}
}

// txGroupEntity is an aggregate for the unit-of-work cases below.
type txGroupEntity struct {
	*ddd.BaseEntity
}

// TestContextWithTx_GroupsWritesInOneTransaction is the contract a caller that
// writes many aggregates in one burst relies on: every append made under a
// context carrying an attached transaction — direct appends, or the appends of
// several unit-of-work commits — joins that transaction, stays invisible until
// the caller commits it, and then commits or rolls back as one group.
func TestContextWithTx_GroupsWritesInOneTransaction(t *testing.T) {
	t.Parallel()

	writers := []struct {
		name  string
		write func(ctx context.Context, store domain.EventStore) error
	}{
		{
			name: "two direct appends",
			write: func(ctx context.Context, store domain.EventStore) error {
				if err := store.Append(ctx, "agg-1", 0, createTestEvent("agg-1", "ev-1", "test.created", 1)); err != nil {
					return err
				}
				return store.Append(ctx, "agg-2", 0, createTestEvent("agg-2", "ev-2", "test.created", 1))
			},
		},
		{
			name: "two unit-of-work commits",
			write: func(ctx context.Context, store domain.EventStore) error {
				for _, id := range []string{"agg-1", "agg-2"} {
					entity := &txGroupEntity{BaseEntity: ddd.NewBaseEntity(id)}
					if err := entity.RecordEvent(map[string]any{"id": id}, "test.created"); err != nil {
						return err
					}
					uow := application.NewSimpleUnitOfWork(store, nil)
					if err := uow.Track(entity); err != nil {
						return err
					}
					if err := uow.Commit(ctx); err != nil {
						return err
					}
				}
				return nil
			},
		},
	}
	endings := []struct {
		name        string
		finish      func(tx *gorm.DB) error
		wantVisible bool
	}{
		{name: "commit", finish: func(tx *gorm.DB) error { return tx.Commit().Error }, wantVisible: true},
		{name: "rollback", finish: func(tx *gorm.DB) error { return tx.Rollback().Error }, wantVisible: false},
	}

	for _, w := range writers {
		for _, e := range endings {
			t.Run(w.name+" then "+e.name, func(t *testing.T) {
				t.Parallel()

				db, store, _ := newGormFixture(t)
				ctx := context.Background()

				tx := db.WithContext(ctx).Begin()
				if tx.Error != nil {
					t.Fatalf("failed to begin transaction: %v", tx.Error)
				}
				if err := w.write(subscriptions.ContextWithTx(ctx, tx), store); err != nil {
					_ = tx.Rollback() // the write already failed; that error is the one to report
					t.Fatalf("writes under the attached transaction failed: %v", err)
				}

				// Joined, not committed on their own: a fresh connection sees
				// neither aggregate while the caller's transaction is open.
				for _, id := range []string{"agg-1", "agg-2"} {
					if events, err := store.GetEvents(ctx, id); err != nil || len(events) != 0 {
						_ = tx.Rollback() // the assertion already failed; that is the one to report
						t.Fatalf("expected %s invisible before the caller ends the transaction, got %d events (err %v)", id, len(events), err)
					}
				}

				if err := e.finish(tx); err != nil {
					t.Fatalf("failed to %s the attached transaction: %v", e.name, err)
				}

				for _, id := range []string{"agg-1", "agg-2"} {
					events, err := store.GetEvents(ctx, id)
					if err != nil {
						t.Fatalf("failed to read %s: %v", id, err)
					}
					if got := len(events) == 1; got != e.wantVisible {
						t.Fatalf("%s after %s: got %d events, want visible=%v", id, e.name, len(events), e.wantVisible)
					}
				}
			})
		}
	}
}

// warnRecorder is a GORM logger that keeps every warn-level message, so a test
// can assert what the store logged through the *gorm.DB it was built on.
type warnRecorder struct {
	mu    sync.Mutex
	warns []string
}

func (r *warnRecorder) LogMode(logger.LogLevel) logger.Interface { return r }
func (r *warnRecorder) Info(context.Context, string, ...any)     {}
func (r *warnRecorder) Error(context.Context, string, ...any)    {}
func (r *warnRecorder) Trace(context.Context, time.Time, func() (string, int64), error) {
}

func (r *warnRecorder) Warn(_ context.Context, msg string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warns = append(r.warns, fmt.Sprintf(msg, args...))
}

func (r *warnRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.warns...)
}

// newRecordedStore opens a fresh SQLite database whose GORM logger is a
// warnRecorder, and builds a GormEventStore on it.
func newRecordedStore(t *testing.T) (*gorm.DB, domain.EventStore, *warnRecorder) {
	t.Helper()
	rec := &warnRecorder{}
	dsn := filepath.Join(t.TempDir(), "recorded.db") + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: rec})
	if err != nil {
		t.Fatalf("failed to open sqlite: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			// Test teardown: the database lives in t.TempDir and is
			// discarded, so a close error has nothing left to protect.
			_ = sqlDB.Close()
		}
	})
	store, err := infrastructure.NewGormEventStore(db)
	if err != nil {
		t.Fatalf("failed to create event store: %v", err)
	}
	return db, store, rec
}

// TestContextWithTx_NotJoinedTransactionIsLoggedOnce pins what happens to an
// attached transaction the store does not join, because it belongs to another
// connection pool: the append commits on its own, exactly as it would with no
// transaction attached, and the store says so once, at warn level, through the
// GORM logger of its own *gorm.DB. Two such pools are covered: a transaction on
// another database, and one from a PrepareStmt session on the store's own
// database (GORM gives that session a pool wrapper of its own).
func TestContextWithTx_NotJoinedTransactionIsLoggedOnce(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		begin func(t *testing.T, own *gorm.DB) *gorm.DB
	}{
		{
			name: "transaction on another database",
			begin: func(t *testing.T, _ *gorm.DB) *gorm.DB {
				foreign, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "foreign.db")), &gorm.Config{
					Logger: logger.Default.LogMode(logger.Silent),
				})
				if err != nil {
					t.Fatalf("failed to open the foreign database: %v", err)
				}
				t.Cleanup(func() {
					if sqlDB, err := foreign.DB(); err == nil {
						// Test teardown, after the transaction's own rollback
						// cleanup (cleanups run last-in first-out): nothing is
						// left to protect, and closing lets TempDir be removed.
						_ = sqlDB.Close()
					}
				})
				return foreign.Begin()
			},
		},
		{
			name: "transaction from a PrepareStmt session on the store's database",
			begin: func(_ *testing.T, own *gorm.DB) *gorm.DB {
				return own.Session(&gorm.Session{PrepareStmt: true}).Begin()
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db, store, rec := newRecordedStore(t)
			ctx := context.Background()

			tx := tt.begin(t, db)
			if tx.Error != nil {
				t.Fatalf("failed to begin the transaction: %v", tx.Error)
			}
			t.Cleanup(func() {
				// Nothing was written through the transaction; the rollback
				// only releases its connection.
				_ = tx.Rollback()
			})
			txCtx := subscriptions.ContextWithTx(ctx, tx)

			for _, id := range []string{"agg-a", "agg-b"} {
				if err := store.Append(txCtx, id, 0, createTestEvent(id, "ev-"+id, "test.created", 1)); err != nil {
					t.Fatalf("append %s under a transaction that is not joined failed: %v", id, err)
				}
				// Committed by the store's own transaction, with the attached
				// one still open.
				if _, err := store.GetEventByID(ctx, "ev-"+id); err != nil {
					if errors.Is(err, domain.ErrEventNotFound) {
						t.Fatalf("expected ev-%s committed on its own; it was joined to the attached transaction", id)
					}
					t.Fatalf("failed to read ev-%s: %v", id, err)
				}
			}

			warns := rec.snapshot()
			if len(warns) != 1 {
				t.Fatalf("expected exactly one warning for two appends, got %d: %q", len(warns), warns)
			}
			if !strings.Contains(warns[0], "did not join the transaction") ||
				!strings.Contains(warns[0], "different connection pool") {
				t.Fatalf("warning does not name the pool mismatch: %q", warns[0])
			}
		})
	}
}

// TestContextWithTx_JoinedTransactionIsNotLogged pins the other side of the
// warning: a transaction the store does join produces none.
func TestContextWithTx_JoinedTransactionIsNotLogged(t *testing.T) {
	t.Parallel()

	db, store, rec := newRecordedStore(t)
	ctx := context.Background()
	tx := db.WithContext(ctx).Begin()
	if tx.Error != nil {
		t.Fatalf("failed to begin transaction: %v", tx.Error)
	}
	if err := store.Append(subscriptions.ContextWithTx(ctx, tx), "agg-1", 0,
		createTestEvent("agg-1", "ev-1", "test.created", 1)); err != nil {
		_ = tx.Rollback() // the append already failed; that error is the one to report
		t.Fatalf("append under the attached transaction failed: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("failed to commit: %v", err)
	}
	if warns := rec.snapshot(); len(warns) != 0 {
		t.Fatalf("expected no warning for a joined transaction, got %q", warns)
	}
}

// TestContextWithTx_DatabaseHandleIsRefused establishes what attaching the
// store's own *gorm.DB — the database, not a transaction begun on it — does.
// Before the join required a transaction, the handle passed the pool check
// and Append ran SAVEPOINT, the insert and RELEASE through it; on SQLite that
// failed with "cannot start a transaction within a transaction" and wrote
// nothing. Append now refuses the handle before any statement runs, with an
// error that names the mistake, and the database stays usable.
func TestContextWithTx_DatabaseHandleIsRefused(t *testing.T) {
	t.Parallel()

	for _, expectedVersion := range []int{0, -1} {
		t.Run(fmt.Sprintf("expected version %d", expectedVersion), func(t *testing.T) {
			t.Parallel()

			db, store, rec := newRecordedStore(t)
			ctx := context.Background()

			err := store.Append(subscriptions.ContextWithTx(ctx, db), "agg-1", expectedVersion,
				createTestEvent("agg-1", "ev-1", "test.created", 1))
			if err == nil || !strings.Contains(err.Error(), "is not a transaction") {
				t.Fatalf("expected the database handle refused as not a transaction, got %v", err)
			}
			if events, err := store.GetEvents(ctx, "agg-1"); err != nil || len(events) != 0 {
				t.Fatalf("expected nothing written, got %d events (err %v)", len(events), err)
			}
			if warns := rec.snapshot(); len(warns) != 0 {
				t.Fatalf("a refused handle is an error, not a warning; got %q", warns)
			}

			// The refusal left nothing behind: a plain append still works.
			if err := store.Append(ctx, "agg-2", 0, createTestEvent("agg-2", "ev-2", "test.created", 1)); err != nil {
				t.Fatalf("a plain append after the refusal failed: %v", err)
			}
		})
	}
}

// TestContextWithTx_UnitOfWorkDispatchesBeforeTheCallerEnds pins, with a real
// dispatcher, the order a caller of ContextWithTx must plan for:
// SimpleUnitOfWork.Commit runs the event's handlers once its append returns,
// while the caller's transaction is still open, so a handler reading on
// another connection does not yet see the event. When the caller then rolls
// back, the store holds no event, while the aggregate already reports no
// uncommitted events and its advanced sequence number.
func TestContextWithTx_UnitOfWorkDispatchesBeforeTheCallerEnds(t *testing.T) {
	t.Parallel()

	db, store, _ := newGormFixture(t)
	ctx := context.Background()

	type observation struct {
		ran           bool
		visibleOnRead int
		readErr       error
	}
	var (
		mu  sync.Mutex
		obs observation
	)
	dispatcher := domain.NewEventDispatcher()
	if err := dispatcher.SubscribeWildcard(func(context.Context, domain.EventEnvelope[any]) error {
		// Read on another connection (no transaction on this context).
		events, err := store.GetEvents(ctx, "agg-1")
		mu.Lock()
		defer mu.Unlock()
		obs = observation{ran: true, visibleOnRead: len(events), readErr: err}
		return nil
	}); err != nil {
		t.Fatalf("failed to subscribe: %v", err)
	}

	tx := db.WithContext(ctx).Begin()
	if tx.Error != nil {
		t.Fatalf("failed to begin transaction: %v", tx.Error)
	}

	entity := &txGroupEntity{BaseEntity: ddd.NewBaseEntity("agg-1")}
	if err := entity.RecordEvent(map[string]any{"id": "agg-1"}, "test.created"); err != nil {
		_ = tx.Rollback() // the setup already failed; that error is the one to report
		t.Fatalf("failed to record event: %v", err)
	}
	uow := application.NewSimpleUnitOfWork(store, dispatcher)
	if err := uow.Track(entity); err != nil {
		_ = tx.Rollback() // the setup already failed; that error is the one to report
		t.Fatalf("failed to track: %v", err)
	}
	if err := uow.Commit(subscriptions.ContextWithTx(ctx, tx)); err != nil {
		_ = tx.Rollback() // the commit already failed; that error is the one to report
		t.Fatalf("commit under the attached transaction failed: %v", err)
	}

	mu.Lock()
	got := obs
	mu.Unlock()
	if !got.ran {
		_ = tx.Rollback() // the assertion already failed; that is the one to report
		t.Fatal("expected the handler to run inside uow.Commit, before the caller ends the transaction")
	}
	if got.readErr != nil || got.visibleOnRead != 0 {
		_ = tx.Rollback() // the assertion already failed; that is the one to report
		t.Fatalf("expected the handler to run before the caller commits (event not yet visible elsewhere), saw %d events (err %v)",
			got.visibleOnRead, got.readErr)
	}

	if err := tx.Rollback().Error; err != nil {
		t.Fatalf("failed to roll back: %v", err)
	}

	events, err := store.GetEvents(ctx, "agg-1")
	if err != nil {
		t.Fatalf("failed to read agg-1: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("expected no stored events after the caller's rollback, got %d", len(events))
	}
	if n := len(entity.GetUncommittedEvents()); n != 0 {
		t.Fatalf("expected the aggregate to report no uncommitted events after Commit, got %d", n)
	}
	if seq := entity.GetSequenceNo(); seq != 1 {
		t.Fatalf("expected the aggregate's sequence number to stay at 1 after the rollback, got %d", seq)
	}
}

// TestContextWithTx_ContextIsSpentWhenTheTransactionEnds pins that the
// returned context outlives its transaction and is no use after it: once the
// caller commits or rolls back, an append under that context fails instead of
// committing on its own, and writes nothing.
func TestContextWithTx_ContextIsSpentWhenTheTransactionEnds(t *testing.T) {
	t.Parallel()

	endings := []struct {
		name   string
		finish func(tx *gorm.DB) error
	}{
		{name: "after commit", finish: func(tx *gorm.DB) error { return tx.Commit().Error }},
		{name: "after rollback", finish: func(tx *gorm.DB) error { return tx.Rollback().Error }},
	}
	for _, e := range endings {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()

			db, store, _ := newGormFixture(t)
			ctx := context.Background()
			tx := db.WithContext(ctx).Begin()
			if tx.Error != nil {
				t.Fatalf("failed to begin transaction: %v", tx.Error)
			}
			txCtx := subscriptions.ContextWithTx(ctx, tx)
			if err := e.finish(tx); err != nil {
				t.Fatalf("failed to end the transaction: %v", err)
			}

			if err := store.Append(context.WithoutCancel(txCtx), "agg-1", 0,
				createTestEvent("agg-1", "ev-1", "test.created", 1)); err == nil {
				t.Fatal("expected an append under a spent context to fail")
			}
			if events, err := store.GetEvents(ctx, "agg-1"); err != nil || len(events) != 0 {
				t.Fatalf("expected nothing written, got %d events (err %v)", len(events), err)
			}
		})
	}
}
