package infrastructure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"gorm.io/gorm"
)

var (
	_ domain.EventStore            = (*GormEventStore)(nil)
	_ domain.CompactableEventStore = (*GormEventStore)(nil)
)

// GormEventStore is a GORM-based implementation of EventStore.
type GormEventStore struct {
	repo *GormEventRepository
	db   *gorm.DB
	// savepointSeq names the savepoint each ambient-batch append brackets
	// itself with; monotonic so nested appends within one batch never collide.
	savepointSeq atomic.Uint64
	// warnedNotJoined records that Append has already logged, through the
	// db's GORM logger, an attached transaction it did not join (see
	// warnNotJoined), so the warning is written once per store.
	warnedNotJoined atomic.Bool
}

// errAttachedNotTransaction is returned by Append when the context carries a
// *gorm.DB on the store's own connection pool that is not a transaction (the
// database handle itself, say, instead of the handle Begin returned). It is a
// programming error, not a runtime condition a caller branches on, so it has
// no exported sentinel.
var errAttachedNotTransaction = errors.New(
	"pericarp: the *gorm.DB attached to the context (subscriptions.TxFromContext) is not a transaction; " +
		"attach the handle Begin returned, not the database itself")

// NewGormEventStore creates a new GORM-based event store and auto-migrates the
// events table, including the global position column used by ReadAfter (and,
// on Postgres, the xact_id commit-visibility guard).
func NewGormEventStore(db *gorm.DB) (*GormEventStore, error) {
	if err := db.AutoMigrate(&GormEventModel{}); err != nil {
		return nil, fmt.Errorf("failed to auto-migrate events table: %w", err)
	}
	if err := db.AutoMigrate(&GormCompactionModel{}); err != nil {
		return nil, fmt.Errorf("failed to auto-migrate compactions table: %w", err)
	}
	if err := migrateEventPositions(db); err != nil {
		return nil, fmt.Errorf("failed to migrate event positions: %w", err)
	}
	return &GormEventStore{
		repo: NewGormEventRepository(db),
		db:   db,
	}, nil
}

// Append appends events to the store for the given aggregate.
// If expectedVersion is not -1, optimistic concurrency control is enforced within a transaction.
// When the caller's context carries a transaction (subscriptions.TxFromContext)
// — a handler appending events from inside its own subscription batch, or a
// caller that attached its own with subscriptions.ContextWithTx to group many
// appends — the append joins that transaction, bracketed by a savepoint,
// instead of opening its own, and commits atomically with it. It joins only a
// transaction begun on the store's own connection pool. A *gorm.DB on that
// pool that is not a transaction is refused with an error. A transaction on
// another pool is not joined: the append commits on its own, and the first
// such append is logged at warn level through the GORM logger of the store's
// *gorm.DB, once per store.
func (s *GormEventStore) Append(ctx context.Context, aggregateID string, expectedVersion int, events ...domain.EventEnvelope[any]) error {
	if len(events) == 0 {
		return nil
	}

	for _, event := range events {
		if event.AggregateID != aggregateID {
			return fmt.Errorf("%w: aggregate ID mismatch", domain.ErrInvalidEvent)
		}
		if event.ID == "" {
			return fmt.Errorf("%w: event ID is required", domain.ErrInvalidEvent)
		}
	}

	models := make([]GormEventModel, len(events))
	for i, event := range events {
		m, err := envelopeToModel(event)
		if err != nil {
			return fmt.Errorf("%w: %v", domain.ErrInvalidEvent, err)
		}
		models[i] = m
	}

	// Join an ambient subscription batch transaction when present — but only
	// one that belongs to this store's own connection pool. A batch tx cloned
	// off a different *gorm.DB carries a foreign connection; joining it would
	// write events into whatever database that connection points at. Pool
	// identity (kept on the cloned tx's Config; the live tx connection lives on
	// Statement.ConnPool) distinguishes "batch on my database" from a foreign
	// one, matching the guard in subscriptions/gorm_parking.go. tx.WithContext
	// rebinds the append to ctx so statement deadlines and cancellation apply.
	//
	// Opening a second write transaction from the same goroutine while our own
	// batch already holds the database write lock (SQLite BEGIN IMMEDIATE) is an
	// unresolvable self-wait that burns the whole busy_timeout before failing;
	// joining the batch avoids it.
	//
	// The handle must also really be a transaction: its live connection
	// (Statement.ConnPool) commits and rolls back. The database handle itself
	// passes the pool check too, but its statements run on whichever pooled
	// connection is free, so the savepoint, the insert and the release would
	// not be bracketed together; that is refused with an error rather than
	// half-joined. A transaction on another pool is not joined, and the first
	// one this store sees is logged (warnNotJoined) rather than ignored
	// silently, because a subscriber whose checkpoints live in another
	// database relies on its appends committing on their own.
	if tx := subscriptions.TxFromContext(ctx); tx != nil {
		if tx.ConnPool == s.db.ConnPool {
			if !isTransaction(tx) {
				return errAttachedNotTransaction
			}
			return s.appendInTx(tx.WithContext(ctx), aggregateID, expectedVersion, models)
		}
		s.warnNotJoined(ctx)
	}

	if expectedVersion == -1 {
		return s.repo.SaveEvents(ctx, models)
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return s.appendCheckingVersion(tx, aggregateID, expectedVersion, models)
	})
}

// isTransaction reports whether tx is a transaction handle — one whose live
// connection commits and rolls back — rather than a database handle.
func isTransaction(tx *gorm.DB) bool {
	if tx.Statement == nil {
		return false
	}
	_, ok := tx.Statement.ConnPool.(gorm.TxCommitter)
	return ok
}

// warnNotJoined logs, once per store, that Append found a transaction on the
// context but did not join it because it belongs to another connection pool —
// another database, or a session opened with PrepareStmt, which wraps the pool
// — so each append commits on its own. The log goes through the GORM logger of
// the *gorm.DB the store was built on, at warn level.
func (s *GormEventStore) warnNotJoined(ctx context.Context) {
	if s.db.Logger == nil || !s.warnedNotJoined.CompareAndSwap(false, true) {
		return
	}
	s.db.Logger.Warn(ctx,
		"pericarp: GormEventStore.Append did not join the transaction attached to the context "+
			"(subscriptions.TxFromContext): it was begun on a different connection pool than the store's *gorm.DB "+
			"(another database, or a session with PrepareStmt), so each append commits on its own. "+
			"Logged once per store.")
}

// appendCheckingVersion enforces optimistic concurrency (expectedVersion != -1)
// and inserts the events, all within tx. Shared by the standalone-transaction
// path and the ambient batch path so both check-then-insert identically.
func (s *GormEventStore) appendCheckingVersion(tx *gorm.DB, aggregateID string, expectedVersion int, models []GormEventModel) error {
	var maxSeq *int
	if err := tx.Model(&GormEventModel{}).
		Where("aggregate_id = ?", aggregateID).
		Select("MAX(sequence_no)").
		Scan(&maxSeq).Error; err != nil {
		return fmt.Errorf("failed to check current version: %w", err)
	}

	currentVersion := 0
	if maxSeq != nil {
		currentVersion = *maxSeq
	}

	if currentVersion != expectedVersion {
		return fmt.Errorf("%w: expected version %d, got %d",
			domain.ErrConcurrencyConflict, expectedVersion, currentVersion)
	}

	return s.repo.insertEventsTx(tx, models)
}

// appendInTx runs an append inside an ambient transaction (a subscription batch
// transaction joined via subscriptions.TxFromContext). The append is bracketed
// by a uniquely named savepoint: a batch may contain multiple appends, and a
// failed one — a version conflict or an insert error — rolls back only to its
// savepoint so it does not poison the surrounding batch, which stays usable for
// further appends and its eventual commit. On success the events commit
// atomically with the batch.
//
// The savepoint is released on both paths (ROLLBACK TO keeps its savepoint
// alive) so a long-running batch performing many appends keeps a bounded
// savepoint stack instead of accumulating one entry per append.
func (s *GormEventStore) appendInTx(tx *gorm.DB, aggregateID string, expectedVersion int, models []GormEventModel) error {
	name := fmt.Sprintf("pericarp_append_sp_%d", s.savepointSeq.Add(1))
	if err := tx.SavePoint(name).Error; err != nil {
		return fmt.Errorf("failed to open append savepoint: %w", err)
	}

	var err error
	if expectedVersion == -1 {
		err = s.repo.insertEventsTx(tx, models)
	} else {
		err = s.appendCheckingVersion(tx, aggregateID, expectedVersion, models)
	}
	if err != nil {
		if rbErr := tx.RollbackTo(name).Error; rbErr != nil {
			return fmt.Errorf("%w (rollback to savepoint %s failed: %v)", err, name, rbErr)
		}
		if relErr := releaseSavepoint(tx, name); relErr != nil {
			return fmt.Errorf("%w (release of savepoint %s failed: %v)", err, name, relErr)
		}
		return err
	}
	if err := releaseSavepoint(tx, name); err != nil {
		return fmt.Errorf("failed to release append savepoint %s: %w", name, err)
	}
	return nil
}

// releaseSavepoint discards a savepoint without rolling back to it. GORM's
// savepoint interface only exposes SavePoint and RollbackTo, so the release is
// issued directly; RELEASE SAVEPOINT is supported by both engines this store
// runs on (SQLite and Postgres). The name is internally generated
// ("pericarp_append_sp_<n>"), never caller input.
func releaseSavepoint(tx *gorm.DB, name string) error {
	return tx.Exec("RELEASE SAVEPOINT " + name).Error
}

// ReadAfter returns committed events with Position > afterPosition across all
// aggregates, ordered by Position ascending, up to limit (limit <= 0 means no
// limit). On Postgres, rows whose inserting transaction may still be in
// flight are withheld so the feed never skips an event that commits later
// with a smaller position.
func (s *GormEventStore) ReadAfter(ctx context.Context, afterPosition int64, limit int) ([]domain.EventEnvelope[any], error) {
	models, err := s.repo.GetEventsAfterPosition(ctx, afterPosition, limit)
	if err != nil {
		return nil, err
	}
	return modelsToEnvelopes(models), nil
}

// GetEvents retrieves all events for the given aggregate ID.
func (s *GormEventStore) GetEvents(ctx context.Context, aggregateID string) ([]domain.EventEnvelope[any], error) {
	models, err := s.repo.GetEventsByAggregateID(ctx, aggregateID)
	if err != nil {
		return nil, err
	}
	return modelsToEnvelopes(models), nil
}

// GetEventsFromVersion retrieves events starting from the specified version.
func (s *GormEventStore) GetEventsFromVersion(ctx context.Context, aggregateID string, fromVersion int) ([]domain.EventEnvelope[any], error) {
	models, err := s.repo.GetEventsByAggregateIDRange(ctx, aggregateID, fromVersion, -1)
	if err != nil {
		return nil, err
	}
	return modelsToEnvelopes(models), nil
}

// GetEventsRange retrieves events within a version range.
// If fromVersion is -1, it defaults to 1. If toVersion is -1, all events from fromVersion onwards are returned.
func (s *GormEventStore) GetEventsRange(ctx context.Context, aggregateID string, fromVersion, toVersion int) ([]domain.EventEnvelope[any], error) {
	if fromVersion == -1 {
		fromVersion = 1
	}
	models, err := s.repo.GetEventsByAggregateIDRange(ctx, aggregateID, fromVersion, toVersion)
	if err != nil {
		return nil, err
	}
	return modelsToEnvelopes(models), nil
}

// GetEventByID retrieves a specific event by its ID.
func (s *GormEventStore) GetEventByID(ctx context.Context, eventID string) (domain.EventEnvelope[any], error) {
	model, err := s.repo.GetEventByID(ctx, eventID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return domain.EventEnvelope[any]{}, domain.ErrEventNotFound
		}
		return domain.EventEnvelope[any]{}, err
	}
	return modelToEnvelope(*model), nil
}

// GetEventsByTransactionID retrieves all events with the given transaction ID.
func (s *GormEventStore) GetEventsByTransactionID(ctx context.Context, transactionID string) ([]domain.EventEnvelope[any], error) {
	if transactionID == "" {
		return nil, fmt.Errorf("%w: transaction ID must not be empty", domain.ErrInvalidEvent)
	}

	models, err := s.repo.GetEventsByTransactionID(ctx, transactionID)
	if err != nil {
		return nil, err
	}
	return modelsToEnvelopes(models), nil
}

// GetCurrentVersion returns the current version for the aggregate.
func (s *GormEventStore) GetCurrentVersion(ctx context.Context, aggregateID string) (int, error) {
	return s.repo.GetCurrentVersion(ctx, aggregateID)
}

// HeadPosition returns the highest position ReadAfter could currently
// deliver. On Postgres the same commit-visibility guard as ReadAfter applies,
// so lag measured against it reaches zero when a consumer is caught up.
func (s *GormEventStore) HeadPosition(ctx context.Context) (int64, error) {
	return s.repo.GetHeadPosition(ctx)
}

// retireChunkSize caps how many event IDs go into one DELETE ... IN (...).
// Every engine has a bound on placeholders per statement (SQLite's is the
// tightest), so a large batch is deleted as several statements inside the one
// transaction rather than one statement that the driver would reject.
const retireChunkSize = 500

// RetireEvents deletes the given events and records manifest in a single
// transaction, so a batch is never half-retired and never deleted without a
// record of the archive segment holding it. Deleting leaves the positions the
// events held permanently vacant: nothing reassigns them, so the global feed
// keeps gaps and stays monotonic.
//
// The delete is by event ID and is verified against the number of IDs asked
// for: if any event is already gone the whole transaction rolls back, because
// a partial retire would record a manifest whose checksum covers events the
// store no longer matches.
func (s *GormEventStore) RetireEvents(ctx context.Context, eventIDs []string, manifest domain.CompactionManifest) error {
	if len(eventIDs) == 0 {
		return nil
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var deleted int64
		for start := 0; start < len(eventIDs); start += retireChunkSize {
			end := min(start+retireChunkSize, len(eventIDs))
			res := tx.Where("id IN ?", eventIDs[start:end]).Delete(&GormEventModel{})
			if res.Error != nil {
				return fmt.Errorf("failed to delete retired events: %w", res.Error)
			}
			deleted += res.RowsAffected
		}
		if deleted != int64(len(eventIDs)) {
			return fmt.Errorf("%w: asked to retire %d events but %d matched",
				domain.ErrEventNotFound, len(eventIDs), deleted)
		}

		record := GormCompactionModel{
			ID:           manifest.ID,
			FromPosition: manifest.FromPosition,
			ToPosition:   manifest.ToPosition,
			Watermark:    manifest.Watermark,
			EventCount:   manifest.EventCount,
			Checksum:     manifest.Checksum,
			CreatedAt:    manifest.CreatedAt,
		}
		if err := tx.Create(&record).Error; err != nil {
			return fmt.Errorf("failed to record compaction: %w", err)
		}
		return nil
	})
}

// Compactions returns the recorded compaction manifests in ascending
// ToPosition order.
func (s *GormEventStore) Compactions(ctx context.Context) ([]domain.CompactionManifest, error) {
	var records []GormCompactionModel
	if err := s.db.WithContext(ctx).Order("to_position ASC").Find(&records).Error; err != nil {
		return nil, fmt.Errorf("failed to read compactions: %w", err)
	}

	manifests := make([]domain.CompactionManifest, len(records))
	for i, r := range records {
		manifests[i] = domain.CompactionManifest{
			ID:           r.ID,
			FromPosition: r.FromPosition,
			ToPosition:   r.ToPosition,
			Watermark:    r.Watermark,
			EventCount:   r.EventCount,
			Checksum:     r.Checksum,
			CreatedAt:    r.CreatedAt,
		}
	}
	return manifests, nil
}

// Close closes the GORM event store (no-op since GORM connection is managed externally).
func (s *GormEventStore) Close() error {
	return nil
}

func envelopeToModel(env domain.EventEnvelope[any]) (GormEventModel, error) {
	payload, err := toJSONB(env.Payload)
	if err != nil {
		return GormEventModel{}, fmt.Errorf("failed to convert payload: %w", err)
	}

	metadata, err := toJSONB(env.Metadata)
	if err != nil {
		return GormEventModel{}, fmt.Errorf("failed to convert metadata: %w", err)
	}

	return GormEventModel{
		ID:            env.ID,
		AggregateID:   env.AggregateID,
		EventType:     env.EventType,
		SequenceNo:    env.SequenceNo,
		TransactionID: env.TransactionID,
		Position:      env.Position,
		Payload:       payload,
		Metadata:      metadata,
		CreatedAt:     env.Created,
	}, nil
}

func toJSONB(v any) (JSONB, error) {
	switch p := v.(type) {
	case map[string]any:
		return JSONB(p), nil
	case nil:
		return nil, nil
	default:
		data, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal %T: %w", p, err)
		}
		var m JSONB
		if err := json.Unmarshal(data, &m); err != nil {
			return nil, fmt.Errorf("failed to unmarshal %T to map: %w", p, err)
		}
		return m, nil
	}
}

func modelToEnvelope(m GormEventModel) domain.EventEnvelope[any] {
	var payload any
	if m.Payload != nil {
		payload = map[string]any(m.Payload)
	}

	metadata := make(map[string]any)
	if m.Metadata != nil {
		metadata = map[string]any(m.Metadata)
	}

	return domain.EventEnvelope[any]{
		ID:            m.ID,
		AggregateID:   m.AggregateID,
		EventType:     m.EventType,
		Payload:       payload,
		Created:       m.CreatedAt,
		SequenceNo:    m.SequenceNo,
		TransactionID: m.TransactionID,
		Metadata:      metadata,
		Position:      m.Position,
	}
}

func modelsToEnvelopes(models []GormEventModel) []domain.EventEnvelope[any] {
	envelopes := make([]domain.EventEnvelope[any], len(models))
	for i, m := range models {
		envelopes[i] = modelToEnvelope(m)
	}
	return envelopes
}
