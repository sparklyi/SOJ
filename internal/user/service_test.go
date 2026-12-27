package user

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/audit"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
)

type memoryRepo struct {
	users       map[int64]UserWithPassword
	cursorCalls int
	updateErr   error
	lastActorID int64
}

type memoryRoleStore struct {
	roles map[int64][]auth.Role
}

func (r *memoryRoleStore) ListAccess(_ context.Context, userID int64) (Access, error) {
	return r.accessFor(userID), nil
}

func (r *memoryRoleStore) ListAccessForUsers(_ context.Context, userIDs []int64) (map[int64]Access, error) {
	access := make(map[int64]Access, len(userIDs))
	for _, userID := range userIDs {
		access[userID] = r.accessFor(userID)
	}
	return access, nil
}

func (r *memoryRoleStore) accessFor(userID int64) Access {
	roles := append([]auth.Role(nil), r.roles[userID]...)
	return Access{Roles: roles, Permissions: seededPermissions(roles...)}
}

func (r *memoryRoleStore) GrantRole(_ context.Context, userID int64, role auth.Role, grantedBy int64, _ string) (RoleAssignment, error) {
	for _, current := range r.roles[userID] {
		if current == role {
			return RoleAssignment{}, ErrConflict
		}
	}
	r.roles[userID] = append(r.roles[userID], role)
	return RoleAssignment{ID: int64(len(r.roles[userID])), UserID: userID, Role: role, GrantedByUserID: &grantedBy}, nil
}

func (r *memoryRoleStore) RevokeRole(_ context.Context, userID int64, role auth.Role, _ int64, _ string) error {
	if role == auth.RoleUser {
		return ErrProtectedRole
	}
	roles := r.roles[userID]
	for i, current := range roles {
		if current == role {
			r.roles[userID] = append(roles[:i], roles[i+1:]...)
			return nil
		}
	}
	return ErrNotFound
}

func (r *memoryRepo) CreateUser(_ context.Context, email, hash, username string) (User, error) {
	if r.users == nil {
		r.users = make(map[int64]UserWithPassword)
	}
	for _, existing := range r.users {
		if existing.Email == email {
			return User{}, ErrConflict
		}
	}
	user := User{ID: int64(len(r.users) + 1), Email: email, Username: username, Status: StatusActive}
	r.users[user.ID] = UserWithPassword{User: user, PasswordHash: hash}
	return user, nil
}

func (r *memoryRepo) GetUserByEmail(_ context.Context, email string) (UserWithPassword, error) {
	for _, user := range r.users {
		if user.Email == email {
			return user, nil
		}
	}
	return UserWithPassword{}, ErrNotFound
}

func (r *memoryRepo) GetUserByID(_ context.Context, id int64) (User, error) {
	user, ok := r.users[id]
	if !ok {
		return User{}, ErrNotFound
	}
	return user.User, nil
}

func (r *memoryRepo) ListUsers(context.Context, ListUsersInput) ([]User, int64, error) {
	users := make([]User, 0, len(r.users))
	for _, row := range r.users {
		users = append(users, row.User)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].ID < users[j].ID })
	return users, int64(len(users)), nil
}

func (r *memoryRepo) ListUsersByCursor(_ context.Context, input ListUsersInput) ([]User, error) {
	r.cursorCalls++
	cursor := input.Cursor
	if cursor == nil {
		cursor = &UserCursor{CreatedAt: time.Date(9999, time.December, 31, 23, 59, 59, 999999999, time.UTC), ID: 1<<63 - 1}
	}
	keyword := strings.ToLower(strings.TrimSpace(input.Keyword))
	users := make([]User, 0, len(r.users))
	for _, user := range r.users {
		row := user.User
		if input.Status != "" && row.Status != input.Status {
			continue
		}
		if keyword != "" && !strings.Contains(strings.ToLower(row.Email), keyword) && !strings.Contains(strings.ToLower(row.Username), keyword) {
			continue
		}
		if row.CreatedAt.After(cursor.CreatedAt) || (row.CreatedAt.Equal(cursor.CreatedAt) && row.ID >= cursor.ID) {
			continue
		}
		users = append(users, row)
	}
	sort.Slice(users, func(i, j int) bool {
		if users[i].CreatedAt.Equal(users[j].CreatedAt) {
			return users[i].ID > users[j].ID
		}
		return users[i].CreatedAt.After(users[j].CreatedAt)
	})
	if input.PageSize > 0 && len(users) > int(input.PageSize) {
		users = users[:input.PageSize]
	}
	return users, nil
}

func (r *memoryRepo) UpdateUser(_ context.Context, id int64, input UpdateUserInput, actorID int64) (User, error) {
	if r.updateErr != nil {
		return User{}, r.updateErr
	}
	r.lastActorID = actorID
	user := r.users[id].User
	if input.Username != nil {
		user.Username = *input.Username
	}
	if input.Bio != nil {
		user.Bio = *input.Bio
	}
	if input.Status != nil {
		user.Status = *input.Status
	}
	return user, nil
}

func TestRegisterAndLoginReturnAccessToken(t *testing.T) {
	repo := &memoryRepo{}
	manager := auth.NewJWTManager(t.Name(), 3*time.Minute)
	roles := &memoryRoleStore{roles: map[int64][]auth.Role{1: {auth.RoleUser}}}
	service := NewService(repo, manager, WithRoleStore(roles))
	input := RegisterInput{Email: "  User@Example.test ", Username: "  昵称  ", Password: t.Name()}
	response, err := service.Register(t.Context(), auth.Actor{}, input)
	if err != nil || response.User.Email != "user@example.test" || response.User.Username != "昵称" || response.ExpiresIn != 180 {
		t.Fatalf("unexpected registration result, err = %v", err)
	}
	if repo.users[1].PasswordHash == input.Password || !auth.VerifyPassword(repo.users[1].PasswordHash, input.Password) {
		t.Fatal("registration did not store a password hash")
	}
	actor, err := manager.ParseAccessToken(response.AccessToken)
	if err != nil || actor.UserID != response.User.ID {
		t.Fatal("invalid registration JWT")
	}
	login := LoginInput{Email: input.Email, Password: input.Password}
	response, err = service.Login(t.Context(), auth.Actor{}, login)
	if err != nil || response.User.ID != actor.UserID || response.ExpiresIn != 180 {
		t.Fatalf("unexpected login result, err = %v", err)
	}
	if _, err := manager.ParseAccessToken(response.AccessToken); err != nil {
		t.Fatal("invalid login JWT")
	}
	for _, status := range []string{StatusDisabled, StatusDeleted, "unknown"} {
		user := repo.users[1]
		user.Status = status
		repo.users[1] = user
		if _, err := service.Login(t.Context(), auth.Actor{}, login); codeOfUserError(err) != "auth.invalid_credentials" {
			t.Fatalf("login with status %s returned %v", status, err)
		}
		if _, err := service.Me(t.Context(), actor); codeOfUserError(err) != "unauthorized" {
			t.Fatalf("me with status %s returned %v", status, err)
		}
	}
}

func TestRegistrationValidation(t *testing.T) {
	service := NewService(&memoryRepo{}, auth.NewJWTManager(t.Name(), time.Minute), WithRoleStore(&memoryRoleStore{}))
	for _, input := range []RegisterInput{
		{Email: "invalid", Username: "user", Password: t.Name()},
		{Email: "Display <u@example.test>", Username: "user", Password: t.Name()},
		{Email: strings.Repeat("a", 250) + "@example.test", Username: "user", Password: t.Name()},
		{Email: "u@example.test", Username: "   ", Password: t.Name()},
		{Email: "u@example.test", Username: strings.Repeat("名", 65), Password: t.Name()},
		{Email: "u@example.test", Username: "user", Password: "short"},
		{Email: "u@example.test", Username: "user", Password: strings.Repeat("a", 73)},
	} {
		if _, err := service.Register(t.Context(), auth.Actor{}, input); codeOfUserError(err) != "auth.invalid_register" {
			t.Fatalf("invalid registration returned %v", err)
		}
	}
}

func TestListUsersByCursorUsesSeekPagination(t *testing.T) {
	createdAt := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	repo := &memoryRepo{users: map[int64]UserWithPassword{
		3: {User: User{ID: 3, Username: "third", Roles: []auth.Role{auth.RoleUser}, Status: StatusActive, CreatedAt: createdAt}},
		2: {User: User{ID: 2, Username: "second", Roles: []auth.Role{auth.RoleUser}, Status: StatusActive, CreatedAt: createdAt}},
		1: {User: User{ID: 1, Username: "first", Roles: []auth.Role{auth.RoleUser}, Status: StatusActive, CreatedAt: createdAt.Add(-time.Minute)}},
	}}
	service := NewService(repo, auth.NewJWTManager("secret", time.Minute))
	actor := auth.Actor{UserID: 99, Permissions: []auth.Permission{authz.PermissionUserManage}}

	first, err := service.ListUsersByCursor(t.Context(), actor, ListUsersInput{PageSize: 2})
	if err != nil {
		t.Fatalf("first cursor page: %v", err)
	}
	if got := []int64{first.Items[0].ID, first.Items[1].ID}; !equalInt64s(got, []int64{3, 2}) {
		t.Fatalf("first cursor IDs = %v, want [3 2]", got)
	}
	if first.NextCursor == nil || first.NextCursor.ID != 2 {
		t.Fatalf("first next cursor = %+v, want ID 2", first.NextCursor)
	}

	second, err := service.ListUsersByCursor(t.Context(), actor, ListUsersInput{PageSize: 2, Cursor: first.NextCursor})
	if err != nil {
		t.Fatalf("second cursor page: %v", err)
	}
	if got := []int64{second.Items[0].ID}; !equalInt64s(got, []int64{1}) {
		t.Fatalf("second cursor IDs = %v, want [1]", got)
	}
	if second.NextCursor != nil {
		t.Fatalf("second next cursor = %+v, want nil", second.NextCursor)
	}
	if repo.cursorCalls != 2 {
		t.Fatalf("cursor calls = %d, want 2", repo.cursorCalls)
	}
}

func TestServiceMeLoadsRolesAndPermissions(t *testing.T) {
	repo := &memoryRepo{users: map[int64]UserWithPassword{
		42: {User: User{ID: 42, Email: "user@example.com", Username: "user", Status: StatusActive}},
	}}
	roles := &memoryRoleStore{roles: map[int64][]auth.Role{
		42: {auth.RoleUser, "author"},
	}}
	service := NewService(repo, auth.NewJWTManager("secret", time.Minute), WithRoleStore(roles))

	got, err := service.Me(context.Background(), auth.Actor{UserID: 42})
	if err != nil {
		t.Fatalf("Me() error = %v", err)
	}
	if len(got.Roles) != 2 || got.Roles[0] != auth.RoleUser || got.Roles[1] != "author" {
		t.Fatalf("roles = %v, want [user author]", got.Roles)
	}
	if len(got.Permissions) == 0 {
		t.Fatal("permissions are empty")
	}
	if got.Permissions[0] != "problem.create" {
		t.Fatalf("permissions are not deterministic: %v", got.Permissions)
	}
}

func TestServiceMeKeepsEmptyAccessAsJSONArrays(t *testing.T) {
	repo := &memoryRepo{users: map[int64]UserWithPassword{
		42: {User: User{ID: 42, Email: "user@example.com", Username: "user", Status: StatusActive}},
	}}
	roles := &memoryRoleStore{roles: map[int64][]auth.Role{
		42: {auth.RoleUser},
	}}
	service := NewService(repo, auth.NewJWTManager("secret", time.Minute), WithRoleStore(roles))

	got, err := service.Me(context.Background(), auth.Actor{UserID: 42})
	if err != nil {
		t.Fatalf("Me() error = %v", err)
	}
	if got.Permissions == nil || len(got.Permissions) != 0 {
		t.Fatalf("permissions = %#v, want non-nil empty slice", got.Permissions)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal user: %v", err)
	}
	if !strings.Contains(string(encoded), `"permissions":[]`) {
		t.Fatalf("marshal(user) = %s, want permissions serialized as []", encoded)
	}
}

func TestServiceGrantRoleRequiresPermissionAndWritesAssignment(t *testing.T) {
	roles := &memoryRoleStore{roles: map[int64][]auth.Role{42: {auth.RoleUser}}}
	service := NewService(&memoryRepo{}, auth.NewJWTManager("secret", time.Minute), WithRoleStore(roles))

	if _, err := service.GrantRole(context.Background(), auth.Actor{UserID: 7, Roles: []auth.Role{auth.RoleUser}, Permissions: seededPermissions(auth.RoleUser)}, 42, GrantRoleInput{Role: "author", Reason: "approved author"}); err == nil {
		t.Fatal("user GrantRole() error = nil, want forbidden")
	}
	assignment, err := service.GrantRole(context.Background(), auth.Actor{UserID: 7, Roles: []auth.Role{auth.RoleRoot}, Permissions: seededPermissions(auth.RoleRoot)}, 42, GrantRoleInput{Role: "author", Reason: "approved author"})
	if err != nil {
		t.Fatalf("root GrantRole() error = %v", err)
	}
	if assignment.UserID != 42 || assignment.Role != "author" {
		t.Fatalf("assignment = %+v, want user 42 author", assignment)
	}
	if _, err := service.GrantRole(context.Background(), auth.Actor{UserID: 7, Roles: []auth.Role{auth.RoleRoot}, Permissions: seededPermissions(auth.RoleRoot)}, 42, GrantRoleInput{Role: "invalid-role", Reason: "invalid syntax"}); codeOfUserError(err) != "role.invalid_role" {
		t.Fatalf("invalid role grant error = %v, want role.invalid_role", err)
	}
}

func codeOfUserError(err error) string {
	appErr, ok := apperror.From(err)
	if !ok {
		return ""
	}
	return appErr.Code
}

func TestServiceRevokeRoleProtectsBaseUserRole(t *testing.T) {
	roles := &memoryRoleStore{roles: map[int64][]auth.Role{42: {auth.RoleUser, "author"}}}
	service := NewService(&memoryRepo{}, auth.NewJWTManager("secret", time.Minute), WithRoleStore(roles))

	err := service.RevokeRole(context.Background(), auth.Actor{UserID: 7, Roles: []auth.Role{auth.RoleRoot}, Permissions: seededPermissions(auth.RoleRoot)}, 42, "user", RevokeRoleInput{Reason: "remove access"})
	appErr, ok := apperror.From(err)
	if !ok || appErr.Code != "role.protected" {
		t.Fatalf("RevokeRole() error = %v, want role.protected", err)
	}
}

func TestUpdateUserRejectsSelfDisable(t *testing.T) {
	repo := &memoryRepo{users: map[int64]UserWithPassword{42: {User: User{ID: 42, Status: StatusActive}}}}
	service := NewService(repo, auth.NewJWTManager("secret", time.Minute))
	status := StatusDisabled

	_, err := service.UpdateUser(context.Background(), auth.Actor{UserID: 42, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 42, UpdateUserInput{Status: &status})
	if code := codeOfUserError(err); code != "user.self_disable_forbidden" {
		t.Fatalf("UpdateUser() error = %v, want user.self_disable_forbidden", err)
	}
}

func TestUpdateUserChecksInputAndPassesOperator(t *testing.T) {
	repo := &memoryRepo{users: map[int64]UserWithPassword{42: {User: User{ID: 42, Status: StatusActive}}}}
	service := NewService(repo, auth.NewJWTManager(t.Name(), time.Minute))
	actor := auth.Actor{UserID: 7, Permissions: []auth.Permission{authz.PermissionUserManage}}
	for _, name := range []string{" ", strings.Repeat("名", 65), "invalid\x00"} {
		if _, err := service.UpdateUser(t.Context(), actor, 42, UpdateUserInput{Username: &name}); codeOfUserError(err) != "user.invalid_username" {
			t.Fatalf("invalid username returned %v", err)
		}
	}
	bio := strings.Repeat("文", 501)
	if _, err := service.UpdateUser(t.Context(), actor, 42, UpdateUserInput{Bio: &bio}); codeOfUserError(err) != "user.invalid_bio" {
		t.Fatalf("invalid bio returned %v", err)
	}
	name := "  " + strings.Repeat("名", 64) + " "
	bio = strings.Repeat("文", 500)
	updated, err := service.UpdateUser(t.Context(), actor, 42, UpdateUserInput{Username: &name, Bio: &bio})
	if err != nil || updated.Username != strings.TrimSpace(name) || updated.Bio != bio || repo.lastActorID != actor.UserID {
		t.Fatalf("valid profile edit failed, err = %v", err)
	}
}

func TestUpdateUserMapsLastRootConflict(t *testing.T) {
	repo := &memoryRepo{
		users:     map[int64]UserWithPassword{42: {User: User{ID: 42, Status: StatusActive}}},
		updateErr: ErrLastRoot,
	}
	service := NewService(repo, auth.NewJWTManager("secret", time.Minute))
	status := StatusDisabled

	_, err := service.UpdateUser(context.Background(), auth.Actor{UserID: 7, Roles: []auth.Role{"admin"}, Permissions: seededPermissions("admin")}, 42, UpdateUserInput{Status: &status})
	if code := codeOfUserError(err); code != "user.last_root" {
		t.Fatalf("UpdateUser() error = %v, want user.last_root", err)
	}
}

func TestStatusChangeEventActions(t *testing.T) {
	tests := map[string]*audit.Event{
		"disabled":             statusChangeEvent(7, 42, StatusActive, StatusDisabled),
		"enabled":              statusChangeEvent(7, 42, StatusDisabled, StatusActive),
		"deleted":              statusChangeEvent(7, 42, StatusDisabled, StatusDeleted),
		"restored":             statusChangeEvent(7, 42, StatusDeleted, StatusDisabled),
		"unchanged is skipped": statusChangeEvent(7, 42, StatusActive, StatusActive),
	}
	if tests["disabled"].Action != audit.ActionUserDisabled || tests["enabled"].Action != audit.ActionUserEnabled || tests["deleted"].Action != audit.ActionUserDeleted || tests["restored"].Action != audit.ActionUserRestored {
		t.Fatalf("status change actions = %+v", tests)
	}
	if tests["unchanged is skipped"] != nil {
		t.Fatalf("unchanged status produced an event: %+v", tests["unchanged is skipped"])
	}
}

func TestListUsersAttachesRolesAndPermissions(t *testing.T) {
	repo := &memoryRepo{users: map[int64]UserWithPassword{
		1: {User: User{ID: 1, Username: "alice"}},
		2: {User: User{ID: 2, Username: "bob"}},
	}}
	roles := &memoryRoleStore{roles: map[int64][]auth.Role{1: {auth.RoleUser, "author"}}}
	service := NewService(repo, auth.NewJWTManager("secret", time.Minute), WithRoleStore(roles))

	manager := auth.Actor{UserID: 9, Permissions: []auth.Permission{authz.PermissionUserManage}}
	list, err := service.ListUsers(t.Context(), manager, ListUsersInput{Page: 1, PageSize: 20})
	if err != nil {
		t.Fatalf("ListUsers() error = %v", err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("ListUsers() returned %d users, want 2", len(list.Items))
	}
	if !equalRoles(list.Items[0].Roles, []auth.Role{auth.RoleUser, "author"}) {
		t.Fatalf("alice roles = %v, want user+author", list.Items[0].Roles)
	}
	if len(list.Items[1].Roles) != 0 {
		t.Fatalf("bob roles = %v, want none", list.Items[1].Roles)
	}
	if !containsPermission(list.Items[0].Permissions, authz.PermissionProblemCreate) {
		t.Fatalf("alice permissions = %v, want problem.create", list.Items[0].Permissions)
	}
}

func equalRoles(got, want []auth.Role) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func containsPermission(permissions []authz.Permission, want authz.Permission) bool {
	for _, permission := range permissions {
		if permission == want {
			return true
		}
	}
	return false
}

func equalInt64s(got, want []int64) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
