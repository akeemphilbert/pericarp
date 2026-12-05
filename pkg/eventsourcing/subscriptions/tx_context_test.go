package subscriptions_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/akeemphilbert/pericarp/pkg/ddd"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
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

// TestContextWithTx_ForeignTransactionIsNotJoined pins the pool guard for
// callers of ContextWithTx: a transaction opened on a different database is
// ignored by the store, whose append then runs and commits on its own exactly
// as it would with no transaction attached.
func TestContextWithTx_ForeignTransactionIsNotJoined(t *testing.T) {
	t.Parallel()

	_, store, _ := newGormFixture(t)
	ctx := context.Background()

	foreign, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "foreign.db")), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("failed to open the foreign database: %v", err)
	}
	foreignTx := foreign.Begin()
	if foreignTx.Error != nil {
		t.Fatalf("failed to begin the foreign transaction: %v", foreignTx.Error)
	}
	t.Cleanup(func() {
		// Nothing was written through the foreign transaction; the rollback
		// only releases its connection.
		_ = foreignTx.Rollback()
	})

	if err := store.Append(subscriptions.ContextWithTx(ctx, foreignTx), "agg-own", 0,
		createTestEvent("agg-own", "ev-own", "test.created", 1)); err != nil {
		t.Fatalf("append under a foreign transaction failed: %v", err)
	}

	// Committed by the store's own transaction, with the foreign one still open.
	if _, err := store.GetEventByID(ctx, "ev-own"); err != nil {
		if errors.Is(err, domain.ErrEventNotFound) {
			t.Fatal("expected ev-own committed on its own; it was joined to the foreign transaction")
		}
		t.Fatalf("failed to read ev-own: %v", err)
	}
}
