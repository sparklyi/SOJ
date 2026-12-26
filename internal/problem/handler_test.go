package problem

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"SOJ/internal/auth"
	"SOJ/internal/httpapi"

	"github.com/gin-gonic/gin"
)

func TestStatelessProblemCheckResponse(t *testing.T) {
	repo, store := newFakeRepository(), &fakeStorage{}
	seedProblemCheckData(t, repo, store, `[]`, zipArchive(t, map[string]string{"1.in": "1", "1.ans": "1", ".DS_Store": "x"}), 1)
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(newProblemService(repo, store))}})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/problems/1/checks", nil)
	req.Header.Set("X-User-ID", "10")
	req.Header.Set("X-User-Role", "author")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	var payload struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	assertExactJSONKeys(t, payload.Data, "data", "problem_id", "testcase_set_id", "summary", "findings")
	var summary map[string]json.RawMessage
	if err := json.Unmarshal(payload.Data["summary"], &summary); err != nil {
		t.Fatal(err)
	}
	assertExactJSONKeys(t, summary, "data.summary", "finding_count", "error_count", "warning_count", "info_count", "case_count", "storage_readable", "zip_readable", "valid")
	if string(summary["valid"]) != "true" || string(summary["warning_count"]) != "1" {
		t.Fatalf("summary=%s", payload.Data["summary"])
	}
	var findings []map[string]json.RawMessage
	if err := json.Unmarshal(payload.Data["findings"], &findings); err != nil || len(findings) != 1 {
		t.Fatalf("findings=%+v err=%v", findings, err)
	}
	assertExactJSONKeys(t, findings[0], "finding", "severity", "code", "message", "file")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/problems/1/checks/7", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("history route returned %d", rec.Code)
	}
}

func TestUploadTestcasesMissingArchiveReturnsBadRequest(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate}
	service := newProblemService(repo, &fakeStorage{})
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(service)}})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/problems/1/testcase-sets", strings.NewReader("case_count=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-User-ID", "10")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"code":"testcase.zip_invalid"`) {
		t.Fatalf("body missing testcase.zip_invalid: %s", rec.Body.String())
	}
}

func TestUploadTestcasesReturnsCreatedSetWithWarnings(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate}
	service := newProblemService(repo, &fakeStorage{})
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(service)}})

	body, contentType := testcaseMultipartBody(t, zipArchive(t, map[string]string{
		"1.in":      "1\n",
		"1.ans":     "1\n",
		".DS_Store": "metadata",
	}))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/problems/1/testcase-sets", body)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-User-ID", "10")
	req.Header.Set("X-User-Role", "author")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusCreated, rec.Body.String())
	}
	var envelope struct {
		Data TestcaseSetResponse `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if envelope.Data.CaseCount != 1 || envelope.Data.UploadedByUserID != 10 || !envelope.Data.IsCurrent {
		t.Fatalf("unexpected data: %+v", envelope.Data)
	}
	if len(envelope.Data.Warnings) != 1 || envelope.Data.Warnings[0].Code != "testcase.file_ignored" {
		t.Fatalf("warnings = %+v", envelope.Data.Warnings)
	}
	if strings.Contains(rec.Body.String(), "storage_key") {
		t.Fatalf("response must not expose storage_key: %s", rec.Body.String())
	}
}

func TestUploadTestcasesReturnsFindingsDetails(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate}
	service := newProblemService(repo, &fakeStorage{})
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(service)}})

	body, contentType := testcaseMultipartBody(t, zipArchive(t, map[string]string{"3.in": "3\n"}))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/problems/1/testcase-sets", body)
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-User-ID", "10")
	req.Header.Set("X-User-Role", "author")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusUnprocessableEntity, rec.Body.String())
	}
	var envelope struct {
		Error *httpapi.ErrorBody `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if envelope.Error == nil || envelope.Error.Code != "testcase.archive_invalid" {
		t.Fatalf("error = %+v", envelope.Error)
	}
	details, ok := envelope.Error.Details.(map[string]any)
	if !ok {
		t.Fatalf("details = %#v", envelope.Error.Details)
	}
	findings, ok := details["findings"].([]any)
	if !ok || len(findings) == 0 {
		t.Fatalf("details findings = %#v", details["findings"])
	}
	first, ok := findings[0].(map[string]any)
	if !ok || first["code"] != "testcase.output_missing" || first["file"] != "3.in" {
		t.Fatalf("first finding = %#v", findings[0])
	}
}

func testcaseMultipartBody(t *testing.T, archive []byte) (*bytes.Buffer, string) {
	t.Helper()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile("archive", "cases.zip")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(archive); err != nil {
		t.Fatalf("write archive: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return body, writer.FormDataContentType()
}

func TestUploadTestcasesRejectsOversizedContentLengthBeforeMultipartParsing(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate}
	service := newProblemService(repo, &fakeStorage{})
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(service)}})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/problems/1/testcase-sets", strings.NewReader("archive=x"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	req.Header.Set("X-User-ID", "10")
	req.ContentLength = defaultMaxTestcaseUploadRequestBytes + 1
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"code":"testcase.archive_too_large"`) {
		t.Fatalf("body missing testcase.archive_too_large: %s", rec.Body.String())
	}
}

func TestUploadTestcasesRejectsOversizedMultipartWithUnknownContentLength(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate}
	handler := NewHandler(newProblemService(repo, &fakeStorage{}))
	router := httpapi.NewRouter(httpapi.RouterOptions{})
	router.POST("/problems/:id/testcase-upload", func(c *gin.Context) {
		handler.uploadTestcasesWithRequestLimit(c, 128)
	})

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	archive, err := writer.CreateFormFile("archive", "cases.zip")
	if err != nil {
		t.Fatalf("create archive part: %v", err)
	}
	if _, err := archive.Write(bytes.Repeat([]byte("x"), 256)); err != nil {
		t.Fatalf("write archive part: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart body: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/problems/1/testcase-upload", bytes.NewReader(body.Bytes()))
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("X-User-ID", "10")
	req.ContentLength = -1
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"code":"testcase.archive_too_large"`) {
		t.Fatalf("body missing testcase.archive_too_large: %s", rec.Body.String())
	}
}

func TestGetProblemAuthoringStateReturnsOwnerWorkspace(t *testing.T) {
	repo := newFakeRepository()
	seedPublishableProblem(repo)
	service := newProblemService(repo, &fakeStorage{})
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(service)}})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/problems/1/authoring", nil)
	req.Header.Set("X-User-ID", "10")
	req.Header.Set("X-User-Role", "author")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var envelope struct {
		Data ProblemAuthoringState `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !envelope.Data.Publishable || envelope.Data.Problem.ID != 1 || envelope.Data.Flow.CurrentStep != AuthoringStepReview {
		t.Fatalf("unexpected authoring state: %+v", envelope.Data)
	}
}

func TestListProblemsMineRequiresAuthoringAccess(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Title: "Owned", Status: StatusDraft, Visibility: VisibilityPrivate}
	service := newProblemService(repo, &fakeStorage{})
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(service)}})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/problems?mine=true", nil)
	req.Header.Set("X-User-ID", "10")
	req.Header.Set("X-User-Role", "user")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusForbidden, rec.Body.String())
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if envelope.Error.Code != "problem.forbidden" {
		t.Fatalf("error code = %q, want problem.forbidden", envelope.Error.Code)
	}
}

func TestListProblemsMineScopesRequestToCurrentUser(t *testing.T) {
	repo := newFakeRepository()
	repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Title: "Owned", Status: StatusDraft, Visibility: VisibilityPrivate}
	service := newProblemService(repo, &fakeStorage{})
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(service)}})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/problems?mine=true", nil)
	req.Header.Set("X-User-ID", "10")
	req.Header.Set("X-User-Role", "author")
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !repo.lastListFilter.Mine || repo.lastListFilter.OwnerUserID != 10 {
		t.Fatalf("list filter = %+v", repo.lastListFilter)
	}
}

func TestCreateProblemStoresTags(t *testing.T) {
	repo := newFakeRepository()
	service := newProblemService(repo, &fakeStorage{})

	created, err := service.CreateProblem(t.Context(), auth.Actor{UserID: 10, Roles: []auth.Role{"author"}, Permissions: seededPermissions("author")}, CreateProblemInput{
		Title:         "Two Sum",
		Difficulty:    DifficultyEasy,
		Visibility:    VisibilityPrivate,
		TimeLimitMS:   1000,
		MemoryLimitKB: 262144,
		Tags:          []string{"Array", "Hash Table"},
	})
	if err != nil {
		t.Fatalf("CreateProblem returned error: %v", err)
	}

	response, err := service.ProblemResponse(t.Context(), created)
	if err != nil {
		t.Fatalf("ProblemResponse returned error: %v", err)
	}
	if len(response.Tags) != 2 || response.Tags[0].Name != "Array" || response.Tags[1].Name != "Hash Table" || response.Tags[0].ID <= 0 {
		t.Fatalf("tags = %v", response.Tags)
	}
}

func assertExactJSONKeys(t *testing.T, object map[string]json.RawMessage, key string, want ...string) {
	t.Helper()
	if len(object) != len(want) {
		t.Fatalf("%s keys = %v, want %v", key, mapKeys(object), want)
	}
	for _, name := range want {
		if _, ok := object[name]; !ok {
			t.Fatalf("%s keys = %v, want %v", key, mapKeys(object), want)
		}
	}
}

func mapKeys(object map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	return keys
}

func TestUploadTestcaseSetResponseJSONShape(t *testing.T) {
	for _, test := range []struct {
		name         string
		files        map[string]string
		wantWarnings bool
	}{
		{name: "warning", files: map[string]string{"1.in": "1\n", "1.ans": "1\n", ".DS_Store": "junk"}, wantWarnings: true},
		{name: "clean", files: map[string]string{"1.in": "1\n", "1.ans": "1\n"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := newFakeRepository()
			repo.problems[1] = ProblemRecord{ID: 1, OwnerUserID: 10, Status: StatusDraft, Visibility: VisibilityPrivate}
			service := newProblemService(repo, &fakeStorage{})
			router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(service)}})

			body, contentType := testcaseMultipartBody(t, zipArchive(t, test.files))
			req := httptest.NewRequest(http.MethodPost, "/api/v1/problems/1/testcase-sets", body)
			req.Header.Set("Content-Type", contentType)
			req.Header.Set("X-User-ID", "10")
			req.Header.Set("X-User-Role", "author")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusCreated {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusCreated, rec.Body.String())
			}
			var payload struct {
				Data map[string]json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			want := []string{"id", "problem_id", "case_count", "size_bytes", "checksum_sha256", "is_current", "uploaded_by_user_id", "uploaded_at"}
			if test.wantWarnings {
				want = append(want, "warnings")
			}
			assertExactJSONKeys(t, payload.Data, "data", want...)
			if _, ok := payload.Data["storage_key"]; ok {
				t.Fatalf("upload response must not expose storage_key: %s", rec.Body.String())
			}
			if test.wantWarnings {
				var warnings []map[string]json.RawMessage
				if err := json.Unmarshal(payload.Data["warnings"], &warnings); err != nil {
					t.Fatalf("decode warnings: %v", err)
				}
				if len(warnings) != 1 {
					t.Fatalf("warnings = %s", payload.Data["warnings"])
				}
				assertExactJSONKeys(t, warnings[0], "data.warnings[0]", "severity", "code", "file", "message")
			}
		})
	}
}

func TestAuthoringStateResponseJSONShape(t *testing.T) {
	repo := newFakeRepository()
	seedPublishableProblem(repo)
	service := newProblemService(repo, &fakeStorage{})
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(service)}})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/problems/1/authoring", nil)
	req.Header.Set("X-User-ID", "10")
	req.Header.Set("X-User-Role", "author")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var payload struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	assertExactJSONKeys(t, payload.Data, "data", "problem", "statement", "testcase_set", "flow", "publishable", "blockers")

	var testcaseSet map[string]json.RawMessage
	if err := json.Unmarshal(payload.Data["testcase_set"], &testcaseSet); err != nil {
		t.Fatalf("decode testcase_set: %v", err)
	}
	assertExactJSONKeys(t, testcaseSet, "data.testcase_set", "id", "problem_id", "case_count", "size_bytes", "checksum_sha256", "is_current", "uploaded_by_user_id", "uploaded_at")

	var flow map[string]json.RawMessage
	if err := json.Unmarshal(payload.Data["flow"], &flow); err != nil {
		t.Fatalf("decode flow: %v", err)
	}
	assertExactJSONKeys(t, flow, "data.flow", "current_step", "remaining", "steps")

	var steps []map[string]json.RawMessage
	if err := json.Unmarshal(flow["steps"], &steps); err != nil {
		t.Fatalf("decode steps: %v", err)
	}
	if len(steps) != 4 {
		t.Fatalf("steps = %d, want 4", len(steps))
	}
	for _, step := range steps {
		assertExactJSONKeys(t, step, "data.flow.steps[]", "key", "status")
	}

	var blockers []map[string]json.RawMessage
	if err := json.Unmarshal(payload.Data["blockers"], &blockers); err != nil {
		t.Fatalf("decode blockers: %v", err)
	}
	if blockers == nil || len(blockers) != 0 {
		t.Fatalf("blockers = %s, want []", payload.Data["blockers"])
	}
}

func TestProblemHandlerRejectsUntrustedIdentityHeaders(t *testing.T) {
	repo := newFakeRepository()
	seedPublishableProblem(repo)
	router := httpapi.NewRouter(httpapi.RouterOptions{Modules: []httpapi.Module{NewModule(newProblemService(repo, nil))}})
	for _, path := range []string{"/api/v1/problems/1", "/api/v1/problems/1/statement"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-User-ID", "10")
		req.Header.Set("X-User-Role", "admin")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("forged headers on %s: status=%d body=%s", path, rec.Code, rec.Body)
		}
	}
}

func TestProblemListFilterHTTP(t *testing.T) {
	repo := newFakeRepository()
	router := httpapi.NewRouter(httpapi.RouterOptions{Modules: []httpapi.Module{NewModule(newProblemService(repo, nil))}})
	for _, path := range []string{"/api/v1/problems", "/api/v1/problems/cursor"} {
		for _, query := range []string{"tag_id=", "tag_id=abc", "tag_id=0", "tag_id=-2", "tag_id=99999999999999999999", "difficulty=expert", "difficulty=2", "visibility=unknown", "status=archived"} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?"+query, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("query %s: status=%d body=%s", query, rec.Code, rec.Body)
			}
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?tag_id=4294967297&difficulty=hard", nil))
		if rec.Code != http.StatusOK || repo.lastListFilter.TagID != 4294967297 || repo.lastListFilter.Difficulty != "hard" {
			t.Fatalf("status=%d filter=%+v", rec.Code, repo.lastListFilter)
		}
	}
}

func TestStatementHTTPAndMetadataValidation(t *testing.T) {
	repo := newFakeRepository()
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(newProblemService(repo, nil))}})
	request := func(method, path, body string, status int) map[string]json.RawMessage {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/problems"+path, strings.NewReader(body))
		req.Header.Set("X-User-ID", "10")
		req.Header.Set("X-User-Role", "author")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s %s %s returned %d: %s", method, path, body, rec.Code, rec.Body)
		}
		var payload struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return payload.Data
	}
	for _, body := range []string{`{"title":"A","difficulty":"expert"}`, `{"title":"A","time_limit_ms":0}`, `{"title":"A","memory_limit_kb":-1}`} {
		request(http.MethodPost, "", body, http.StatusBadRequest)
	}
	created := request(http.MethodPost, "", `{"title":"A","tags":["中文","C++"]}`, http.StatusCreated)
	if string(created["difficulty"]) != `"medium"` || string(created["tags"]) != `[{"id":1,"name":"中文"},{"id":2,"name":"C++"}]` {
		t.Fatalf("metadata: %+v", created)
	}
	request(http.MethodPatch, "/1", `{"status":"published"}`, http.StatusConflict)
	request(http.MethodPost, "/1/statement", `{"description":"old"}`, http.StatusBadRequest)
	statement := request(http.MethodPost, "/1/statement", `{"content":"## 题意","source":"S","samples":[{"input":"1","output":"2"}]}`, http.StatusCreated)
	assertExactJSONKeys(t, statement, "statement", "problem_id", "title", "content", "samples", "source")
	got := request(http.MethodGet, "/1/statement", "", http.StatusOK)
	if string(got["content"]) != `"## 题意"` || string(got["title"]) != `"A"` || !bytes.Equal(got["samples"], statement["samples"]) {
		t.Fatalf("statement: %+v", got)
	}
}

func TestIntegrationProblemHTTPReviewLifecycle(t *testing.T) {
	f := newProblemFixture(t)
	router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: testMiddlewareSet(), Modules: []httpapi.Module{NewModule(f.service)}})
	id := f.create(t, "Public", "C++")
	f.ready(t, id)
	path := "/" + strconv.FormatInt(id, 10)
	guest := auth.Actor{}
	request := func(actor auth.Actor, method, suffix, body string, want int) map[string]json.RawMessage {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/problems"+suffix, strings.NewReader(body))
		if actor.Authenticated() {
			req.Header.Set("X-User-ID", strconv.FormatInt(actor.UserID, 10))
			req.Header.Set("X-User-Role", string(actor.Roles[0]))
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s got %d want %d, body=%s", method, suffix, rec.Code, want, rec.Body)
		}
		if want == http.StatusNoContent {
			if rec.Body.Len() != 0 {
				t.Fatalf("unexpected response body: %s", rec.Body)
			}
			return nil
		}
		var envelope struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
			t.Fatal(err)
		}
		return envelope.Data
	}
	request(guest, "GET", path, "", 404)
	request(f.author, "GET", "/review-queue", "", 403)
	request(f.author, "POST", path+"/review", "", 200)
	request(f.reviewer, "GET", path+"/statement", "", 200)
	request(f.reviewer, "PATCH", path, `{"title":"owner only"}`, 403)
	request(f.reviewer, "GET", path+"/authoring", "", 403)
	request(f.reviewer, "POST", path+"/checks", "", 403)
	queue := request(f.reviewer, "GET", "/review-queue", "", 200)
	if string(queue["total"]) != "1" {
		t.Fatalf("queue=%s", queue["items"])
	}
	// Metadata changes invalidate the pending review just like a content edit.
	edit := request(f.author, "PATCH", path, `{"difficulty":"hard","time_limit_ms":500,"memory_limit_kb":8192,"tags":["中文"]}`, 200)
	if string(edit["status"]) != `"draft"` || string(edit["difficulty"]) != `"hard"` || string(edit["limits"]) != `{"time_limit_ms":500,"memory_limit_kb":8192}` {
		t.Fatalf("edit=%+v", edit)
	}
	request(f.reviewer, "POST", path+"/review/decision", `{"decision":"approve"}`, 409)
	request(f.author, "POST", path+"/review", "", 200)
	request(f.reviewer, "POST", path+"/review/decision", `{"decision":"request_changes","comment":" "}`, 400)
	published := request(f.reviewer, "POST", path+"/review/decision", `{"decision":"approve"}`, 200)
	if string(published["status"]) != `"published"` || len(published["published_at"]) == 0 {
		t.Fatalf("published=%s", published["status"])
	}
	request(guest, "GET", path, "", 200)
	request(guest, "GET", path+"/stats", "", 200)
	request(guest, "GET", path+"/review/events", "", 403)
	events := request(f.author, "GET", path+"/review/events", "", 200)
	var items []ProblemReviewEvent
	if err := json.Unmarshal(events["items"], &items); err != nil || len(items) != 3 || items[0].Decision != "approve" || items[0].ToStatus != StatusPublished {
		t.Fatalf("events=%s err=%v", events["items"], err)
	}
	request(f.reviewer, "DELETE", path, "", 403)
	request(f.author, "DELETE", path, "", 204)
	request(guest, "GET", path+"/stats", "", 404)
	request(f.author, "GET", path+"/review/events", "", 404)
	request(f.manager, "GET", path+"/review/events", "", 200)
	deleted := request(f.manager, "GET", path, "", 200)
	if len(deleted["deleted_at"]) == 0 || string(deleted["status"]) != `"published"` {
		t.Fatalf("deleted=%+v", deleted)
	}
	request(f.author, "POST", path+"/restore", "", 403)
	restored := request(f.manager, "POST", path+"/restore", "", 200)
	if len(restored["deleted_at"]) != 0 || string(restored["status"]) != `"published"` {
		t.Fatalf("restored=%+v", restored)
	}
	request(guest, "GET", path+"/statement", "", 200)
}
