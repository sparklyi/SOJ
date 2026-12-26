package user

import (
	"context"
	"errors"
	"strings"
	"time"

	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var (
	ErrLastRoot      = errors.New("cannot remove the last active root")
	ErrProtectedRole = errors.New("role is protected")
	ErrRoleScope     = errors.New("role scope mismatch")
)

const (
	globalScope  int16 = 1
	contestScope int16 = 2
)

type RoleAssignment struct {
	ID              int64     `json:"id"`
	UserID          int64     `json:"user_id"`
	Role            auth.Role `json:"role"`
	GrantedByUserID *int64    `json:"granted_by_user_id,omitempty"`
	GrantedAt       time.Time `json:"granted_at"`
}

type RoleStore interface {
	ListAccess(context.Context, int64) (Access, error)
	ListAccessForUsers(context.Context, []int64) (map[int64]Access, error)
	GrantRole(context.Context, int64, auth.Role, int64, string) (RoleAssignment, error)
	RevokeRole(context.Context, int64, auth.Role, int64, string) error
}

type RoleDB interface {
	db.DBTX
	Begin(context.Context) (pgx.Tx, error)
}

type PostgresRoleRepository struct {
	db RoleDB
}

func NewPostgresRoleRepository(database RoleDB) *PostgresRoleRepository {
	return &PostgresRoleRepository{db: database}
}

func lockGlobalRole(ctx context.Context, q *db.Queries, code auth.Role) (db.Role, error) {
	role, err := q.LockUserRoleByCode(ctx, string(code))
	if err != nil {
		return db.Role{}, mapDBError(err)
	}
	if role.Scope != globalScope {
		return db.Role{}, ErrRoleScope
	}
	return role, nil
}

func (r *PostgresRoleRepository) GrantRole(ctx context.Context, userID int64, code auth.Role, actorID int64, reason string) (RoleAssignment, error) {
	if userID <= 0 || actorID <= 0 {
		return RoleAssignment{}, ErrNotFound
	}
	var assignment RoleAssignment
	err := pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		var err error
		assignment, err = grantGlobalRole(ctx, tx, userID, code, actorID, reason)
		return err
	})
	if err != nil {
		return RoleAssignment{}, err
	}
	return assignment, nil
}

// Registration calls this inside the user creation transaction with no operator.
func grantGlobalRole(ctx context.Context, tx pgx.Tx, userID int64, code auth.Role, actorID int64, reason string) (RoleAssignment, error) {
	q := db.New(tx)
	role, err := lockGlobalRole(ctx, q, code)
	if err != nil {
		return RoleAssignment{}, err
	}
	row, err := q.GrantGlobalRole(ctx, db.GrantGlobalRoleParams{
		UserID: userID, RoleID: role.ID,
		GrantedByUserID: pgtype.Int8{Int64: actorID, Valid: actorID > 0},
	})
	if err != nil {
		return RoleAssignment{}, mapDBError(err)
	}
	if err := auditRoleChange(ctx, tx, audit.ActionUserRoleGranted, userID, code, actorID, reason); err != nil {
		return RoleAssignment{}, err
	}
	assignment := RoleAssignment{ID: row.ID, UserID: row.UserID, Role: code, GrantedAt: row.GrantedAt.Time}
	if row.GrantedByUserID.Valid {
		assignment.GrantedByUserID = &row.GrantedByUserID.Int64
	}
	return assignment, nil
}

func (r *PostgresRoleRepository) RevokeRole(ctx context.Context, userID int64, code auth.Role, actorID int64, reason string) error {
	if userID <= 0 || actorID <= 0 {
		return ErrNotFound
	}
	return pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		q := db.New(tx)
		role, err := lockGlobalRole(ctx, q, code)
		if err != nil {
			return err
		}
		if code == auth.RoleUser {
			return ErrProtectedRole
		}
		if code == auth.RoleRoot {
			if err := ensureActiveRootRemains(ctx, q, role.ID, userID); err != nil {
				return err
			}
		}
		n, err := q.RevokeGlobalRole(ctx, db.RevokeGlobalRoleParams{UserID: userID, RoleID: role.ID})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return auditRoleChange(ctx, tx, audit.ActionUserRoleRevoked, userID, code, actorID, reason)
	})
}

// The caller locks the root role row before this separate read. Account
// disables, deletes and assignment removals thus observe each other's commits.
func ensureActiveRootRemains(ctx context.Context, q *db.Queries, roleID, userID int64) error {
	only, err := q.IsOnlyActiveRoleHolder(ctx, db.IsOnlyActiveRoleHolderParams{RoleID: roleID, UserID: userID})
	if err != nil {
		return err
	}
	if only.Bool {
		return ErrLastRoot
	}
	return nil
}

func auditRoleChange(ctx context.Context, tx pgx.Tx, action audit.Action, userID int64, role auth.Role, actorID int64, reason string) error {
	return audit.Insert(ctx, tx, audit.Event{
		ActorUserID: actorID, Action: action, ObjectType: audit.ObjectUser, ObjectID: userID,
		Reason: strings.TrimSpace(reason), Metadata: map[string]string{"role": string(role)},
	})
}
