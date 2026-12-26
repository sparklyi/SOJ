package db

import (
	"strings"
	"testing"
)

// Seek pages must avoid offset scans, inactive nullable filters and large or
// confidential payloads. The integration tests exercise the actual row mappers.
func TestListQueriesOnlyFetchPageMetadata(t *testing.T) {
	users, _ := buildListUsersByCursorQuery(ListUsersByCursorParams{})
	problems, _ := buildListProblemsByCursorQuery(ListProblemsByCursorParams{})
	contests, _ := buildListContestsByCursorQuery(ListContestsByCursorParams{})
	submissions, _ := buildListSubmissionsByCursorQuery(ListSubmissionsByCursorParams{})
	for _, tt := range []struct {
		name, query, seek, order string
		exclude                  []string
	}{
		{"accounts", users, "(created_at, id) <", "created_at DESC, id DESC", []string{"password_hash", "ILIKE"}},
		{"problems", problems, "(p.created_at, p.id) <", "p.created_at DESC, p.id DESC", []string{"p.content", "p.samples", "problem_tags", "ILIKE"}},
		{"contests", contests, "(c.start_at, c.id) <", "c.start_at DESC, c.id DESC", []string{"contest_participants", "ILIKE"}},
		{"submissions", submissions, "(s.submitted_at, s.id) <", "s.submitted_at DESC, s.id DESC", []string{"source_code", "test_case_results", "compile_output"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, want := range []string{tt.seek, "ORDER BY " + tt.order, "LIMIT $"} {
				if !strings.Contains(tt.query, want) {
					t.Errorf("missing %q in %s", want, tt.query)
				}
			}
			for _, unwanted := range append(tt.exclude, "OFFSET", "COUNT(", "SELECT *", " IS NULL OR ") {
				if strings.Contains(tt.query, unwanted) {
					t.Errorf("unexpected %q in %s", unwanted, tt.query)
				}
			}
		})
	}
}
