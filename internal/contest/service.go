package contest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
	"unicode/utf8"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/submission"
)

const (
	VisibilityPublic  = "public"
	VisibilityPrivate = "private"

	StatusDraft     = "draft"
	StatusPublished = "published"
	StatusRunning   = "running"
	StatusEnded     = "ended"

	CellNone      = "none"
	CellAttempted = "attempted"
	CellAccepted  = "accepted"
	CellFrozen    = "frozen"
)

type ScoreboardView string

const (
	ScoreboardViewLive   ScoreboardView = "live"
	ScoreboardViewFrozen ScoreboardView = "frozen"
	ScoreboardViewFinal  ScoreboardView = "final"
)

type ContestRecord struct {
	ID                         int64      `json:"id"`
	OwnerUserID                int64      `json:"owner_user_id"`
	Title                      string     `json:"title"`
	Description                *string    `json:"description,omitempty"`
	Visibility                 string     `json:"visibility"`
	Status                     string     `json:"status"`
	StartAt                    time.Time  `json:"start_at"`
	EndAt                      time.Time  `json:"end_at"`
	FreezeAt                   time.Time  `json:"freeze_at"`
	InviteCodeHash             string     `json:"-"`
	FrozenStandingsPublishedAt *time.Time `json:"-"`
	StandingsFinalizedAt       *time.Time `json:"-"`
	DeletedAt                  *time.Time `json:"-"`
	Registered                 bool       `json:"registered"`
	// These arrays contain only this user's explicit grants in this contest.
	CurrentUserRoles       []auth.Role        `json:"current_user_roles"`
	CurrentUserPermissions []authz.Permission `json:"current_user_permissions"`
	Problems               []ContestProblem   `json:"problems,omitempty"`
	CreatedAt              time.Time          `json:"created_at,omitempty"`
	UpdatedAt              time.Time          `json:"updated_at,omitempty"`
}

type ContestProblem struct {
	ContestID    int64  `json:"contest_id"`
	ProblemID    int64  `json:"problem_id"`
	Label        string `json:"label"`
	DisplayOrder int32  `json:"display_order"`
	Title        string `json:"title,omitempty"`
}

// ContestRoleAssignmentPage is the read model for listing the scoped role
// assignments of one contest.
type ContestRoleAssignmentPage struct {
	AvailableRoles []AvailableContestRole  `json:"available_roles"`
	Items          []ContestRoleAssignment `json:"items"`
	Total          int64                   `json:"total"`
}

type ContestRegistration struct {
	ContestID      int64     `json:"contest_id"`
	UserID         int64     `json:"user_id"`
	DisplayName    string    `json:"display_name"`
	RegisteredAt   time.Time `json:"registered_at"`
	SolvedCount    int32     `json:"-"`
	PenaltyMinutes int32     `json:"-"`
}

type ScoreSnapshotGenerationResult struct {
	Frozen int
	Final  int
}

type ContestInput struct {
	Title       string                `json:"title"`
	Description *string               `json:"description"`
	Visibility  string                `json:"visibility"`
	Status      string                `json:"status"`
	StartAt     time.Time             `json:"start_at"`
	EndAt       time.Time             `json:"end_at"`
	FreezeAt    time.Time             `json:"freeze_at"`
	InviteCode  string                `json:"invite_code"`
	Problems    []ContestProblemInput `json:"problems"`
}

type ContestProblemInput struct {
	ProblemID int64  `json:"problem_id"`
	Label     string `json:"label"`
}

type ContestUpdateInput struct {
	Title       *string                `json:"title"`
	Description *string                `json:"description"`
	Visibility  *string                `json:"visibility"`
	Status      *string                `json:"status"`
	StartAt     *time.Time             `json:"start_at"`
	EndAt       *time.Time             `json:"end_at"`
	FreezeAt    *time.Time             `json:"freeze_at"`
	InviteCode  *string                `json:"invite_code"`
	Problems    *[]ContestProblemInput `json:"problems"`
}

type RegistrationInput struct {
	DisplayName string `json:"display_name"`
	InviteCode  string `json:"invite_code"`
}

type ListContestFilter struct {
	asOf                time.Time
	Status              string
	Visibility          string
	Keyword             string
	VisibleToUserID     int64
	VisibleToContestIDs []int64
	IncludePrivate      bool
	Page                int32
	PageSize            int32
	Limit               int32
	Offset              int32
	Cursor              *ContestCursor
}

type ContestCursor struct {
	StartAt time.Time `json:"start_at"`
	ID      int64     `json:"id"`
}

type ContestList struct {
	Items    []ContestRecord `json:"items"`
	Total    int64           `json:"total"`
	Page     int32           `json:"page"`
	PageSize int32           `json:"page_size"`
}

type ContestCursorPage struct {
	Items      []ContestRecord `json:"items"`
	NextCursor *ContestCursor  `json:"next_cursor,omitempty"`
}

type contestTransaction interface {
	contestClock
	CreateContest(context.Context, ContestRecord) (ContestRecord, error)
	LockContest(context.Context, int64) (ContestRecord, error)
	UpdateContest(context.Context, ContestRecord) (ContestRecord, error)
	CreateRegistration(context.Context, ContestRegistration) (ContestRegistration, error)
	DeleteRegistration(context.Context, int64, int64) error
	SoftDeleteContest(context.Context, int64) (ContestRecord, error)
	ReplaceContestProblems(context.Context, auth.Actor, int64, []ContestProblem) error
	RecordAudit(context.Context, audit.Event) error
}

type Service struct {
	authoring  *ContestAuthoring
	reader     *ContestReader
	policy     *ContestPolicy
	scoreboard *ScoreboardService
	roles      ContestRoleStore
}

// NewService composes the public contest API from focused workflows.
func NewService(reader *ContestReader, authoring *ContestAuthoring, policy *ContestPolicy, scoreboard *ScoreboardService, roleStore ...ContestRoleStore) *Service {
	if reader == nil {
		panic("contest reader is required")
	}
	if authoring == nil {
		panic("contest authoring is required")
	}
	if policy == nil {
		panic("contest policy is required")
	}
	if scoreboard == nil {
		panic("contest scoreboard is required")
	}
	var roles ContestRoleStore
	if len(roleStore) > 0 {
		roles = roleStore[0]
	}
	return &Service{authoring: authoring, reader: reader, policy: policy, scoreboard: scoreboard, roles: roles}
}

func (s *Service) CreateContest(ctx context.Context, actor auth.Actor, input ContestInput) (ContestRecord, error) {
	return s.authoring.CreateContest(ctx, actor, input)
}

func (s *Service) GetContest(ctx context.Context, actor auth.Actor, id int64) (ContestRecord, error) {
	return s.reader.GetContest(ctx, actor, id)
}

func (s *Service) ListContests(ctx context.Context, actor auth.Actor, filter ListContestFilter) (ContestList, error) {
	return s.reader.ListContests(ctx, actor, filter)
}

func (s *Service) ListContestsByCursor(ctx context.Context, actor auth.Actor, filter ListContestFilter) (ContestCursorPage, error) {
	return s.reader.ListContestsByCursor(ctx, actor, filter)
}

func (s *Service) UpdateContest(ctx context.Context, actor auth.Actor, id int64, input ContestUpdateInput) (ContestRecord, error) {
	var err error
	actor, err = s.reader.actorWithContestRoles(ctx, actor, id)
	if err != nil {
		return ContestRecord{}, err
	}
	return s.authoring.UpdateContest(ctx, actor, id, input)
}

func (s *Service) DeleteContest(ctx context.Context, actor auth.Actor, id int64) (ContestRecord, error) {
	var err error
	actor, err = s.reader.actorWithContestRoles(ctx, actor, id)
	if err != nil {
		return ContestRecord{}, err
	}
	return s.authoring.DeleteContest(ctx, actor, id)
}

func (s *Service) AuthorizeContestRejudge(ctx context.Context, actor auth.Actor, id int64) error {
	return s.policy.AuthorizeContestRejudge(ctx, actor, id)
}

func (s *Service) ValidateContestRejudgeTarget(ctx context.Context, id int64) error {
	return s.policy.ValidateContestRejudgeTarget(ctx, id)
}

func (s *Service) Register(ctx context.Context, actor auth.Actor, contestID int64, input RegistrationInput) (ContestRegistration, error) {
	return s.policy.Register(ctx, actor, contestID, input)
}

func (s *Service) CancelRegistration(ctx context.Context, actor auth.Actor, contestID int64) error {
	return s.policy.CancelRegistration(ctx, actor, contestID)
}

func (s *Service) CanReadSubmissionSource(ctx context.Context, actor auth.Actor, sub submission.ContestSubmissionVisibility) (bool, error) {
	return s.policy.CanReadSubmissionSource(ctx, actor, sub)
}

func (s *Service) ValidateSubmission(ctx context.Context, actor auth.Actor, problemID, contestID int64) error {
	return s.policy.ValidateSubmission(ctx, actor, problemID, contestID)
}

func (s *Service) SubmissionResultVisibility(ctx context.Context, actor auth.Actor, sub submission.ContestSubmissionVisibility) (submission.SubmissionResultVisibility, error) {
	return s.policy.SubmissionResultVisibility(ctx, actor, sub)
}

func (s *Service) SubmissionResultVisibilities(ctx context.Context, actor auth.Actor, submissions []submission.ContestSubmissionVisibility) (map[int64]submission.SubmissionResultVisibility, error) {
	return s.policy.SubmissionResultVisibilities(ctx, actor, submissions)
}

func (s *Service) Scoreboard(ctx context.Context, actor auth.Actor, contestID int64, query ScoreboardQuery) (ScoreboardResponse, error) {
	return s.scoreboard.Scoreboard(ctx, actor, contestID, query)
}

// ListContestRoles lists the active scoped role assignments of one contest.
// Contest owners, contest managers, admins, and root may read it.
func (s *Service) ListContestRoles(ctx context.Context, actor auth.Actor, contestID int64) ([]ContestRoleAssignment, error) {
	if s.roles == nil {
		return nil, apperror.ServiceUnavailable("contest role store unavailable")
	}
	contest, err := s.reader.getContest(ctx, contestID)
	if err != nil {
		return nil, err
	}
	actor, err = s.reader.actorWithContestRoles(ctx, actor, contestID)
	if err != nil {
		return nil, err
	}
	if err := requireContestManager(actor, contest); err != nil {
		return nil, err
	}
	return s.roles.ListContestRoleAssignments(ctx, contestID)
}

// ListContestRolePage exposes the assignment catalog behind the same contest
// management gate. It does not require access to the global permission matrix.
func (s *Service) ListContestRolePage(ctx context.Context, actor auth.Actor, contestID int64) (ContestRoleAssignmentPage, error) {
	items, err := s.ListContestRoles(ctx, actor, contestID)
	if err != nil {
		return ContestRoleAssignmentPage{}, err
	}
	available, err := s.roles.ListAvailableContestRoles(ctx)
	if err != nil {
		return ContestRoleAssignmentPage{}, err
	}
	return ContestRoleAssignmentPage{Items: items, Total: int64(len(items)), AvailableRoles: available}, nil
}

func (s *Service) GrantContestRole(ctx context.Context, actor auth.Actor, contestID int64, input ContestRoleGrantInput) (ContestRoleAssignment, error) {
	if s.roles == nil {
		return ContestRoleAssignment{}, apperror.ServiceUnavailable("contest role store unavailable")
	}
	contest, err := s.reader.getContest(ctx, contestID)
	if err != nil {
		return ContestRoleAssignment{}, err
	}
	actor, err = s.reader.actorWithContestRoles(ctx, actor, contestID)
	if err != nil {
		return ContestRoleAssignment{}, err
	}
	if err := requireContestManager(actor, contest); err != nil {
		return ContestRoleAssignment{}, err
	}
	if input.UserID <= 0 {
		return ContestRoleAssignment{}, apperror.BadRequest("contest.role_target_invalid", "contest role target is invalid")
	}
	role, err := auth.ParseRole(input.Role)
	if err != nil {
		return ContestRoleAssignment{}, apperror.BadRequest("contest.role_invalid", "invalid contest role")
	}
	return s.roles.GrantContestRole(ctx, contestID, input.UserID, role, actor.UserID, input.Reason)
}

func (s *Service) RevokeContestRole(ctx context.Context, actor auth.Actor, contestID, userID int64, roleValue string, input ContestRoleRevokeInput) error {
	if s.roles == nil {
		return apperror.ServiceUnavailable("contest role store unavailable")
	}
	contest, err := s.reader.getContest(ctx, contestID)
	if err != nil {
		return err
	}
	actor, err = s.reader.actorWithContestRoles(ctx, actor, contestID)
	if err != nil {
		return err
	}
	if err := requireContestManager(actor, contest); err != nil {
		return err
	}
	role, err := auth.ParseRole(roleValue)
	if err != nil {
		return apperror.BadRequest("contest.role_invalid", "invalid contest role")
	}
	if userID <= 0 {
		return apperror.BadRequest("contest.role_target_invalid", "contest role target is invalid")
	}
	return s.roles.RevokeContestRole(ctx, contestID, userID, role, actor.UserID, input.Reason)
}

func (s *Service) GenerateDueScoreSnapshots(ctx context.Context, limit int32) (ScoreSnapshotGenerationResult, error) {
	return s.scoreboard.GenerateDueScoreSnapshots(ctx, limit)
}

func requireContestWriter(actor auth.Actor, contest ContestRecord) error {
	return requireContestManager(actor, contest)
}

func requireContestCreator(actor auth.Actor) error {
	if !actor.Authenticated() {
		return apperror.Unauthorized("auth_required", "authentication required")
	}
	if authz.Authorize(authz.NewSubject(actor), authz.PermissionContestCreate) == nil {
		return nil
	}
	if authz.Authorize(authz.NewSubject(actor), authz.PermissionContestManageAll) == nil {
		return nil
	}
	return apperror.Forbidden("contest.not_allowed", "contest management permission required")
}

func requireContestManager(actor auth.Actor, contest ContestRecord) error {
	if !actor.Authenticated() {
		return apperror.Unauthorized("auth_required", "authentication required")
	}
	if canManageContest(actor, contest) {
		return nil
	}
	return apperror.Forbidden("contest.not_allowed", "contest access denied")
}

func requireContestJudge(actor auth.Actor, contest ContestRecord) error {
	if !actor.Authenticated() {
		return apperror.Unauthorized("auth_required", "authentication required")
	}
	if canManageContest(actor, contest) || authz.Authorize(authz.NewSubject(actor), authz.PermissionContestJudge) == nil {
		return nil
	}
	return apperror.Forbidden("contest.not_allowed", "contest judge permission required")
}

func canManageContest(actor auth.Actor, contest ContestRecord) bool {
	return actor.Authenticated() && (actor.UserID == contest.OwnerUserID || canManageAllContests(actor) || authz.Authorize(authz.NewSubject(actor), authz.PermissionContestManage) == nil)
}

func canViewContestResults(actor auth.Actor, contest ContestRecord) bool {
	return canManageContest(actor, contest) || authz.Authorize(authz.NewSubject(actor), authz.PermissionContestJudge) == nil
}

// Only draft and published are persisted. The phase is derived at the API boundary.
func (c ContestRecord) phase(now time.Time) string {
	if c.Status != StatusPublished || now.Before(c.StartAt) {
		return c.Status
	}
	if now.Before(c.EndAt) {
		return StatusRunning
	}
	return StatusEnded
}

func validText(value string, maxChars int) bool {
	return value != "" && utf8.ValidString(value) && !strings.ContainsRune(value, 0) && utf8.RuneCountInString(value) <= maxChars
}

func validateContest(c ContestRecord) error {
	if !validText(c.Title, 255) {
		return apperror.BadRequest("request.invalid", "title must contain 1 to 255 characters")
	}
	if c.Description != nil && (!utf8.ValidString(*c.Description) || strings.ContainsRune(*c.Description, 0)) {
		return apperror.BadRequest("request.invalid", "description is invalid")
	}
	if !validVisibility(c.Visibility) {
		return apperror.BadRequest("request.invalid", "visibility is invalid")
	}
	if c.Visibility == VisibilityPrivate && c.InviteCodeHash == "" {
		return apperror.BadRequest("contest.invite_code_required", "invite code is required for private contests")
	}
	if c.Status != StatusDraft && c.Status != StatusPublished {
		return apperror.BadRequest("request.invalid", "status must be draft or published")
	}
	if c.StartAt.IsZero() || c.EndAt.IsZero() || !c.StartAt.Before(c.EndAt) {
		return apperror.BadRequest("request.invalid", "start_at must be before end_at")
	}
	if c.FreezeAt.IsZero() || c.FreezeAt.Before(c.StartAt) || c.FreezeAt.After(c.EndAt) {
		return apperror.BadRequest("request.invalid", "freeze_at must be within contest window")
	}
	return nil
}

func contestProblems(contestID int64, inputs []ContestProblemInput) ([]ContestProblem, error) {
	labels := make(map[string]struct{}, len(inputs))
	problemIDs := make(map[int64]struct{}, len(inputs))
	out := make([]ContestProblem, 0, len(inputs))
	for i, input := range inputs {
		label := strings.TrimSpace(input.Label)
		if input.ProblemID <= 0 || !validText(label, 16) {
			return nil, apperror.BadRequest("request.invalid", "contest problem requires a positive problem_id and a label of 1 to 16 characters")
		}
		if _, ok := labels[label]; ok {
			return nil, apperror.Conflict("contest.problem_label_conflict", "contest problem label must be unique")
		}
		if _, ok := problemIDs[input.ProblemID]; ok {
			return nil, apperror.Conflict("contest.problem_conflict", "contest problem must be unique")
		}
		labels[label] = struct{}{}
		problemIDs[input.ProblemID] = struct{}{}
		out = append(out, ContestProblem{ContestID: contestID, ProblemID: input.ProblemID, Label: label, DisplayOrder: int32(i + 1)})
	}
	return out, nil
}

func hashInviteCode(code string) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

func validVisibility(value string) bool {
	return value == VisibilityPublic || value == VisibilityPrivate
}

func validStatus(value string) bool {
	switch value {
	case StatusDraft, StatusPublished, StatusRunning, StatusEnded:
		return true
	default:
		return false
	}
}
