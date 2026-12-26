package db

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestProblemListsAndStatsUseCurrentVisibleData(t *testing.T) {
	tx, q, f := queryFixture(t)
	ctx := t.Context()
	names := []string{f.token + "C++", f.token + "C#"}
	if err := q.EnsureProblemTags(ctx, names); err != nil {
		t.Fatal(err)
	}
	if err := q.EnsureProblemTags(ctx, []string{f.token + "c++"}); err != nil {
		t.Fatal(err)
	}
	if err := q.LinkProblemTags(ctx, LinkProblemTagsParams{ProblemID: f.publicProblemID, Names: names}); err != nil {
		t.Fatal(err)
	}
	tags, err := q.ListProblemTagsByProblemIDs(ctx, []int64{f.publicProblemID})
	if err != nil || len(tags) != 2 || tags[0].ID == tags[1].ID {
		t.Fatalf("tags=%v, err=%v", tags, err)
	}
	arg := ListProblemsByCursorParams{TagID: pgtype.Int8{Int64: tags[0].ID, Valid: true}, Difficulty: pgtype.Int2{Int16: 1, Valid: true}, BeforeCreatedAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}, BeforeID: 1<<63 - 1, Limit: 5}
	rows, err := q.ListProblemsByCursor(ctx, arg)
	if err != nil || len(rows) != 1 || rows[0].ID != f.publicProblemID {
		t.Fatalf("filtered page=%v,err=%v", rows, err)
	}
	stats, err := q.GetProblemStats(ctx, f.publicProblemID)
	if err != nil || stats.TotalSubmissions != 2 || stats.AcceptedSubmissions != 2 {
		t.Fatalf("stats with pending rejudge=%v err=%v", stats, err)
	}
	counts, err := q.ListProblemSubmissionCounts(ctx, []int64{f.publicProblemID})
	if err != nil || len(counts) != 1 || counts[0].AcceptedCount != 2 {
		t.Fatalf("page stats=%v err=%v", counts, err)
	}
	if _, err := tx.Exec(ctx, "UPDATE problems SET deleted_at=now() WHERE id=$1", f.publicProblemID); err != nil {
		t.Fatal(err)
	}
	if rows, err := q.ListProblemsByCursor(ctx, arg); err != nil || len(rows) != 0 {
		t.Fatalf("deleted problem visible: %v %v", rows, err)
	}
	arg.IncludeAll = true
	if rows, err := q.ListProblemsByCursor(ctx, arg); err != nil || len(rows) != 1 || !rows[0].DeletedAt.Valid {
		t.Fatalf("deleted problem inaccessible to manager: %v %v", rows, err)
	}
}
