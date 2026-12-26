package user

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/httpapi"

	"github.com/gin-gonic/gin"
)

type fakeService struct {
	register               func(context.Context, auth.Actor, RegisterInput) (AuthResponse, error)
	login                  func(context.Context, auth.Actor, LoginInput) (AuthResponse, error)
	me                     func(context.Context, auth.Actor) (User, error)
	listUsers              func(context.Context, auth.Actor, ListUsersInput) (UserList, error)
	listUsersByCursor      func(context.Context, auth.Actor, ListUsersInput) (UserCursorPage, error)
	updateUser             func(context.Context, auth.Actor, int64, UpdateUserInput) (User, error)
	grantRole              func(context.Context, auth.Actor, int64, GrantRoleInput) (RoleAssignment, error)
	revokeRole             func(context.Context, auth.Actor, int64, string, RevokeRoleInput) error
	rolePermissionMatrix   func(context.Context, auth.Actor) (PermissionMatrix, error)
	replaceRolePermissions func(context.Context, auth.Actor, string, ReplaceRolePermissionsInput) (RolePermissionView, error)
}

func (f fakeService) Register(ctx context.Context, actor auth.Actor, input RegisterInput) (AuthResponse, error) {
	return f.register(ctx, actor, input)
}

func (f fakeService) Login(ctx context.Context, actor auth.Actor, input LoginInput) (AuthResponse, error) {
	return f.login(ctx, actor, input)
}

func (f fakeService) Me(ctx context.Context, actor auth.Actor) (User, error) {
	return f.me(ctx, actor)
}

func (f fakeService) ListUsers(ctx context.Context, actor auth.Actor, input ListUsersInput) (UserList, error) {
	if f.listUsers == nil {
		return UserList{}, errors.New("not implemented")
	}
	return f.listUsers(ctx, actor, input)
}

func (f fakeService) ListUsersByCursor(ctx context.Context, actor auth.Actor, input ListUsersInput) (UserCursorPage, error) {
	if f.listUsersByCursor == nil {
		return UserCursorPage{}, errors.New("not implemented")
	}
	return f.listUsersByCursor(ctx, actor, input)
}

func (f fakeService) UpdateUser(ctx context.Context, actor auth.Actor, id int64, input UpdateUserInput) (User, error) {
	if f.updateUser == nil {
		return User{}, errors.New("not implemented")
	}
	return f.updateUser(ctx, actor, id, input)
}

func (f fakeService) GrantRole(ctx context.Context, actor auth.Actor, id int64, input GrantRoleInput) (RoleAssignment, error) {
	if f.grantRole == nil {
		return RoleAssignment{}, errors.New("not implemented")
	}
	return f.grantRole(ctx, actor, id, input)
}

func (f fakeService) RevokeRole(ctx context.Context, actor auth.Actor, id int64, role string, input RevokeRoleInput) error {
	if f.revokeRole == nil {
		return errors.New("not implemented")
	}
	return f.revokeRole(ctx, actor, id, role, input)
}

func (f fakeService) RolePermissionMatrix(ctx context.Context, actor auth.Actor) (PermissionMatrix, error) {
	if f.rolePermissionMatrix == nil {
		return PermissionMatrix{}, errors.New("not implemented")
	}
	return f.rolePermissionMatrix(ctx, actor)
}

func (f fakeService) ReplaceRolePermissions(ctx context.Context, actor auth.Actor, role string, input ReplaceRolePermissionsInput) (RolePermissionView, error) {
	if f.replaceRolePermissions == nil {
		return RolePermissionView{}, errors.New("not implemented")
	}
	return f.replaceRolePermissions(ctx, actor, role, input)
}

func TestHandlerRegisterRejectsBadJSON(t *testing.T) {
	router := testRouter(fakeService{})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/auth/register", bytes.NewBufferString(`{`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandlerRegisterMapsConflict(t *testing.T) {
	router := testRouter(fakeService{
		register: func(context.Context, auth.Actor, RegisterInput) (AuthResponse, error) {
			return AuthResponse{}, apperror.Conflict("user.email_conflict", "email already exists")
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/auth/register", jsonBody(RegisterInput{
		Email:    "taken@example.com",
		Username: "taken",
		Password: "password123",
	}))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
	}
}

func TestHandlerLoginMapsUnauthorized(t *testing.T) {
	router := testRouter(fakeService{
		login: func(context.Context, auth.Actor, LoginInput) (AuthResponse, error) {
			return AuthResponse{}, apperror.Unauthorized("auth.invalid_credentials", "invalid credentials")
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/auth/login", jsonBody(LoginInput{
		Email:    "user@example.com",
		Password: "bad-password",
	}))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

func TestHandlerMeSuccess(t *testing.T) {
	router := testRouter(fakeService{
		me: func(_ context.Context, actor auth.Actor) (User, error) {
			if actor.UserID != 42 {
				t.Fatalf("actor.UserID = %d, want 42", actor.UserID)
			}
			return User{ID: 42, Email: "user@example.com", Username: "user", Roles: []auth.Role{auth.RoleUser}, Status: StatusActive}, nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/me", nil)
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	var body httpapi.Envelope
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response json: %v", err)
	}
	if body.Error != nil {
		t.Fatalf("error = %+v, want nil", body.Error)
	}
}

func TestAuthenticationRoutesReturnAccessOnly(t *testing.T) {
	result := AuthResponse{User: User{ID: 7}, AccessToken: "test", ExpiresIn: 60}
	router := testRouter(fakeService{
		register: func(context.Context, auth.Actor, RegisterInput) (AuthResponse, error) { return result, nil },
		login:    func(context.Context, auth.Actor, LoginInput) (AuthResponse, error) { return result, nil },
	})
	for path, status := range map[string]int{
		"/auth/register": http.StatusCreated, "/auth/login": http.StatusOK,
		"/auth/refresh": http.StatusNotFound, "/auth/logout": http.StatusNotFound,
	} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			input := RegisterInput{Email: "  user@example.test ", Username: "test", Password: t.Name()}
			req := httptest.NewRequest(http.MethodPost, path, jsonBody(input))
			req.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(rec, req)
			if rec.Code != status {
				t.Fatalf("status %d, want %d", rec.Code, status)
			}
			if status == http.StatusNotFound {
				return
			}
			var body struct {
				Data map[string]json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if len(body.Data) != 3 || body.Data["user"] == nil || string(body.Data["expires_in"]) != "60" || string(body.Data["access_token"]) != `"test"` {
				t.Fatal("incorrect access response")
			}
			if strings.Contains(string(body.Data["user"]), "avatar") || strings.Contains(string(body.Data["user"]), "password") {
				t.Fatal("private or removed user field leaked")
			}
		})
	}
}

func TestHandlerListUsersUsesPagePagination(t *testing.T) {
	var gotInput ListUsersInput
	router := testRouter(fakeService{
		listUsers: func(_ context.Context, _ auth.Actor, input ListUsersInput) (UserList, error) {
			gotInput = input
			return UserList{Items: []User{}, Total: 0, Page: input.Page, PageSize: input.PageSize}, nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/users?page=2&page_size=30", nil)
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if gotInput.Page != 2 || gotInput.PageSize != 30 {
		t.Fatalf("pagination = page %d page_size %d, want 2/30", gotInput.Page, gotInput.PageSize)
	}
}

func TestHandlerListUsersByCursorUsesSeekPagination(t *testing.T) {
	var gotInput ListUsersInput
	router := testRouter(fakeService{
		listUsersByCursor: func(_ context.Context, _ auth.Actor, input ListUsersInput) (UserCursorPage, error) {
			gotInput = input
			return UserCursorPage{Items: []User{{ID: 7}}, NextCursor: &UserCursor{CreatedAt: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC), ID: 7}}, nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/users/cursor?page_size=2", nil)
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if gotInput.PageSize != 2 {
		t.Fatalf("page size = %d, want 2", gotInput.PageSize)
	}
	if !strings.Contains(rec.Body.String(), `"next_cursor"`) {
		t.Fatalf("body missing next_cursor: %s", rec.Body.String())
	}
}

type catalogStore struct {
	RolePermissionStore
	roles []RolePermissionView
	err   error
	calls int
}

func (s *catalogStore) ListRoles(context.Context) ([]RolePermissionView, error) {
	s.calls++
	return s.roles, s.err
}

func TestHandlerUserListAvailableRoles(t *testing.T) {
	roles := []RolePermissionView{
		{Code: "zone_admin", DisplayName: "Zone admin", Scope: "global", Locked: true, Permissions: []string{"audit.read"}},
		{Code: "staff", DisplayName: "Contest staff", Scope: "contest"},
		{Code: "editor", DisplayName: "Editor", Scope: "global"},
	}
	grant := []auth.Permission{authz.PermissionUserManage, authz.PermissionRoleGrant}
	for _, tc := range []struct {
		name        string
		permissions []auth.Permission
		roles       []RolePermissionView
		err         error
		status      int
		calls       int
		want        []map[string]string
	}{
		{
			name: "grant without matrix access", permissions: grant, roles: roles, status: http.StatusOK, calls: 1,
			want: []map[string]string{
				{"code": "editor", "display_name": "Editor"},
				{"code": "zone_admin", "display_name": "Zone admin"},
			},
		},
		{
			name: "no global roles", permissions: grant, roles: roles[1:2],
			status: http.StatusOK, calls: 1, want: []map[string]string{},
		},
		{
			name: "no grant", permissions: []auth.Permission{authz.PermissionUserManage, authz.PermissionRoleRevoke, authz.PermissionRolePermissionManage},
			status: http.StatusOK, want: []map[string]string{},
		},
		{
			name: "no user management", permissions: []auth.Permission{authz.PermissionRoleGrant}, status: http.StatusForbidden,
		},
		{
			name: "catalog error", permissions: grant, err: errors.New("role lookup failed"), status: http.StatusInternalServerError, calls: 1,
		},
	} {
		for _, path := range []string{"/admin/users", "/admin/users/cursor"} {
			t.Run(tc.name+path, func(t *testing.T) {
				store := &catalogStore{roles: tc.roles, err: tc.err}
				service := NewService(&memoryRepo{}, nil, WithRolePermissionStore(store))
				router := testRouterWithActor(service, auth.Actor{UserID: 42, Permissions: tc.permissions})
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code != tc.status || store.calls != tc.calls {
					t.Fatalf("status = %d, ListRoles calls = %d, want %d and %d", rec.Code, store.calls, tc.status, tc.calls)
				}
				var body struct {
					Data struct {
						AvailableRoles []map[string]string `json:"available_roles"`
					} `json:"data"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(body.Data.AvailableRoles, tc.want) {
					t.Fatalf("available_roles = %#v, want %#v", body.Data.AvailableRoles, tc.want)
				}
			})
		}
	}
}

func TestHandlerUpdateUserSuccess(t *testing.T) {
	router := testRouter(fakeService{
		updateUser: func(_ context.Context, _ auth.Actor, id int64, input UpdateUserInput) (User, error) {
			if id != 7 {
				t.Fatalf("id = %d, want 7", id)
			}
			if input.Username == nil || *input.Username != "new-name" {
				t.Fatalf("username = %#v, want new-name", input.Username)
			}
			return User{ID: id, Email: "user@example.com", Username: *input.Username, Roles: []auth.Role{auth.RoleUser}, Status: StatusActive}, nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, "/admin/users/7", bytes.NewBufferString(`{"username":"new-name"}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
}

func TestHandlerGrantRoleSuccess(t *testing.T) {
	var gotID int64
	var gotInput GrantRoleInput
	router := testRouter(fakeService{
		grantRole: func(_ context.Context, _ auth.Actor, id int64, input GrantRoleInput) (RoleAssignment, error) {
			gotID = id
			gotInput = input
			return RoleAssignment{ID: 9, UserID: id, Role: "author"}, nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/users/7/roles", jsonBody(GrantRoleInput{Role: "author", Reason: "approved author"}))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if gotID != 7 || gotInput.Role != "author" || gotInput.Reason != "approved author" {
		t.Fatalf("grant call = id %d input %+v", gotID, gotInput)
	}
}

func TestHandlerRevokeRoleSuccess(t *testing.T) {
	var gotRole string
	router := testRouter(fakeService{
		revokeRole: func(_ context.Context, _ auth.Actor, id int64, role string, input RevokeRoleInput) error {
			if id != 7 || input.Reason != "removed author access" {
				t.Fatalf("revoke call = id %d input %+v", id, input)
			}
			gotRole = role
			return nil
		},
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/admin/users/7/roles/author", jsonBody(RevokeRoleInput{Reason: "removed author access"}))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d body=%s", rec.Code, http.StatusNoContent, rec.Body.String())
	}
	if gotRole != "author" {
		t.Fatalf("role = %q, want author", gotRole)
	}
}

func testRouter(service HandlerService) *gin.Engine {
	return testRouterWithActor(service, auth.Actor{UserID: 42, Roles: []auth.Role{auth.RoleUser}})
}

func testRouterWithActor(service HandlerService, actor auth.Actor) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(httpapi.RequestID())
	router.Use(func(c *gin.Context) {
		c.Set(ActorContextKey, actor)
		c.Next()
	})
	NewModule(service).RegisterRoutes(&router.RouterGroup)
	return router
}

func jsonBody(v any) *bytes.Reader {
	body, _ := json.Marshal(v)
	return bytes.NewReader(body)
}
