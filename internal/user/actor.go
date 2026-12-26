package user

import (
	"context"
	"fmt"
	"slices"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/postgres/db"

	"github.com/jackc/pgx/v5/pgtype"
)

type ActorState struct {
	Status      string
	Roles       []auth.Role
	Permissions []authz.Permission
}

type ActorResolver interface {
	ResolveActor(ctx context.Context, userID int64) (ActorState, error)
}

// ResolveActor reads current account state and global access in one snapshot.
// Contest-scoped permissions are resolved separately for one contest at a time.
func (r *PostgresRoleRepository) ResolveActor(ctx context.Context, userID int64) (ActorState, error) {
	if userID <= 0 {
		return ActorState{}, ErrNotFound
	}
	rows, err := db.New(r.db).ListGlobalUserAccess(ctx, []int64{userID})
	if err != nil {
		return ActorState{}, err
	}
	if len(rows) == 0 {
		return ActorState{}, ErrNotFound
	}
	status, err := accountStatus(rows[0].Status, rows[0].DeletedAt.Valid)
	if err != nil || status != StatusActive {
		return ActorState{Status: status}, err
	}
	access, err := globalAccess(rows)
	if err != nil {
		return ActorState{}, err
	}
	return ActorState{Status: status, Roles: access.Roles, Permissions: access.Permissions}, nil
}

type Access struct {
	Roles       []auth.Role
	Permissions []authz.Permission
}

func (r *PostgresRoleRepository) ListAccess(ctx context.Context, userID int64) (Access, error) {
	state, err := r.ResolveActor(ctx, userID)
	if err != nil {
		return Access{}, err
	}
	if state.Status != StatusActive {
		return Access{}, ErrNotFound
	}
	return Access{Roles: state.Roles, Permissions: state.Permissions}, nil
}

// The admin list includes assigned roles for disabled accounts too.
func (r *PostgresRoleRepository) ListAccessForUsers(ctx context.Context, userIDs []int64) (map[int64]Access, error) {
	result := make(map[int64]Access, len(userIDs))
	if len(userIDs) == 0 {
		return result, nil
	}
	rows, err := db.New(r.db).ListGlobalUserAccess(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	for len(rows) > 0 {
		id := rows[0].ID
		n := 1
		for n < len(rows) && rows[n].ID == id {
			n++
		}
		access, err := globalAccess(rows[:n])
		if err != nil {
			return nil, err
		}
		result[id] = access
		rows = rows[n:]
	}
	return result, nil
}

func globalAccess(rows []db.ListGlobalUserAccessRow) (Access, error) {
	var a accessAccumulator
	for _, row := range rows {
		if err := a.add(row.RoleCode, row.PermissionCode); err != nil {
			return Access{}, err
		}
	}
	return a.access(), nil
}

// Rows are grouped by role. A role with no permission rows grants nothing.
type accessAccumulator struct {
	roles       []auth.Role
	permissions []authz.Permission
}

func (a *accessAccumulator) add(roleCode, permissionCode pgtype.Text) error {
	if roleCode.Valid {
		role, err := auth.ParseRole(roleCode.String)
		if err != nil {
			return fmt.Errorf("invalid role assignment: %w", err)
		}
		if len(a.roles) == 0 || a.roles[len(a.roles)-1] != role {
			a.roles = append(a.roles, role)
		}
	}
	if permissionCode.Valid {
		spec, ok := authz.Lookup(authz.Permission(permissionCode.String))
		if !roleCode.Valid || !ok || spec.Scope != authz.ScopeGlobal {
			return fmt.Errorf("invalid permission assignment %q", permissionCode.String)
		}
		a.permissions = append(a.permissions, spec.Code)
	}
	return nil
}

func (a accessAccumulator) access() Access {
	slices.Sort(a.permissions)
	return Access{Roles: a.roles, Permissions: slices.Compact(a.permissions)}
}
