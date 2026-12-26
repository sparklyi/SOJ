package problem

import (
	"errors"
	"net/http"
	"strconv"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
	"SOJ/internal/httpapi"

	"github.com/gin-gonic/gin"
)

type Handler struct{ service *Service }

func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

func (h *Handler) createProblem(c *gin.Context) {
	// Initialize omitted fields before binding so explicit zero limits are invalid.
	req := applyProblemDefaults(CreateProblemInput{})
	if err := c.ShouldBindJSON(&req); err != nil || req.TimeLimitMS == 0 || req.MemoryLimitKB == 0 || req.Difficulty == "" || req.Visibility == "" {
		httpapi.Error(c, apperror.BadRequest("request.invalid", "invalid request body"))
		return
	}
	problem, err := h.service.CreateProblem(c.Request.Context(), actorFromContext(c), req)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	response, err := h.service.ProblemResponse(c.Request.Context(), problem)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.Created(c, response)
}

func problemListFilter(c *gin.Context) (ListProblemsFilter, bool) {
	size, ok := int32Query(c, "page_size", 20)
	if !ok || size <= 0 || size > 100 {
		httpapi.Error(c, apperror.BadRequest("request.invalid", "page_size must be between 1 and 100"))
		return ListProblemsFilter{}, false
	}
	mine, ok := boolQuery(c, "mine", false)
	if !ok {
		httpapi.Error(c, apperror.BadRequest("request.invalid", "mine must be a boolean"))
		return ListProblemsFilter{}, false
	}
	filter := ListProblemsFilter{
		Difficulty: c.Query("difficulty"), Status: c.Query("status"), Visibility: c.Query("visibility"),
		Keyword: c.Query("keyword"), Owner: c.Query("owner"), PageSize: size, Mine: mine,
	}
	if raw, set := c.GetQuery("tag_id"); set {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id <= 0 {
			httpapi.Error(c, apperror.BadRequest("request.invalid", "tag_id must be a positive integer"))
			return ListProblemsFilter{}, false
		}
		filter.TagID = id
	}
	return filter, true
}

func (h *Handler) listProblems(c *gin.Context) {
	filter, ok := problemListFilter(c)
	if !ok {
		return
	}
	page, ok := int32Query(c, "page", 1)
	if !ok || page <= 0 {
		httpapi.Error(c, apperror.BadRequest("request.invalid", "page must be a positive integer"))
		return
	}
	filter.Page = page
	list, err := h.service.ListProblems(c.Request.Context(), actorFromContext(c), filter)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, list)
}

func (h *Handler) listProblemsByCursor(c *gin.Context) {
	filter, ok := problemListFilter(c)
	if !ok {
		return
	}
	if raw, ok := c.GetQuery("cursor"); ok {
		var cursor ProblemCursor
		if err := httpapi.DecodeCursor(raw, &cursor); err != nil {
			httpapi.Error(c, apperror.BadRequest("invalid_cursor", "cursor is invalid"))
			return
		}
		filter.Cursor = &cursor
	}
	page, err := h.service.ListProblemsByCursor(c.Request.Context(), actorFromContext(c), filter)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	data := gin.H{"items": page.Items}
	if page.NextCursor != nil {
		token, err := httpapi.EncodeCursor(page.NextCursor)
		if err != nil {
			httpapi.Error(c, apperror.Internal())
			return
		}
		data["next_cursor"] = token
	}
	httpapi.OK(c, data)
}

func (h *Handler) listReviewQueue(c *gin.Context) {
	page, ok := int32Query(c, "page", 1)
	if !ok || page <= 0 {
		httpapi.Error(c, apperror.BadRequest("request.invalid", "page must be a positive integer"))
		return
	}
	pageSize, ok := int32Query(c, "page_size", 20)
	if !ok || pageSize <= 0 || pageSize > 100 {
		httpapi.Error(c, apperror.BadRequest("request.invalid", "page_size must be between 1 and 100"))
		return
	}
	queue, err := h.service.ListProblemReviewQueue(c.Request.Context(), actorFromContext(c), ProblemReviewQueueFilter{
		Page: page, PageSize: pageSize,
	})
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, queue)
}

func (h *Handler) getProblemAuthoringState(c *gin.Context) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	state, err := h.service.GetProblemAuthoringState(c.Request.Context(), actorFromContext(c), id)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, state)
}

func (h *Handler) getProblem(c *gin.Context) {
	id, contestID, ok := problemReadParams(c)
	if !ok {
		return
	}
	problem, err := h.service.GetProblem(c.Request.Context(), actorFromContext(c), id, contestID)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	response, err := h.service.ProblemResponse(c.Request.Context(), problem)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, response)
}

func (h *Handler) updateProblem(c *gin.Context) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	var req UpdateProblemInput
	if err := c.ShouldBindJSON(&req); err != nil {
		httpapi.Error(c, apperror.BadRequest("request.invalid", "invalid request body"))
		return
	}
	problem, err := h.service.UpdateProblem(c.Request.Context(), actorFromContext(c), id, req)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	response, err := h.service.ProblemResponse(c.Request.Context(), problem)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, response)
}

func (h *Handler) archiveProblem(c *gin.Context) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	_, err := h.service.ArchiveProblem(c.Request.Context(), actorFromContext(c), id)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.NoContent(c)
}

func (h *Handler) restoreProblem(c *gin.Context) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	problem, err := h.service.RestoreProblem(c.Request.Context(), actorFromContext(c), id)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	response, err := h.service.ProblemResponse(c.Request.Context(), problem)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, response)
}

func (h *Handler) submitReview(c *gin.Context) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	problem, err := h.service.SubmitProblemReview(c.Request.Context(), actorFromContext(c), id)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, problem)
}

func (h *Handler) decideReview(c *gin.Context) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	var req ProblemReviewDecisionInput
	if err := c.ShouldBindJSON(&req); err != nil {
		httpapi.Error(c, apperror.BadRequest("request.invalid", "invalid request body"))
		return
	}
	problem, err := h.service.DecideProblemReview(c.Request.Context(), actorFromContext(c), id, req)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, problem)
}

func (h *Handler) listReviewEvents(c *gin.Context) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	events, err := h.service.ListProblemReviewEvents(c.Request.Context(), actorFromContext(c), id)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, gin.H{"items": events})
}

func (h *Handler) createStatement(c *gin.Context) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	var req CreateStatementInput
	if err := c.ShouldBindJSON(&req); err != nil {
		httpapi.Error(c, apperror.BadRequest("request.invalid", "invalid request body"))
		return
	}
	statement, err := h.service.CreateStatement(c.Request.Context(), actorFromContext(c), id, req)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.Created(c, statement)
}

func (h *Handler) currentStatement(c *gin.Context) {
	id, contestID, ok := problemReadParams(c)
	if !ok {
		return
	}
	statement, err := h.service.CurrentStatement(c.Request.Context(), actorFromContext(c), id, contestID)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, statement)
}

func (h *Handler) uploadTestcases(c *gin.Context) {
	h.uploadTestcasesWithRequestLimit(c, defaultMaxTestcaseUploadRequestBytes)
}

func (h *Handler) uploadTestcasesWithRequestLimit(c *gin.Context, maxRequestBytes int64) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	if c.Request.ContentLength > maxRequestBytes {
		httpapi.Error(c, testcaseUploadTooLarge())
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxRequestBytes)
	file, header, err := c.Request.FormFile("archive")
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			httpapi.Error(c, testcaseUploadTooLarge())
			return
		}
		httpapi.Error(c, apperror.BadRequest(codeZipInvalid, "archive file is required"))
		return
	}
	defer func() { _ = file.Close() }()

	// multipart.File already implements ReaderAt. net/http spills large
	// uploads to disk and removes temporary files at the end of the request.
	set, warnings, err := h.service.UploadTestcaseArchive(c.Request.Context(), actorFromContext(c), id, UploadTestcaseInput{
		Source: file, Size: header.Size,
	})
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	response := set.TestcaseSetResponse
	response.Warnings = warnings
	httpapi.Created(c, response)
}

func testcaseUploadTooLarge() error {
	return apperror.New(codeArchiveTooLarge, "testcase archive is too large", http.StatusRequestEntityTooLarge)
}

func (h *Handler) runProblemCheck(c *gin.Context) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	result, err := h.service.RunProblemCheck(c.Request.Context(), actorFromContext(c), id)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, result)
}

func (h *Handler) stats(c *gin.Context) {
	id, ok := problemIDParam(c)
	if !ok {
		return
	}
	stats, err := h.service.Stats(c.Request.Context(), actorFromContext(c), id)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, stats)
}

func problemReadParams(c *gin.Context) (int64, int64, bool) {
	id, ok := problemIDParam(c)
	if !ok {
		return 0, 0, false
	}
	values, set := c.GetQueryArray("contest_id")
	if !set {
		return id, 0, true
	}
	contestID, err := strconv.ParseInt(values[0], 10, 64)
	if len(values) != 1 || err != nil || contestID <= 0 {
		httpapi.Error(c, apperror.BadRequest("request.invalid", "contest_id must be a positive integer"))
		return 0, 0, false
	}
	return id, contestID, true
}

func problemIDParam(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		httpapi.Error(c, apperror.BadRequest("problem.id_invalid", "problem id is invalid"))
		return 0, false
	}
	return id, true
}

func int32Query(c *gin.Context, key string, fallback int32) (int32, bool) {
	value := c.Query(key)
	if value == "" {
		return fallback, true
	}
	parsed, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return 0, false
	}
	return int32(parsed), true
}

func boolQuery(c *gin.Context, key string, fallback bool) (bool, bool) {
	value := c.Query(key)
	if value == "" {
		return fallback, true
	}
	parsed, err := strconv.ParseBool(value)
	return parsed, err == nil
}

func actorFromContext(c *gin.Context) auth.Actor {
	value, _ := c.Get("actor")
	actor, _ := value.(auth.Actor)
	return actor
}
