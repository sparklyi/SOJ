package user

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/httpapi"
	"SOJ/internal/postgres/db"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
)

type RolePermissionStore interface {
	ListRoles(ctx context.Context) ([]RolePermissionView, error)
	Replace(ctx context.Context, role auth.Role, permissions []string, actorID int64, reason string) (RolePermissionView, error)
}

type PostgresRolePermissionStore struct {
	db RoleDB
}

func NewPostgresRolePermissionStore(database RoleDB) *PostgresRolePermissionStore {
	return &PostgresRolePermissionStore{db: database}
}

type PermissionMatrix struct {
	Permissions []PermissionSpecView `json:"permissions"`
	Roles       []RolePermissionView `json:"roles"`
}

type PermissionSpecView struct {
	Code      string `json:"code"`
	Scope     string `json:"scope"`
	Delegable bool   `json:"delegable"`
	Consumer  string `json:"consumer"`
}

type RolePermissionView struct {
	ID          int64    `json:"id"`
	Code        string   `json:"code"`
	DisplayName string   `json:"display_name"`
	Scope       string   `json:"scope"`
	IsSystem    bool     `json:"is_system"`
	Locked      bool     `json:"locked"`
	Permissions []string `json:"permissions"`
}

type AvailableGlobalRole struct {
	Code        string `json:"code"`
	DisplayName string `json:"display_name"`
}

type ReplaceRolePermissionsInput struct {
	// A missing/null field is distinct from the legal empty array.
	Permissions []string `json:"permissions"`
	Reason      string   `json:"reason"`
}

// Both user lists already require user.manage. Locked roles restrict matrix
// edits only, so grant options follow the same scope check as lockGlobalRole.
func (s *Service) availableGlobalRoles(ctx context.Context, actor auth.Actor) ([]AvailableGlobalRole, error) {
	if authorize(actor, authz.PermissionRoleGrant) != nil {
		return []AvailableGlobalRole{}, nil
	}
	if err := s.requireRolePermissionStore(); err != nil {
		return nil, err
	}
	roles, err := s.rolePermissions.ListRoles(ctx)
	if err != nil {
		return nil, err
	}
	available := make([]AvailableGlobalRole, 0, len(roles))
	for _, role := range roles {
		if role.Scope == string(authz.ScopeGlobal) {
			available = append(available, AvailableGlobalRole{Code: role.Code, DisplayName: role.DisplayName})
		}
	}
	slices.SortFunc(available, func(a, b AvailableGlobalRole) int {
		return strings.Compare(a.Code, b.Code)
	})
	return available, nil
}

func (s *Service) RolePermissionMatrix(ctx context.Context, actor auth.Actor) (PermissionMatrix, error) {
	if err := authorize(actor, authz.PermissionRolePermissionManage); err != nil {
		return PermissionMatrix{}, err
	}
	if err := s.requireRolePermissionStore(); err != nil {
		return PermissionMatrix{}, err
	}
	roles, err := s.rolePermissions.ListRoles(ctx)
	if err != nil {
		return PermissionMatrix{}, err
	}
	specs := authz.Catalog()
	matrix := PermissionMatrix{Roles: roles, Permissions: make([]PermissionSpecView, 0, len(specs))}
	for _, spec := range specs {
		matrix.Permissions = append(matrix.Permissions, PermissionSpecView{
			Code: string(spec.Code), Scope: string(spec.Scope), Delegable: spec.Delegable, Consumer: spec.Consumer,
		})
	}
	return matrix, nil
}

func (s *Service) ReplaceRolePermissions(ctx context.Context, actor auth.Actor, roleValue string, input ReplaceRolePermissionsInput) (RolePermissionView, error) {
	if err := authorize(actor, authz.PermissionRolePermissionManage); err != nil {
		return RolePermissionView{}, err
	}
	if input.Permissions == nil {
		return RolePermissionView{}, apperror.BadRequest("role.permissions_required", "permissions is required")
	}
	role, err := auth.ParseRole(roleValue)
	if err != nil {
		return RolePermissionView{}, apperror.NotFound("role.not_found", "role not found")
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" || !validTextLength(reason, 500) {
		return RolePermissionView{}, apperror.BadRequest("role.permission_reason_required", "reason must contain 1 to 500 characters")
	}
	if err := s.requireRolePermissionStore(); err != nil {
		return RolePermissionView{}, err
	}
	return s.rolePermissions.Replace(ctx, role, input.Permissions, actor.UserID, reason)
}

func (s *PostgresRolePermissionStore) ListRoles(ctx context.Context) ([]RolePermissionView, error) {
	rows, err := db.New(s.db).ListRolesWithPermissions(ctx)
	if err != nil {
		return nil, err
	}
	roles := make([]RolePermissionView, 0)
	for len(rows) > 0 {
		role := rows[0].Role
		codes := make([]string, 0)
		for len(rows) > 0 && rows[0].Role.ID == role.ID {
			if p := rows[0].PermissionCode; p.Valid {
				codes = append(codes, p.String)
			}
			rows = rows[1:]
		}
		view, err := newRolePermissionView(role, codes)
		if err != nil {
			return nil, err
		}
		roles = append(roles, view)
	}
	return roles, nil
}

// A full-set replacement would also remove existing non-delegable permissions.
// Protect such roles based on their actual grants, independently of code or is_system.
func newRolePermissionView(role db.Role, codes []string) (RolePermissionView, error) {
	if _, err := auth.ParseRole(role.Code); err != nil {
		return RolePermissionView{}, err
	}
	var scope authz.PermissionScope
	switch role.Scope {
	case globalScope:
		scope = authz.ScopeGlobal
	case contestScope:
		scope = authz.ScopeContest
	default:
		return RolePermissionView{}, ErrRoleScope
	}
	view := RolePermissionView{
		ID: role.ID, Code: role.Code, DisplayName: role.DisplayName, IsSystem: role.IsSystem,
		Scope: string(scope), Permissions: append([]string{}, codes...),
	}
	for _, code := range codes {
		spec, ok := authz.Lookup(authz.Permission(code))
		if !ok || spec.Scope != scope {
			return RolePermissionView{}, fmt.Errorf("invalid permission assignment for role %d", role.ID)
		}
		if !spec.Delegable {
			view.Locked = true
		}
	}
	slices.Sort(view.Permissions)
	return view, nil
}

func normalizeRolePermissions(scope string, codes []string) ([]string, error) {
	permissions := make([]string, 0, len(codes))
	for _, code := range codes {
		spec, ok := authz.Lookup(authz.Permission(code))
		if !ok {
			return nil, apperror.BadRequest("role.permission_invalid", "unknown permission")
		}
		if !spec.Delegable {
			return nil, apperror.BadRequest("role.permission_not_delegable", "permission cannot be delegated")
		}
		if string(spec.Scope) != scope {
			return nil, apperror.BadRequest("role.permission_scope_mismatch", "permission scope does not match the role")
		}
		permissions = append(permissions, code)
	}
	slices.Sort(permissions)
	return slices.Compact(permissions), nil
}

// Read the role, its scope and current grants under the same row lock used by
// assignment changes. Repeated PUTs have no write or audit side effects.
func (s *PostgresRolePermissionStore) Replace(ctx context.Context, code auth.Role, permissions []string, actorID int64, reason string) (RolePermissionView, error) {
	var view RolePermissionView
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		q := db.New(tx)
		role, err := q.LockUserRoleByCode(ctx, string(code))
		if errors.Is(err, pgx.ErrNoRows) {
			return apperror.NotFound("role.not_found", "role not found")
		}
		if err != nil {
			return err
		}
		codes, err := q.ListRolePermissionCodes(ctx, role.ID)
		if err != nil {
			return err
		}
		view, err = newRolePermissionView(role, codes)
		if err != nil {
			return err
		}
		if view.Locked {
			return apperror.Conflict("role.locked", "this role holds non-delegable permissions")
		}
		next, err := normalizeRolePermissions(view.Scope, permissions)
		if err != nil {
			return err
		}
		if slices.Equal(view.Permissions, next) {
			return nil
		}
		if err := q.ClearRolePermissions(ctx, role.ID); err != nil {
			return err
		}
		if len(next) > 0 {
			if err := q.AddRolePermissions(ctx, db.AddRolePermissionsParams{RoleID: role.ID, Codes: next}); err != nil {
				return err
			}
		}
		before := view.Permissions
		view.Permissions = next
		return audit.Insert(ctx, tx, audit.Event{
			ActorUserID: actorID, Action: audit.ActionRolePermissionsUpdated,
			ObjectType: audit.ObjectRole, ObjectID: role.ID, Reason: reason,
			Metadata:           map[string]string{"role": role.Code},
			AddedPermissions:   permissionDifference(next, before),
			RemovedPermissions: permissionDifference(before, next),
		})
	})
	if err != nil {
		return RolePermissionView{}, err
	}
	return view, nil
}

func permissionDifference(a, b []string) []string {
	diff := make([]string, 0, len(a))
	for _, code := range a {
		if !slices.Contains(b, code) {
			diff = append(diff, code)
		}
	}
	return diff
}

func (h *Handler) RolePermissionMatrix(c *gin.Context) {
	matrix, err := h.service.RolePermissionMatrix(c.Request.Context(), actorFromGin(c))
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, matrix)
}

func (h *Handler) ReplaceRolePermissions(c *gin.Context) {
	var input ReplaceRolePermissionsInput
	if !bindJSON(c, &input) {
		return
	}
	view, err := h.service.ReplaceRolePermissions(c.Request.Context(), actorFromGin(c), c.Param("role"), input)
	if err != nil {
		httpapi.Error(c, err)
		return
	}
	httpapi.OK(c, view)
}
