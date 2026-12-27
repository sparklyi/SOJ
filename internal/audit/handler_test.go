package audit

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"SOJ/internal/auth"
	"SOJ/internal/authz"

	"github.com/gin-gonic/gin"
)

func TestAuditHTTPRequiresPermissionAndReturnsNumericObjectID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := &stubStore{
		items: []Record{{ID: 3, Action: ActionRolePermissionsUpdated, ObjectType: ObjectRole, ObjectID: 42,
			Metadata: json.RawMessage(`{"role":"mentor","added":["problem.review"],"removed":[]}`)}},
		total: 1,
	}
	router := gin.New()
	actor := auth.Actor{UserID: 7, Roles: []auth.Role{"admin"}}
	router.Use(func(c *gin.Context) { c.Set("auth.actor", actor) })
	NewModule(store).RegisterRoutes(&router.RouterGroup)
	request := func(filter string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/audit-events"+filter, nil))
		if rec.Code != want {
			t.Fatalf("filter %q returned status %d, want %d", filter, rec.Code, want)
		}
		return rec
	}
	request("", http.StatusForbidden)
	actor.Permissions = []auth.Permission{authz.PermissionAuditRead}
	for _, invalid := range []string{"?object_type=2", "?object_id=0", "?actor_id=-1", "?page_size=101", "?page=bad", "?action=other"} {
		request(invalid, http.StatusBadRequest)
	}
	rec := request("?page=2&page_size=1&actor_id=7&object_type=role&object_id=42&action=role.permissions.updated", http.StatusOK)
	want := ListFilter{Page: 2, PageSize: 1, ActorID: 7, ObjectType: ObjectRole, ObjectID: 42, Action: ActionRolePermissionsUpdated}
	if store.filter != want {
		t.Fatalf("filter = %+v, want %+v", store.filter, want)
	}
	var body struct{ Data EventList }
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Data.Items) != 1 || body.Data.Items[0].ObjectID != 42 || body.Data.Items[0].ObjectType != ObjectRole {
		t.Fatalf("incorrect event payload: %+v", body.Data)
	}
	var fields struct{ Added, Removed []string }
	if err := json.Unmarshal(body.Data.Items[0].Metadata, &fields); err != nil || len(fields.Added) != 1 || fields.Removed == nil {
		t.Fatalf("permission changes did not round-trip as arrays: %v", err)
	}
}
