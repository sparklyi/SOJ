package contest

import (
	"context"
	"math"
	"slices"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
)

type contestClock interface {
	ContestTime(context.Context) (time.Time, error)
}

type registrationReader interface {
	GetRegistration(context.Context, int64, int64) (ContestRegistration, error)
}

type contestReaderStore interface {
	registrationReader
	contestProblemReader
	GetContest(context.Context, int64) (ContestRecord, error)
	GetContestForResultVisibility(context.Context, int64) (ContestRecord, error)
	ListContests(context.Context, ListContestFilter) ([]ContestRecord, int64, error)
	ListContestsByCursor(context.Context, ListContestFilter) ([]ContestRecord, error)
	HasContestProblem(context.Context, int64, int64) (bool, error)
}

// ContestReader serves contest catalog and access-controlled read workflows.
type ContestReader struct {
	store contestReaderStore
	roles ContestRoleStore
	now   func(context.Context) (time.Time, error)
}

// NewContestReader builds a contest reader with its read store and clock.
func NewContestReader(store contestReaderStore, now func() time.Time, roleStore ...ContestRoleStore) *ContestReader {
	if store == nil {
		panic("contest reader store is required")
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	var roles ContestRoleStore
	if len(roleStore) > 0 {
		roles = roleStore[0]
	}
	// PostgreSQL timestamps submissions and verdicts. Its clock also owns
	// visibility and schedule decisions, including when the API host drifts.
	readTime := func(context.Context) (time.Time, error) { return now().UTC(), nil }
	if clock, ok := store.(contestClock); ok {
		readTime = clock.ContestTime
	}
	return &ContestReader{store: store, roles: roles, now: readTime}
}

// GetContest returns a contest after applying viewer access and frontend fields.
func (r *ContestReader) GetContest(ctx context.Context, actor auth.Actor, id int64) (ContestRecord, error) {
	// 站点策略：比赛内容（含详情）一律要求登录，匿名访客只保留首页的站级统计。
	if !actor.Authenticated() {
		return ContestRecord{}, apperror.Unauthorized("auth.required", "authentication required")
	}
	record, err := r.getContest(ctx, id)
	if err != nil {
		return ContestRecord{}, err
	}
	if err := r.canReadContest(ctx, actor, record); err != nil {
		return ContestRecord{}, err
	}
	now, err := r.now(ctx)
	if err != nil {
		return ContestRecord{}, err
	}
	return r.withFrontendContract(ctx, actor, record, now)
}

// ListContests returns a page of contests visible to the actor.
func (r *ContestReader) ListContests(ctx context.Context, actor auth.Actor, filter ListContestFilter) (ContestList, error) {
	if !actor.Authenticated() {
		return ContestList{}, apperror.Unauthorized("auth.required", "authentication required")
	}
	if filter.Page <= 0 {
		filter.Page = 1
	}
	if filter.PageSize <= 0 || filter.PageSize > 100 {
		filter.PageSize = 20
	}
	offset := int64(filter.Page-1) * int64(filter.PageSize)
	if offset > math.MaxInt32 {
		return ContestList{}, apperror.BadRequest("request.invalid", "page offset is too large")
	}
	if err := r.prepareFilter(ctx, actor, &filter); err != nil {
		return ContestList{}, err
	}
	filter.Limit = filter.PageSize
	filter.Offset = int32(offset)
	items, total, err := r.store.ListContests(ctx, filter)
	if err != nil {
		return ContestList{}, err
	}
	for i := range items {
		withProblems, err := r.withFrontendContract(ctx, actor, items[i], filter.asOf)
		if err != nil {
			return ContestList{}, err
		}
		items[i] = withProblems
	}
	return ContestList{Items: items, Total: total, Page: filter.Page, PageSize: filter.PageSize}, nil
}

// ListContestsByCursor returns a cursor page of contests visible to the actor.
func (r *ContestReader) ListContestsByCursor(ctx context.Context, actor auth.Actor, filter ListContestFilter) (ContestCursorPage, error) {
	if !actor.Authenticated() {
		return ContestCursorPage{}, apperror.Unauthorized("auth.required", "authentication required")
	}
	if filter.PageSize <= 0 || filter.PageSize > 100 {
		filter.PageSize = 20
	}
	if err := r.prepareFilter(ctx, actor, &filter); err != nil {
		return ContestCursorPage{}, err
	}
	limit := filter.PageSize
	cursor := ContestCursor{
		StartAt: time.Date(9999, time.December, 31, 23, 59, 59, 999999999, time.UTC),
		ID:      1<<63 - 1,
	}
	if filter.Cursor != nil {
		if filter.Cursor.ID <= 0 || filter.Cursor.StartAt.IsZero() {
			return ContestCursorPage{}, apperror.BadRequest("invalid_cursor", "cursor is invalid")
		}
		cursor = ContestCursor{StartAt: filter.Cursor.StartAt.UTC(), ID: filter.Cursor.ID}
	}
	filter.Cursor = &cursor
	filter.Limit = limit + 1
	filter.Offset = 0
	items, err := r.store.ListContestsByCursor(ctx, filter)
	if err != nil {
		return ContestCursorPage{}, err
	}
	hasMore := len(items) > int(limit)
	if hasMore {
		items = items[:limit]
	}
	for i := range items {
		withProblems, err := r.withFrontendContract(ctx, actor, items[i], filter.asOf)
		if err != nil {
			return ContestCursorPage{}, err
		}
		items[i] = withProblems
	}
	page := ContestCursorPage{Items: items}
	if hasMore {
		last := items[len(items)-1]
		page.NextCursor = &ContestCursor{StartAt: last.StartAt, ID: last.ID}
	}
	return page, nil
}

func (r *ContestReader) getContest(ctx context.Context, id int64) (ContestRecord, error) {
	return r.store.GetContest(ctx, id)
}

type contestProblemReader interface {
	ListContestProblems(context.Context, int64) ([]ContestProblem, error)
}

func isContestStaff(actor auth.Actor, contest ContestRecord) bool {
	return canViewContestResults(actor, contest) || authz.Authorize(authz.NewSubject(actor), authz.PermissionContestRead) == nil
}

// Even without titles, public problem IDs reveal the tasks before the start.
// Scope the actor to this contest before calling from the catalog or scoreboard.
func visibleContestProblems(ctx context.Context, store contestProblemReader, actor auth.Actor, contest ContestRecord, now time.Time) ([]ContestProblem, error) {
	if (contest.Status != StatusPublished || now.Before(contest.StartAt)) && !isContestStaff(actor, contest) {
		return []ContestProblem{}, nil
	}
	return store.ListContestProblems(ctx, contest.ID)
}

func (r *ContestReader) prepareFilter(ctx context.Context, actor auth.Actor, filter *ListContestFilter) error {
	if filter.Status != "" && !validStatus(filter.Status) || filter.Visibility != "" && !validVisibility(filter.Visibility) {
		return apperror.BadRequest("request.invalid", "invalid contest status or visibility")
	}
	now, err := r.now(ctx)
	if err != nil {
		return err
	}
	filter.asOf = now
	filter.IncludePrivate = canManageAllContests(actor)
	filter.VisibleToUserID = actor.UserID
	filter.VisibleToContestIDs = nil
	if !filter.IncludePrivate && r.roles != nil {
		ids, err := r.roles.ListContestIDs(ctx, actor.UserID)
		if err != nil {
			return err
		}
		filter.VisibleToContestIDs = ids
	}
	return nil
}

func isRegistered(ctx context.Context, store registrationReader, contestID, userID int64) (bool, error) {
	registration, err := store.GetRegistration(ctx, contestID, userID)
	if appErr, ok := apperror.From(err); ok && appErr.Code == "contest.registration_not_found" {
		return false, nil
	}
	return err == nil && registration.ContestID == contestID && registration.UserID == userID, err
}

func (r *ContestReader) withFrontendContract(ctx context.Context, actor auth.Actor, record ContestRecord, now time.Time) (ContestRecord, error) {
	var err error
	record.Registered, err = isRegistered(ctx, r.store, record.ID, actor.UserID)
	if err != nil {
		return ContestRecord{}, err
	}
	record.CurrentUserRoles = []auth.Role{}
	record.CurrentUserPermissions = []authz.Permission{}
	if r.roles != nil {
		access, err := r.roles.ListContestAccess(ctx, record.ID, actor.UserID)
		if err != nil {
			return ContestRecord{}, err
		}
		if access.Roles != nil {
			record.CurrentUserRoles = access.Roles
		}
		if access.Permissions != nil {
			record.CurrentUserPermissions = access.Permissions
		}
	}
	actor = withoutContestPermissions(actor)
	actor.Permissions = append(actor.Permissions, record.CurrentUserPermissions...)
	record.Problems, err = visibleContestProblems(ctx, r.store, actor, record, now)
	if err != nil {
		return ContestRecord{}, err
	}
	record.Status = record.phase(now)
	return record, nil
}

func canManageAllContests(actor auth.Actor) bool {
	return authz.Authorize(authz.NewSubject(actor), authz.PermissionContestManageAll) == nil
}

func (r *ContestReader) canReadContest(ctx context.Context, actor auth.Actor, contest ContestRecord) error {
	scoped, err := r.actorWithContestRoles(ctx, actor, contest.ID)
	if err != nil {
		return err
	}
	return canReadContestAs(ctx, r.store, scoped, contest)
}

func canReadContestAs(ctx context.Context, store registrationReader, actor auth.Actor, contest ContestRecord) error {
	if contest.Status == StatusPublished && contest.Visibility == VisibilityPublic {
		return nil
	}
	if !actor.Authenticated() {
		return apperror.Unauthorized("auth_required", "authentication required")
	}
	if canManageAllContests(actor) || actor.UserID == contest.OwnerUserID || authz.Authorize(authz.NewSubject(actor), authz.PermissionContestRead) == nil {
		return nil
	}
	if contest.Status == StatusPublished {
		registered, err := isRegistered(ctx, store, contest.ID, actor.UserID)
		if err != nil {
			return err
		}
		if registered {
			return nil
		}
	}
	return apperror.Forbidden("contest.not_allowed", "contest access denied")
}

// Never retain another contest's permissions or mutate the request actor's slices.
func withoutContestPermissions(actor auth.Actor) auth.Actor {
	actor.Permissions = slices.DeleteFunc(slices.Clone(actor.Permissions), func(permission auth.Permission) bool {
		return permission == authz.PermissionContestRead || permission == authz.PermissionContestManage || permission == authz.PermissionContestJudge
	})
	return actor
}

func (r *ContestReader) actorWithContestRoles(ctx context.Context, actor auth.Actor, contestID int64) (auth.Actor, error) {
	actor = withoutContestPermissions(actor)
	if !actor.Authenticated() || contestID <= 0 || r.roles == nil {
		return actor, nil
	}
	access, err := r.roles.ListContestAccess(ctx, contestID, actor.UserID)
	if err != nil {
		return auth.Actor{}, err
	}
	actor.Permissions = append(actor.Permissions, access.Permissions...)
	return actor, nil
}
