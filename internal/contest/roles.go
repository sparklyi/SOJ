package contest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type ContestRoleAssignment struct {
	ID              int64     `json:"id"`
	ContestID       int64     `json:"contest_id"`
	UserID          int64     `json:"user_id"`
	Username        string    `json:"username,omitempty"`
	Role            auth.Role `json:"role"`
	GrantedByUserID *int64    `json:"granted_by_user_id,omitempty"`
	GrantedAt       time.Time `json:"granted_at"`
}

type AvailableContestRole struct {
	Code        string `json:"code"`
	DisplayName string `json:"display_name"`
}

type ContestRoleGrantInput struct {
	UserID int64  `json:"user_id"`
	Role   string `json:"role"`
	Reason string `json:"reason"`
}

type ContestRoleRevokeInput struct {
	Reason string `json:"reason"`
}

// ContestAccess is the scoped authorization state for one contest: the roles a
// user holds there and the permissions those roles currently grant. Like the
// global resolver, it reads role_permissions so matrix edits take effect on the
// next request.
type ContestAccess struct {
	Roles       []auth.Role
	Permissions []authz.Permission
}

type ContestRoleStore interface {
	ListAvailableContestRoles(context.Context) ([]AvailableContestRole, error)
	ListContestIDs(context.Context, int64) ([]int64, error)
	ListContestAccess(context.Context, int64, int64) (ContestAccess, error)
	ListContestRoleAssignments(context.Context, int64) ([]ContestRoleAssignment, error)
	GrantContestRole(context.Context, int64, int64, auth.Role, int64, string) (ContestRoleAssignment, error)
	RevokeContestRole(context.Context, int64, int64, auth.Role, int64, string) error
}

type contestRoleDB interface {
	db.DBTX
	Begin(context.Context) (pgx.Tx, error)
}

type PostgresContestRoleStore struct {
	db contestRoleDB
}

func NewPostgresContestRoleStore(database contestRoleDB) *PostgresContestRoleStore {
	return &PostgresContestRoleStore{db: database}
}

func (r *PostgresContestRoleStore) ListAvailableContestRoles(ctx context.Context) ([]AvailableContestRole, error) {
	rows, err := db.New(r.db).ListAvailableContestRoles(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]AvailableContestRole, len(rows))
	for i, row := range rows {
		out[i] = AvailableContestRole(row)
	}
	return out, nil
}

func (r *PostgresContestRoleStore) ListContestIDs(ctx context.Context, userID int64) ([]int64, error) {
	return db.New(r.db).ListReadableContestIDs(ctx, userID)
}

func (r *PostgresContestRoleStore) ListContestAccess(ctx context.Context, contestID, userID int64) (ContestAccess, error) {
	rows, err := db.New(r.db).ListContestRolePermissions(ctx, db.ListContestRolePermissionsParams{
		ContestID: int8ValuePtr(contestID), UserID: userID,
	})
	if err != nil {
		return ContestAccess{}, err
	}
	access := ContestAccess{Roles: []auth.Role{}, Permissions: []authz.Permission{}}
	for _, row := range rows {
		role, err := auth.ParseRole(row.Code)
		if err != nil {
			return ContestAccess{}, err
		}
		if len(access.Roles) == 0 || access.Roles[len(access.Roles)-1] != role {
			access.Roles = append(access.Roles, role)
		}
		if !row.PermissionCode.Valid {
			continue
		}
		spec, ok := authz.Lookup(authz.Permission(row.PermissionCode.String))
		if !ok || spec.Scope != authz.ScopeContest {
			return ContestAccess{}, fmt.Errorf("invalid permission for contest role %q", row.Code)
		}
		access.Permissions = append(access.Permissions, spec.Code)
	}
	slices.Sort(access.Permissions)
	access.Permissions = slices.Compact(access.Permissions)
	return access, nil
}

func (r *PostgresContestRoleStore) ListContestRoleAssignments(ctx context.Context, contestID int64) ([]ContestRoleAssignment, error) {
	rows, err := db.New(r.db).ListContestRoleAssignments(ctx, int8ValuePtr(contestID))
	if err != nil {
		return nil, err
	}
	assignments := make([]ContestRoleAssignment, 0, len(rows))
	for _, row := range rows {
		role, err := auth.ParseRole(row.Code)
		if err != nil {
			return nil, err
		}
		assignments = append(assignments, ContestRoleAssignment{
			ID: row.ID, ContestID: row.ContestID.Int64, UserID: row.UserID, Username: row.Username, Role: role,
			GrantedByUserID: int8FromDB(row.GrantedByUserID), GrantedAt: row.GrantedAt.Time,
		})
	}
	return assignments, nil
}

func (r *PostgresContestRoleStore) GrantContestRole(ctx context.Context, contestID, userID int64, role auth.Role, grantedBy int64, reason string) (ContestRoleAssignment, error) {
	return r.changeRole(ctx, contestID, userID, role, grantedBy, reason, audit.ActionContestRoleGranted)
}

func (r *PostgresContestRoleStore) RevokeContestRole(ctx context.Context, contestID, userID int64, role auth.Role, revokedBy int64, reason string) error {
	_, err := r.changeRole(ctx, contestID, userID, role, revokedBy, reason, audit.ActionContestRoleRevoked)
	return err
}

// Lock the role before checking scope so an edit cannot race an assignment.
func (r *PostgresContestRoleStore) changeRole(ctx context.Context, contestID, userID int64, role auth.Role, actorID int64, reason string, action audit.Action) (ContestRoleAssignment, error) {
	if contestID <= 0 || userID <= 0 || actorID <= 0 {
		return ContestRoleAssignment{}, apperror.BadRequest("contest.role_target_invalid", "contest role target is invalid")
	}
	reason = strings.TrimSpace(reason)
	if !validText(reason, 500) {
		return ContestRoleAssignment{}, apperror.BadRequest("contest.role_reason_required", "contest role reason must contain 1 to 500 characters")
	}
	var assignment ContestRoleAssignment
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		q := db.New(tx)
		locked, err := q.LockContestRole(ctx, string(role))
		if errors.Is(err, pgx.ErrNoRows) || err == nil && locked.Scope != 2 {
			return apperror.BadRequest("contest.role_invalid", "invalid contest role")
		}
		if err != nil {
			return err
		}
		if action == audit.ActionContestRoleGranted {
			row, err := q.AssignContestRole(ctx, db.AssignContestRoleParams{
				ContestID: contestID, UserID: userID, RoleID: locked.ID, GrantedByUserID: actorID,
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return apperror.NotFound("contest.role_target_not_found", "contest or user not found")
			}
			if err != nil {
				return mapContestRoleDBError(err)
			}
			assignment = ContestRoleAssignment{
				ID: row.ID, ContestID: contestID, UserID: userID, Role: role,
				GrantedByUserID: int8FromDB(row.GrantedByUserID), GrantedAt: row.GrantedAt.Time,
			}
		} else {
			n, err := q.RemoveContestRole(ctx, db.RemoveContestRoleParams{
				ContestID: int8ValuePtr(contestID), UserID: userID, RoleID: locked.ID,
			})
			if err != nil {
				return err
			}
			if n == 0 {
				return apperror.NotFound("contest.role_not_found", "contest role assignment not found")
			}
		}
		return audit.Insert(ctx, tx, audit.Event{
			ActorUserID: actorID, Action: action, ObjectType: audit.ObjectContest, ObjectID: contestID,
			Reason: reason, Metadata: map[string]string{"user_id": strconv.FormatInt(userID, 10), "role": string(role)},
		})
	})
	if err != nil {
		return ContestRoleAssignment{}, err
	}
	return assignment, nil
}

func mapContestRoleDBError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "23505":
			return apperror.Conflict("contest.role_exists", "contest role is already assigned")
		case "23503":
			return apperror.NotFound("contest.role_target_not_found", "contest or user not found")
		}
	}
	return err
}
