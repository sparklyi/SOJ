package submission

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"SOJ/internal/auth"
	"SOJ/internal/httpapi"
	"SOJ/internal/judge"
)

func TestRunHandlerRedisLifecycle(t *testing.T) {
	opts := runRedisOptions(t)
	s := newTestRunService(t, opts)
	actor := auth.Actor{UserID: 5}
	request := func(service *RunService, method, path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		middleware := httpapi.DefaultMiddlewareSet()
		middleware.Auth = actorAuthMiddleware(actor)
		handler := NewHandler(NewService(nil, nil, service, nil))
		router := httpapi.NewRouter(httpapi.RouterOptions{Middleware: middleware, Modules: []httpapi.Module{NewModule(handler)}})
		body := ""
		if method == http.MethodPost {
			body = `{"language_id":71,"source_code":"private source","stdin":"private input"}`
		}
		req := httptest.NewRequest(method, "/api/v1/runs"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want || strings.Contains(rec.Body.String(), "private") {
			t.Fatalf("%s /runs%s returned %d, want %d without private input", method, path, rec.Code, want)
		}
		return rec
	}
	rec := request(s, http.MethodPost, "", http.StatusAccepted)
	var response struct {
		Data RunRecord `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || response.Data.Status != StatusQueued ||
		response.Data.ID <= 0 || !strings.Contains(rec.Body.String(), `"problem_id":null`) {
		t.Fatalf("playground response = %+v, %v", response, err)
	}
	path := "/" + strconv.FormatInt(response.Data.ID, 10)
	request(s, http.MethodGet, path, http.StatusOK)
	rec = request(s, http.MethodPost, "", http.StatusTooManyRequests)
	if !strings.Contains(rec.Body.String(), "run.user_limit_exceeded") {
		t.Fatal("missing per-user error code")
	}
	actor = auth.Actor{UserID: 6}
	request(s, http.MethodGet, path, http.StatusForbidden)
	actor = auth.Actor{}
	request(s, http.MethodGet, path, http.StatusUnauthorized)
	request(s, http.MethodPost, "", http.StatusUnauthorized)
	actor = auth.Actor{UserID: 5}
	if err := opts.Redis.PExpire(t.Context(), s.runs.key(response.Data.ID), time.Millisecond).Err(); err != nil {
		t.Fatal(err)
	}
	waitForRunExpiry(t, opts.Redis, s.runs.key(response.Data.ID))
	request(s, http.MethodGet, path, http.StatusNotFound)

	opts.Wait = time.Second
	opts.Runner = judge.NewFakeEngine(judge.Result{Verdict: judge.VerdictAccepted, Stdout: "42"})
	actor = auth.Actor{UserID: 6}
	rec = request(newTestRunService(t, opts), http.MethodPost, "", http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || response.Data.Status != StatusAccepted || response.Data.Stdout != "42" {
		t.Fatalf("fast response = %+v, %v", response, err)
	}
}
