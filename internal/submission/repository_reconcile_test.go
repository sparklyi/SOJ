package submission

import (
	"context"
	"errors"
	"strings"
	"testing"

	"SOJ/internal/language"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// reconcileStore records catalog writes that have reached the database.
type reconcileStore struct {
	applied     []string
	failSlug    string
	failDisable bool
	lockTaken   bool
}

// reconcileDBTX writes straight to the store when pending is nil (the pool),
// and buffers writes in pending when it is the transaction's connection.
type reconcileDBTX struct {
	store   *reconcileStore
	pending *[]string
}

func (d reconcileDBTX) Exec(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
	if strings.Contains(query, "pg_advisory_xact_lock") {
		d.store.lockTaken = true
		return pgconn.CommandTag{}, nil
	}
	// The only Exec reconciliation issues is the missing-entry disable.
	if d.store.failDisable {
		return pgconn.CommandTag{}, errors.New("simulated disable failure")
	}
	return pgconn.CommandTag{}, nil
}

func (d reconcileDBTX) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("unexpected Query")
}

func (d reconcileDBTX) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	if d.pending != nil && !d.store.lockTaken {
		return reconcileRow{err: errors.New("catalog reconciliation lock was not acquired")}
	}
	slug := args[1].(string)
	if slug == d.store.failSlug {
		return reconcileRow{err: errors.New("simulated upsert failure")}
	}
	if d.pending != nil {
		*d.pending = append(*d.pending, slug)
	} else {
		d.store.applied = append(d.store.applied, slug)
	}
	return reconcileRow{}
}

type reconcileRow struct{ err error }

func (r reconcileRow) Scan(...any) error { return r.err }

// reconcileTx is a pgx.Tx whose buffered writes reach the store only on Commit.
type reconcileTx struct {
	pgx.Tx
	store   *reconcileStore
	pending []string
	conn    reconcileDBTX
}

func newReconcileTx(store *reconcileStore) *reconcileTx {
	tx := &reconcileTx{store: store}
	tx.conn = reconcileDBTX{store: store, pending: &tx.pending}
	return tx
}

func (tx *reconcileTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return tx.conn.Exec(ctx, sql, args...)
}

func (tx *reconcileTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return tx.conn.QueryRow(ctx, sql, args...)
}

func (tx *reconcileTx) Commit(context.Context) error {
	tx.store.applied = append(tx.store.applied, tx.pending...)
	tx.pending = nil
	return nil
}

func (tx *reconcileTx) Rollback(context.Context) error {
	tx.pending = nil
	return nil
}

type reconcileRunner struct{ tx pgx.Tx }

func (r reconcileRunner) BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error) {
	return r.tx, nil
}

func TestReconcileLanguagesRollsBackEarlierWritesOnFailure(t *testing.T) {
	store := &reconcileStore{failSlug: "broken"}
	repo := NewSQLRepositoryWithTxRunner(db.New(reconcileDBTX{store: store}), reconcileRunner{tx: newReconcileTx(store)})

	err := repo.ReconcileLanguages(t.Context(), []language.Profile{{Slug: "python"}, {Slug: "broken"}})

	if err == nil {
		t.Fatal("ReconcileLanguages error = nil, want upsert failure")
	}
	if len(store.applied) != 0 {
		t.Fatalf("catalog writes committed before failure = %v, want none", store.applied)
	}
}

func TestReconcileLanguagesRollsBackUpsertsWhenDisableFails(t *testing.T) {
	store := &reconcileStore{failDisable: true}
	repo := NewSQLRepositoryWithTxRunner(db.New(reconcileDBTX{store: store}), reconcileRunner{tx: newReconcileTx(store)})

	err := repo.ReconcileLanguages(t.Context(), []language.Profile{{Slug: "python"}})

	if err == nil {
		t.Fatal("ReconcileLanguages error = nil, want disable failure")
	}
	if len(store.applied) != 0 {
		t.Fatalf("catalog writes committed before failure = %v, want none", store.applied)
	}
}
