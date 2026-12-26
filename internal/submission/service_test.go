package submission

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/httpapi"
	"SOJ/internal/judge"
)

type submissionPolicyStub struct {
	visibility    SubmissionResultVisibility
	sourceAllowed bool
}

func (p submissionPolicyStub) SubmissionResultVisibility(context.Context, auth.Actor, ContestSubmissionVisibility) (SubmissionResultVisibility, error) {
	return p.visibility, nil
}
func (p submissionPolicyStub) CanReadSubmissionSource(context.Context, auth.Actor, ContestSubmissionVisibility) (bool, error) {
	return p.sourceAllowed, nil
}

type creationRecorder struct {
	userID    int64
	input     CreateSubmissionInput
	err       error
	refreshed int
}

func (s *creationRecorder) CreateSubmissionWithAttempt(_ context.Context, userID int64, in CreateSubmissionInput) (SubmissionRecord, error) {
	s.userID, s.input = userID, in
	return SubmissionRecord{ID: 2, UserID: userID, ProblemID: in.ProblemID, LanguageID: in.LanguageID, Status: StatusQueued}, s.err
}
func (s *creationRecorder) Refresh(context.Context) { s.refreshed++ }

func TestSubmissionAdmissionRejectsInvalidInputAndRefreshesAfterCommit(t *testing.T) {
	recorder := &creationRecorder{}
	creator := NewSubmissionCreator(SubmissionCreatorOptions{Store: recorder, Stats: recorder})
	actor := auth.Actor{UserID: 42}
	ctx := t.Context()
	for _, tc := range []struct {
		source []byte
		code   string
	}{
		{nil, "source_required"},
		{[]byte{0xff}, "invalid_source"},
		{[]byte{'a', 0}, "invalid_source"},
		{make([]byte, maxSubmissionSourceBytes+1), "submission.source_too_large"},
	} {
		_, err := creator.CreateSubmission(ctx, actor, CreateSubmissionInput{ProblemID: 1, LanguageID: 2, Source: tc.source})
		assertSubmissionError(t, err, tc.code)
	}
	input := CreateSubmissionInput{ProblemID: 1, LanguageID: 2, Source: []byte("  source\n")}
	_, err := creator.CreateSubmission(ctx, auth.Actor{}, input)
	assertSubmissionError(t, err, "auth_required")
	if recorder.userID != 0 || recorder.refreshed != 0 {
		t.Fatal("invalid request reached store")
	}
	recorder.err = errors.New("transaction rolled back")
	if _, err = creator.CreateSubmission(ctx, actor, input); !errors.Is(err, recorder.err) || recorder.refreshed != 0 {
		t.Fatal("failed transaction refreshed stats")
	}
	recorder.err = nil
	out, err := creator.CreateSubmission(ctx, actor, input)
	if err != nil || out.Submission.UserID != 42 || recorder.refreshed != 1 || !slices.Equal(recorder.input.Source, input.Source) {
		t.Fatal("commit did not preserve original source or refresh stats")
	}
}

func TestJudgeResultValidationAndTextBoundaries(t *testing.T) {
	for _, bad := range []judge.CaseResult{
		{Index: 0, Verdict: judge.VerdictAccepted},
		{Index: 3, Verdict: judge.VerdictAccepted},
		{Index: 1, Verdict: judge.VerdictCompileError},
		{Index: 1, Verdict: judge.VerdictSystemError},
		{Index: 1, Verdict: judge.VerdictCanceled},
		{Index: 1, Verdict: "unknown"},
		{Index: 1, Verdict: judge.VerdictAccepted, TimeMS: -1},
		{Index: 1, Verdict: judge.VerdictAccepted, MemoryKB: -1},
		{Index: 1, Verdict: judge.VerdictAccepted, MemoryKB: math.MaxInt32 + 1},
		{Index: 1, Verdict: judge.VerdictAccepted, TimeMS: math.MaxInt32 + 1},
	} {
		_, _, err := prepareJudgeResult(1, 2, CompleteJudgeAttemptResultInput{Result: judge.Result{Verdict: judge.VerdictWrongAnswer, Cases: []judge.CaseResult{bad}}})
		if err == nil {
			t.Errorf("accepted invalid case %+v", bad)
		}
	}
	item := judge.CaseResult{Index: 1, Verdict: judge.VerdictAccepted}
	for _, bad := range []judge.Result{
		{Verdict: "unknown"},
		{Verdict: judge.VerdictCompileError, Cases: []judge.CaseResult{item}},
		{Verdict: judge.VerdictAccepted, Cases: []judge.CaseResult{item, item}},
	} {
		if _, _, err := prepareJudgeResult(1, 2, CompleteJudgeAttemptResultInput{Result: bad}); err == nil {
			t.Error("accepted invalid judge result")
		}
	}
	for _, verdict := range []judge.Verdict{judge.VerdictSystemError, judge.VerdictCanceled, judge.VerdictCompileError, judge.VerdictTimeLimitExceeded, judge.VerdictMemoryLimitExceeded} {
		value := strings.Repeat("界", 1500)
		row, _, err := prepareJudgeResult(1, 2, CompleteJudgeAttemptResultInput{
			TraceID: strings.Repeat("a", 65),
			Result:  judge.Result{Verdict: verdict, CompileOutput: value, ErrorMessage: value, Manifest: judge.Manifest{LanguageRuntime: value}},
		})
		if err != nil || row.Verdict.Valid != (row.Status == attemptCompleted) || attemptStatus(row.Status, row.Verdict.Int16) != dbStatus(verdict) ||
			len(row.CompileOutput.String) != 4095 || !utf8.ValidString(row.CompileOutput.String) || len(row.TraceID.String) != 64 ||
			utf8.RuneCountInString(row.LanguageRuntime.String) != 128 || row.ErrorMessage.Valid != (verdict == judge.VerdictSystemError) ||
			(row.ErrorMessage.Valid && utf8.RuneCountInString(row.ErrorMessage.String) != 500) {
			t.Errorf("incorrect stored fields for %s", verdict)
		}
	}
	for _, key := range []string{"", "-1", "0", "01", "+1", "task-1", "9223372036854775808"} {
		if _, err := (&SQLRepository{}).CompleteJudgeAttemptResult(t.Context(), CompleteJudgeAttemptResultInput{AttemptKey: key}); !errors.Is(err, ErrInvalidJudgeResult) {
			t.Fatalf("bad attempt ID %q reached the database", key)
		}
	}
}

type submissionReadRecorder struct {
	records             []SubmissionRecord
	query               ListSubmissionsInput
	summaries           map[int64]SubmissionListSummary
	requested           []int64
	casesFor, sourceFor []int64
}

func (s *submissionReadRecorder) GetSubmission(_ context.Context, id int64) (SubmissionRecord, error) {
	for _, row := range s.records {
		if row.ID == id {
			return row, nil
		}
	}
	return SubmissionRecord{}, errors.New("missing submission")
}
func (s *submissionReadRecorder) GetAuthorizedSubmissionSource(_ context.Context, viewerID, id int64) (SubmissionSource, error) {
	s.sourceFor = append(s.sourceFor, viewerID, id)
	return SubmissionSource{SourceCode: "private", LanguageID: 3}, nil
}
func (s *submissionReadRecorder) ListSubmissions(_ context.Context, q ListSubmissionsInput) ([]SubmissionRecord, int64, error) {
	s.query = q
	return s.records, int64(len(s.records)), nil
}
func (s *submissionReadRecorder) ListSubmissionsByCursor(_ context.Context, q ListSubmissionsInput) ([]SubmissionRecord, error) {
	s.query = q
	return s.records, nil
}
func (s *submissionReadRecorder) ListSubmissionSummaries(_ context.Context, ids []int64) (map[int64]SubmissionListSummary, error) {
	s.requested = append(s.requested, ids...)
	return s.summaries, nil
}
func (s *submissionReadRecorder) ListJudgeCaseResults(_ context.Context, id int64) ([]JudgeCaseResultRecord, error) {
	s.casesFor = append(s.casesFor, id)
	return []JudgeCaseResultRecord{{CaseIndex: 1, Status: StatusAccepted}}, nil
}

type batchVisibilityRecorder struct {
	submissionPolicyStub
	ids []int64
}

func (p *batchVisibilityRecorder) SubmissionResultVisibilities(_ context.Context, _ auth.Actor, records []ContestSubmissionVisibility) (map[int64]SubmissionResultVisibility, error) {
	for _, item := range records {
		p.ids = append(p.ids, item.ID)
	}
	return map[int64]SubmissionResultVisibility{3: {ShowResult: true, ShowCases: true, ShowAdminDiagnostics: true, Visibility: "visible"}, 2: {Visibility: StatusFrozen}}, nil
}

func TestCursorScopesAndBatchesOnlyVisiblePage(t *testing.T) {
	now := time.Now().UTC()
	store := &submissionReadRecorder{summaries: map[int64]SubmissionListSummary{}}
	for i := int64(3); i > 0; i-- {
		a := i + 10
		store.records = append(store.records, SubmissionRecord{ID: i, UserID: 7, ContestID: new(int64(9)), SubmittedAt: now, JudgedAt: &now, UpdatedAt: now,
			Status: StatusAccepted, LatestAttemptID: a, EffectiveAttemptID: &a})
		store.summaries[a] = SubmissionListSummary{SubmissionID: i, Attempt: JudgeAttemptRecord{ID: a, UpdatedAt: now, TraceID: new("internal")}, Result: &SubmissionResultRecord{AttemptID: a, Status: StatusAccepted}}
	}
	policy := &batchVisibilityRecorder{}
	reader := NewSubmissionReader(store, policy)
	actor := auth.Actor{UserID: 7}
	page, err := reader.ListSubmissionsByCursor(t.Context(), actor, ListSubmissionsInput{UserID: new(int64(8)), Limit: 2})
	if err != nil || len(page.Items) != 2 || page.NextCursor.ID != 2 || store.query.Limit != 3 || *store.query.UserID != 7 || store.query.viewerID != 7 ||
		!slices.Equal(policy.ids, []int64{3, 2}) || !slices.Equal(store.requested, []int64{13}) || len(store.casesFor) > 0 || len(store.sourceFor) > 0 {
		t.Fatalf("unscoped or unbatched read: %v", err)
	}
	if page.Items[0].AdminDiagnostics == nil || page.Items[0].Result == nil || page.Items[1].Result != nil || page.Items[1].Submission.Status != StatusFrozen || page.Items[1].Submission.JudgedAt != nil {
		t.Fatal("incorrect visibility projection")
	}
	actor.Permissions = []auth.Permission{authz.PermissionJudgeInspect}
	if _, err = reader.ListOwnSubmissionsByCursor(t.Context(), actor, ListOwnSubmissionsCursorInput{Limit: 2}); err != nil || *store.query.UserID != actor.UserID {
		t.Fatal("mine escaped actor scope")
	}
	if _, err = reader.GetSubmission(t.Context(), actor, 3); err != nil || !slices.Equal(store.casesFor, []int64{13}) {
		t.Fatal("detail did not fetch effective cases")
	}
	if _, err = reader.GetSubmission(t.Context(), actor, 1); err == nil {
		t.Fatal("incomplete batch policy failed open")
	}
}

func TestReadSourceRequiresAuthorizationBeforeFetching(t *testing.T) {
	store := &submissionReadRecorder{records: []SubmissionRecord{{ID: 3, UserID: 5}, {ID: 4, UserID: 5, ContestID: new(int64(11))}}}
	reader := NewSubmissionReader(store, submissionPolicyStub{sourceAllowed: true})
	ctx := t.Context()
	_, err := reader.GetSubmissionSource(ctx, auth.Actor{}, 3)
	assertSubmissionError(t, err, "auth_required")
	_, err = reader.GetSubmissionSource(ctx, auth.Actor{UserID: 8}, 3)
	assertSubmissionError(t, err, "submission.source_not_allowed")
	_, err = NewSubmissionReader(store, nil).GetSubmissionSource(ctx, auth.Actor{UserID: 8}, 4)
	assertSubmissionError(t, err, "submission.source_not_allowed")
	if len(store.sourceFor) != 0 {
		t.Fatal("read source before authorization")
	}
	for _, tc := range []struct {
		actor auth.Actor
		id    int64
	}{
		{auth.Actor{UserID: 5}, 3},
		{auth.Actor{UserID: 8, Permissions: []auth.Permission{authz.PermissionJudgeInspect}}, 3},
		{auth.Actor{UserID: 8}, 4},
	} {
		got, err := reader.GetSubmissionSource(ctx, tc.actor, tc.id)
		if err != nil || got.SourceCode != "private" || got.LanguageID != 3 {
			t.Fatal("authorized source read failed")
		}
	}
	if !slices.Equal(store.sourceFor, []int64{5, 3, 8, 3, 8, 4}) {
		t.Fatal("source reads lacked viewer or submission identity")
	}
}

func submissionRouter(actor auth.Actor, service *Service) http.Handler {
	mw := httpapi.DefaultMiddlewareSet()
	if actor.Authenticated() {
		mw.Auth = actorAuthMiddleware(actor)
	}
	return httpapi.NewRouter(httpapi.RouterOptions{Middleware: mw, Modules: []httpapi.Module{NewModule(NewHandler(service))}})
}

func submissionRequest(t *testing.T, router http.Handler, method, path, body string, want int) []byte {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, "/api/v1/"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-ID", "1")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("%s %s returned %d, want %d", method, path, rec.Code, want)
	}
	return rec.Body.Bytes()
}

func TestHTTPSubmissionAndCatalog(t *testing.T) {
	f := newOutcomeFixture(t)
	creator := NewSubmissionCreator(SubmissionCreatorOptions{Store: f.repo})
	service := NewService(creator, NewSubmissionReader(f.repo, nil), nil, NewLanguageService(f.repo))
	owner := submissionRouter(auth.Actor{UserID: f.userID}, service)
	admin := submissionRouter(auth.Actor{UserID: f.ownerID, Permissions: []auth.Permission{authz.PermissionJudgeInspect, authz.PermissionSystemManage}}, service)
	anon := submissionRouter(auth.Actor{}, service)
	req := `{"problem_id":` + strconv.FormatInt(f.problemID, 10) + `,"language_id":` + strconv.FormatInt(f.languageID, 10) + `,"source_code":"private code"}`
	submissionRequest(t, anon, "POST", "submissions", req, 401)
	raw := submissionRequest(t, owner, "POST", "submissions", req, 202)
	var data struct {
		Data submissionJSON `json:"data"`
	}
	if err := json.Unmarshal(raw, &data); err != nil || data.Data.Status != StatusQueued || data.Data.ID <= 0 || strings.Contains(string(raw), "private") {
		t.Fatal("unsafe or invalid create response")
	}
	id := data.Data.ID
	path := "submissions/" + strconv.FormatInt(id, 10)
	s, err := f.repo.GetSubmission(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	f.finish(t, s.LatestAttemptID, judge.Result{Verdict: judge.VerdictWrongAnswer, Stderr: "private stderr", Cases: []judge.CaseResult{{Index: 1, Verdict: judge.VerdictWrongAnswer, CheckerMessage: "private diff", OutputDiffSummary: "private output"}}}, true)
	for _, p := range []string{path, "submissions", "submissions/cursor", "submissions/mine"} {
		raw = submissionRequest(t, owner, "GET", p, "", 200)
		if strings.Contains(string(raw), "private") || strings.Contains(string(raw), "trace-42") ||
			!strings.Contains(string(raw), `"status":"wrong_answer"`) || strings.Contains(string(raw), `"cases"`) != (p == path) {
			t.Fatalf("incorrect response scope at %s", p)
		}
	}
	raw = submissionRequest(t, admin, "GET", path, "", 200)
	if !strings.Contains(string(raw), `"trace_id":"trace-42"`) || strings.Contains(string(raw), "private") {
		t.Fatal("unsafe admin diagnostics")
	}
	submissionRequest(t, anon, "GET", path+"/source", "", 401)
	for _, router := range []http.Handler{owner, admin} {
		raw = submissionRequest(t, router, "GET", path+"/source", "", 200)
		if !strings.Contains(string(raw), `"source_code":"private code"`) {
			t.Fatal("authorized source missing")
		}
	}
	submissionRequest(t, submissionRouter(auth.Actor{UserID: f.otherID}, service), "GET", path+"/source", "", 403)
	for _, p := range []string{"submissions/mine?cursor=", "submissions/cursor?cursor=bogus", "submissions?status=unknown"} {
		submissionRequest(t, owner, "GET", p, "", 400)
	}
	raw = submissionRequest(t, anon, "GET", "languages", "", 200)
	if !strings.Contains(string(raw), `"slug":"go"`) || strings.Contains(string(raw), "engine") {
		t.Fatal("unexpected language response")
	}
	patch := "admin/languages/" + strconv.FormatInt(f.languageID, 10)
	submissionRequest(t, owner, "PATCH", patch, `{"enabled":false}`, 403)
	raw = submissionRequest(t, admin, "PATCH", patch, `{"enabled":false,"time_limit_ms":1234,"memory_limit_kb":4096}`, 200)
	if !strings.Contains(string(raw), `"time_limit_ms":1234`) || !strings.Contains(string(raw), `"memory_limit_kb":4096`) {
		t.Fatal("limits not applied")
	}
	submissionRequest(t, owner, "POST", "submissions", req, 409)
}
