package user

import (
	"context"
	"errors"
	"net/mail"
	"strings"
	"time"
	"unicode/utf8"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
)

const (
	StatusActive   = "active"
	StatusDisabled = "disabled"
	StatusDeleted  = "deleted"
)

type User struct {
	ID          int64              `json:"id"`
	Email       string             `json:"email"`
	Username    string             `json:"username"`
	Bio         string             `json:"bio,omitempty"`
	Roles       []auth.Role        `json:"roles"`
	Permissions []authz.Permission `json:"permissions"`
	Status      string             `json:"status"`
	CreatedAt   time.Time          `json:"created_at,omitempty"`
	UpdatedAt   time.Time          `json:"updated_at,omitempty"`
}

type RegisterInput struct {
	Email    string `json:"email" binding:"required"`
	Username string `json:"username" binding:"required"`
	Password string `json:"password" binding:"required"`
}

type LoginInput struct {
	Email    string `json:"email" binding:"required"`
	Password string `json:"password" binding:"required"`
}

type ListUsersInput struct {
	Status   string
	Keyword  string
	Page     int32
	PageSize int32
	Cursor   *UserCursor
}

type UserCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        int64     `json:"id"`
}

type UpdateUserInput struct {
	Username *string `json:"username"`
	Bio      *string `json:"bio"`
	Status   *string `json:"status"`
}

type AuthResponse struct {
	User        User   `json:"user"`
	AccessToken string `json:"access_token"`
	ExpiresIn   int64  `json:"expires_in"`
}

type UserList struct {
	AvailableRoles []AvailableGlobalRole `json:"available_roles"`
	Items          []User                `json:"items"`
	Total          int64                 `json:"total"`
	Page           int32                 `json:"page"`
	PageSize       int32                 `json:"page_size"`
}

type UserCursorPage struct {
	AvailableRoles []AvailableGlobalRole `json:"available_roles"`
	Items          []User                `json:"items"`
	NextCursor     *UserCursor           `json:"next_cursor,omitempty"`
}

type Repository interface {
	CreateUser(ctx context.Context, email, passwordHash, username string) (User, error)
	GetUserByEmail(ctx context.Context, email string) (UserWithPassword, error)
	GetUserByID(ctx context.Context, id int64) (User, error)
	ListUsers(ctx context.Context, input ListUsersInput) ([]User, int64, error)
	ListUsersByCursor(ctx context.Context, input ListUsersInput) ([]User, error)
	UpdateUser(ctx context.Context, id int64, input UpdateUserInput, actorID int64) (User, error)
}

type GrantRoleInput struct {
	Role   string `json:"role" binding:"required"`
	Reason string `json:"reason" binding:"required"`
}

type RevokeRoleInput struct {
	Reason string `json:"reason" binding:"required"`
}

type UserWithPassword struct {
	User
	PasswordHash string `json:"-"`
}

type Service struct {
	repo            Repository
	roles           RoleStore
	rolePermissions RolePermissionStore
	jwt             *auth.JWTManager
}

func NewService(repo Repository, jwtManager *auth.JWTManager, opts ...Option) *Service {
	s := &Service{repo: repo, jwt: jwtManager}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

type Option func(*Service)

func WithRoleStore(roles RoleStore) Option {
	return func(s *Service) {
		s.roles = roles
	}
}

func WithRolePermissionStore(store RolePermissionStore) Option {
	return func(s *Service) {
		s.rolePermissions = store
	}
}

func (s *Service) Register(ctx context.Context, _ auth.Actor, input RegisterInput) (AuthResponse, error) {
	if err := s.requireRoleStore(); err != nil {
		return AuthResponse{}, err
	}
	input.Email = normalizeEmail(input.Email)
	input.Username = strings.TrimSpace(input.Username)
	if !validEmail(input.Email) || input.Username == "" || !validTextLength(input.Username, 64) ||
		utf8.RuneCountInString(input.Password) < 8 || len(input.Password) > auth.MaxPasswordBytes {
		return AuthResponse{}, apperror.BadRequest("auth.invalid_register", "invalid email, username or password")
	}
	passwordHash, err := auth.HashPassword(input.Password)
	if err != nil {
		return AuthResponse{}, err
	}
	created, err := s.repo.CreateUser(ctx, input.Email, passwordHash, input.Username)
	if err != nil {
		if errors.Is(err, ErrConflict) {
			return AuthResponse{}, apperror.Conflict("user.email_conflict", "email already exists")
		}
		return AuthResponse{}, err
	}
	return s.issueAccessToken(ctx, created)
}

func (s *Service) Login(ctx context.Context, _ auth.Actor, input LoginInput) (AuthResponse, error) {
	input.Email = normalizeEmail(input.Email)
	if !validEmail(input.Email) || input.Password == "" {
		return AuthResponse{}, apperror.BadRequest("auth.invalid_login", "invalid email or password")
	}
	user, err := s.repo.GetUserByEmail(ctx, input.Email)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return AuthResponse{}, invalidCredentials()
		}
		return AuthResponse{}, err
	}
	if user.Status != StatusActive || !auth.VerifyPassword(user.PasswordHash, input.Password) {
		return AuthResponse{}, invalidCredentials()
	}
	return s.issueAccessToken(ctx, user.User)
}

func (s *Service) Me(ctx context.Context, actor auth.Actor) (User, error) {
	if !actor.Authenticated() {
		return User{}, apperror.Unauthorized("unauthorized", "unauthorized")
	}
	user, err := s.repo.GetUserByID(ctx, actor.UserID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return User{}, apperror.Unauthorized("unauthorized", "unauthorized")
		}
		return User{}, err
	}
	if user.Status != StatusActive {
		return User{}, apperror.Unauthorized("unauthorized", "unauthorized")
	}
	return s.withRoles(ctx, user)
}

func (s *Service) ListUsers(ctx context.Context, actor auth.Actor, input ListUsersInput) (UserList, error) {
	if err := authorize(actor, authz.PermissionUserManage); err != nil {
		return UserList{}, err
	}
	if input.Status != "" && !validStatus(input.Status) {
		return UserList{}, apperror.BadRequest("user.invalid_status", "invalid status")
	}
	if input.Page <= 0 {
		input.Page = 1
	}
	if input.PageSize <= 0 || input.PageSize > 100 {
		input.PageSize = 20
	}
	users, total, err := s.repo.ListUsers(ctx, input)
	if err != nil {
		return UserList{}, err
	}
	users, err = s.withRolesForUsers(ctx, users)
	if err != nil {
		return UserList{}, err
	}
	available, err := s.availableGlobalRoles(ctx, actor)
	if err != nil {
		return UserList{}, err
	}
	return UserList{AvailableRoles: available, Items: users, Total: total, Page: input.Page, PageSize: input.PageSize}, nil
}

func (s *Service) ListUsersByCursor(ctx context.Context, actor auth.Actor, input ListUsersInput) (UserCursorPage, error) {
	if err := authorize(actor, authz.PermissionUserManage); err != nil {
		return UserCursorPage{}, err
	}
	if input.PageSize <= 0 || input.PageSize > 100 {
		input.PageSize = 20
	}
	if input.Status != "" && !validStatus(input.Status) {
		return UserCursorPage{}, apperror.BadRequest("user.invalid_status", "invalid status")
	}
	if input.Cursor != nil && (input.Cursor.ID <= 0 || input.Cursor.CreatedAt.IsZero()) {
		return UserCursorPage{}, apperror.BadRequest("invalid_cursor", "cursor is invalid")
	}
	limit := input.PageSize
	input.PageSize++
	users, err := s.repo.ListUsersByCursor(ctx, input)
	if err != nil {
		return UserCursorPage{}, err
	}
	hasMore := len(users) > int(limit)
	if hasMore {
		users = users[:limit]
	}
	users, err = s.withRolesForUsers(ctx, users)
	if err != nil {
		return UserCursorPage{}, err
	}
	available, err := s.availableGlobalRoles(ctx, actor)
	if err != nil {
		return UserCursorPage{}, err
	}
	page := UserCursorPage{AvailableRoles: available, Items: users}
	if hasMore {
		last := users[len(users)-1]
		page.NextCursor = &UserCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	return page, nil
}

func (s *Service) UpdateUser(ctx context.Context, actor auth.Actor, id int64, input UpdateUserInput) (User, error) {
	if err := authorize(actor, authz.PermissionUserManage); err != nil {
		return User{}, err
	}
	if id <= 0 {
		return User{}, apperror.BadRequest("user.invalid_id", "invalid user id")
	}
	if input.Username != nil {
		name := strings.TrimSpace(*input.Username)
		if name == "" || !validTextLength(name, 64) {
			return User{}, apperror.BadRequest("user.invalid_username", "username must contain 1 to 64 characters")
		}
		input.Username = &name
	}
	if input.Bio != nil && !validTextLength(*input.Bio, 500) {
		return User{}, apperror.BadRequest("user.invalid_bio", "bio must contain at most 500 characters")
	}
	if input.Status != nil {
		if !validStatus(*input.Status) {
			return User{}, apperror.BadRequest("user.invalid_status", "invalid status")
		}
		if actor.UserID == id && *input.Status != StatusActive {
			return User{}, apperror.BadRequest("user.self_disable_forbidden", "cannot disable your own account")
		}
	}
	user, err := s.repo.UpdateUser(ctx, id, input, actor.UserID)
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			return User{}, apperror.NotFound("user.not_found", "user not found")
		case errors.Is(err, ErrDeleted):
			return User{}, apperror.Conflict("user.deleted", ErrDeleted.Error())
		case errors.Is(err, ErrLastRoot):
			return User{}, apperror.Conflict("user.last_root", "at least one active root must remain")
		default:
			return User{}, err
		}
	}
	users, err := s.withRolesForUsers(ctx, []User{user})
	if err != nil {
		return User{}, err
	}
	return users[0], nil
}

// statusChangeEvent describes an account status transition. A transition to the
// same status is a no-op and produces no audit record.
func statusChangeEvent(actorUserID, userID int64, from, to string) *audit.Event {
	if from == to {
		return nil
	}
	action := audit.ActionUserDisabled
	switch {
	case from == StatusDeleted:
		action = audit.ActionUserRestored
	case to == StatusActive:
		action = audit.ActionUserEnabled
	case to == StatusDeleted:
		action = audit.ActionUserDeleted
	}
	return &audit.Event{
		ActorUserID: actorUserID,
		Action:      action,
		ObjectType:  audit.ObjectUser,
		ObjectID:    userID,
	}
}

func (s *Service) issueAccessToken(ctx context.Context, user User) (AuthResponse, error) {
	user, err := s.withRoles(ctx, user)
	if err != nil {
		return AuthResponse{}, err
	}
	token, err := s.jwt.IssueAccessToken(auth.Actor{UserID: user.ID})
	if err != nil {
		return AuthResponse{}, err
	}
	return AuthResponse{User: user, AccessToken: token, ExpiresIn: s.jwt.ExpiresIn()}, nil
}

func (s *Service) withRoles(ctx context.Context, user User) (User, error) {
	if err := s.requireRoleStore(); err != nil {
		return User{}, err
	}
	access, err := s.roles.ListAccess(ctx, user.ID)
	if errors.Is(err, ErrNotFound) {
		return User{}, invalidCredentials()
	}
	if err != nil {
		return User{}, mapRoleError(err)
	}
	user.Roles = cloneRoles(access.Roles)
	user.Permissions = clonePermissions(access.Permissions)
	return user, nil
}

// withRolesForUsers attaches the global roles and effective permissions to a
// page of users. The admin console needs them to show which roles are held; the
// assignment and matrix tables are consulted once for the whole page.
func (s *Service) withRolesForUsers(ctx context.Context, users []User) ([]User, error) {
	if len(users) == 0 || s.roles == nil {
		return users, nil
	}
	ids := make([]int64, len(users))
	for i := range users {
		ids[i] = users[i].ID
	}
	accessByUser, err := s.roles.ListAccessForUsers(ctx, ids)
	if err != nil {
		return nil, mapRoleError(err)
	}
	for i := range users {
		access := accessByUser[users[i].ID]
		users[i].Roles = cloneRoles(access.Roles)
		users[i].Permissions = clonePermissions(access.Permissions)
	}
	return users, nil
}

// cloneRoles and clonePermissions always return non-nil slices so the JSON
// contract stays "roles": [] / "permissions": [], never null, for accounts
// with no roles or no permissions.
func cloneRoles(roles []auth.Role) []auth.Role {
	return append(make([]auth.Role, 0, len(roles)), roles...)
}

func clonePermissions(permissions []authz.Permission) []authz.Permission {
	return append(make([]authz.Permission, 0, len(permissions)), permissions...)
}

func (s *Service) GrantRole(ctx context.Context, actor auth.Actor, userID int64, input GrantRoleInput) (RoleAssignment, error) {
	if err := authorize(actor, authz.PermissionRoleGrant); err != nil {
		return RoleAssignment{}, err
	}
	if userID <= 0 || actor.UserID == userID {
		return RoleAssignment{}, apperror.BadRequest("role.invalid_target", "role target is invalid")
	}
	role, err := auth.ParseRole(input.Role)
	if err != nil {
		return RoleAssignment{}, apperror.BadRequest("role.invalid_role", "invalid role")
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" || !validTextLength(reason, 500) {
		return RoleAssignment{}, apperror.BadRequest("role.reason_required", "role change reason must contain 1 to 500 characters")
	}
	if err := s.requireRoleStore(); err != nil {
		return RoleAssignment{}, err
	}
	assignment, err := s.roles.GrantRole(ctx, userID, role, actor.UserID, reason)
	if err != nil {
		return RoleAssignment{}, mapRoleError(err)
	}
	return assignment, nil
}

func (s *Service) RevokeRole(ctx context.Context, actor auth.Actor, userID int64, roleValue string, input RevokeRoleInput) error {
	if err := authorize(actor, authz.PermissionRoleRevoke); err != nil {
		return err
	}
	if userID <= 0 || actor.UserID == userID {
		return apperror.BadRequest("role.invalid_target", "role target is invalid")
	}
	role, err := auth.ParseRole(roleValue)
	if err != nil {
		return apperror.BadRequest("role.invalid_role", "invalid role")
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" || !validTextLength(reason, 500) {
		return apperror.BadRequest("role.reason_required", "role change reason must contain 1 to 500 characters")
	}
	if err := s.requireRoleStore(); err != nil {
		return err
	}
	if err := s.roles.RevokeRole(ctx, userID, role, actor.UserID, reason); err != nil {
		return mapRoleError(err)
	}
	return nil
}

func (s *Service) requireRoleStore() error {
	if s.roles == nil {
		return apperror.Internal()
	}
	return nil
}

func (s *Service) requireRolePermissionStore() error {
	if s.rolePermissions == nil {
		return apperror.Internal()
	}
	return nil
}

func authorize(actor auth.Actor, permission authz.Permission) error {
	if err := authz.Authorize(authz.NewSubject(actor), permission); err != nil {
		return apperror.Forbidden("forbidden", "required permission is missing")
	}
	return nil
}

func mapRoleError(err error) error {
	switch {
	case errors.Is(err, ErrLastRoot):
		return apperror.Conflict("role.last_root", "at least one root role must remain")
	case errors.Is(err, ErrRoleScope):
		return apperror.BadRequest("role.invalid_role", "global role required")
	case errors.Is(err, ErrProtectedRole):
		return apperror.Conflict("role.protected", "the user role cannot be revoked")
	case errors.Is(err, ErrConflict):
		return apperror.Conflict("role.already_assigned", "role is already assigned")
	case errors.Is(err, ErrNotFound):
		return apperror.NotFound("role.not_found", "role assignment not found")
	default:
		return err
	}
}

func invalidCredentials() error {
	return apperror.Unauthorized("auth.invalid_credentials", "invalid credentials")
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func validTextLength(value string, maxChars int) bool {
	return utf8.ValidString(value) && !strings.ContainsRune(value, 0) && utf8.RuneCountInString(value) <= maxChars
}

func validEmail(email string) bool {
	if !validTextLength(email, 254) {
		return false
	}
	address, err := mail.ParseAddress(email)
	return err == nil && address.Address == email
}

func validStatus(status string) bool {
	switch status {
	case StatusActive, StatusDisabled, StatusDeleted:
		return true
	default:
		return false
	}
}
