package submission

import (
	"context"
	"time"
)

type reconciliationStore interface {
	ResetStaleJudgeAttempts(context.Context, time.Time) (int64, error)
}

type Reconciler struct {
	store   reconciliationStore
	now     func() time.Time
	metrics ReconcilerMetrics
}

type ReconcilerMetrics interface {
	RecordReconcilerAction(action, result string, count int)
}

func NewReconciler(store reconciliationStore, now func() time.Time, metrics ...ReconcilerMetrics) *Reconciler {
	if now == nil {
		now = time.Now
	}
	r := &Reconciler{store: store, now: now}
	if len(metrics) > 0 {
		r.metrics = metrics[0]
	}
	return r
}

func (r *Reconciler) ResetStaleTasks(ctx context.Context, maxAge time.Duration) (int, error) {
	count, err := r.store.ResetStaleJudgeAttempts(ctx, r.now().Add(-maxAge))
	if r.metrics != nil {
		if err != nil {
			r.metrics.RecordReconcilerAction("reset_stale_tasks", "error", 1)
		} else {
			r.metrics.RecordReconcilerAction("reset_stale_tasks", "success", int(count))
		}
	}
	return int(count), err
}
