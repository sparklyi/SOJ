package submission

import (
	"context"
	"errors"
	"testing"
	"time"
)

type staleAttempts struct {
	cutoff time.Time
	count  int64
	err    error
}

func (s *staleAttempts) ResetStaleJudgeAttempts(_ context.Context, before time.Time) (int64, error) {
	s.cutoff = before
	return s.count, s.err
}

type reconciliationMetric struct {
	action, result string
	count          int
}

func (m *reconciliationMetric) RecordReconcilerAction(action, result string, count int) {
	*m = reconciliationMetric{action, result, count}
}

func TestReconcilerResetStaleTasks(t *testing.T) {
	now := time.Date(2026, time.January, 1, 1, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		count  int64
		err    error
		metric reconciliationMetric
	}{
		{"empty", 0, nil, reconciliationMetric{"reset_stale_tasks", "success", 0}},
		{"stale", 2, nil, reconciliationMetric{"reset_stale_tasks", "success", 2}},
		{"error", 0, errors.New("failure"), reconciliationMetric{"reset_stale_tasks", "error", 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &staleAttempts{count: tc.count, err: tc.err}
			var metric reconciliationMetric
			r := NewReconciler(store, func() time.Time { return now }, &metric)
			n, err := r.ResetStaleTasks(t.Context(), time.Minute)
			if !errors.Is(err, tc.err) || int64(n) != tc.count || !store.cutoff.Equal(now.Add(-time.Minute)) || metric != tc.metric {
				t.Fatalf("reset = %d, %v; cutoff=%v, metric=%+v", n, err, store.cutoff, metric)
			}
		})
	}
}
