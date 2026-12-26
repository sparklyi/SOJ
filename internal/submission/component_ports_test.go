package submission

import (
	"context"
	"testing"

	"SOJ/internal/apperror"
	"SOJ/internal/auth"
	"SOJ/internal/authz"
)

type languageStoreStub struct{}

func (languageStoreStub) ListLanguages(context.Context, ListLanguagesInput) ([]LanguageRecord, int64, error) {
	return []LanguageRecord{{ID: 71, Name: "Go", Enabled: true}}, 1, nil
}

func (languageStoreStub) UpdateLanguage(context.Context, int64, UpdateLanguageInput, int64) (LanguageRecord, error) {
	return LanguageRecord{}, nil
}

func TestLanguageServiceUsesOnlyLanguageStore(t *testing.T) {
	service := NewLanguageService(languageStoreStub{})

	items, total, err := service.ListPublicLanguages(t.Context(), auth.Actor{UserID: 7, Roles: []auth.Role{auth.RoleUser}}, ListLanguagesInput{Limit: 10})
	if err != nil {
		t.Fatalf("ListPublicLanguages() error = %v", err)
	}
	if total != 1 || len(items) != 1 || items[0].ID != 71 {
		t.Fatalf("ListPublicLanguages() = (%+v, %d), want Go language", items, total)
	}
}

func TestLanguageAdminRequiresSystemManage(t *testing.T) {
	service := NewLanguageService(languageStoreStub{})

	if _, _, err := service.ListLanguages(t.Context(), auth.Actor{UserID: 7, Roles: []auth.Role{"reviewer"}, Permissions: []auth.Permission{authz.PermissionProblemReview}}, ListLanguagesInput{}); err == nil {
		t.Fatal("ListLanguages() error = nil, want forbidden")
	}
	if _, _, err := service.ListLanguages(t.Context(), auth.Actor{UserID: 7, Roles: []auth.Role{"admin"}, Permissions: []auth.Permission{authz.PermissionSystemManage}}, ListLanguagesInput{}); err != nil {
		t.Fatalf("admin ListLanguages() error = %v", err)
	}
}

func TestRequireLanguageEnabledRejectsDisabledLanguages(t *testing.T) {
	err := requireLanguageEnabled(LanguageRecord{ID: 1, Enabled: false})
	appErr, ok := apperror.From(err)
	if !ok || appErr.Code != "submission.language_disabled" || appErr.HTTPStatus != 409 {
		t.Fatalf("requireLanguageEnabled(disabled) = %v, want 409 submission.language_disabled", err)
	}
	if err := requireLanguageEnabled(LanguageRecord{ID: 1, Enabled: true}); err != nil {
		t.Fatalf("requireLanguageEnabled(enabled) = %v, want nil", err)
	}
}
