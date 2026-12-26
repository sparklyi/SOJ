package submission

import (
	"math"
	"strings"
	"testing"

	"SOJ/internal/auth"
	"SOJ/internal/authz"
	"SOJ/internal/language"
)

func TestLanguageCatalogSyncAndTransactionalAudit(t *testing.T) {
	f := newOutcomeFixture(t)
	ctx := t.Context()
	service := NewLanguageService(f.repo)
	admin := auth.Actor{UserID: f.ownerID, Permissions: []auth.Permission{authz.PermissionSystemManage}}
	updates := UpdateLanguageInput{Enabled: new(false), TimeLimitMS: new(int32(2200)), MemoryLimitKB: new(int32(98304))}
	record, err := service.UpdateLanguage(ctx, admin, f.languageID, updates)
	if err != nil || record.Enabled || record.TimeLimit.Milliseconds() != 2200 || record.MemoryKB != 98304 {
		t.Fatalf("language patch=%+v, %v", record, err)
	}
	if f.id(t, `SELECT count(*) FROM audit_events WHERE actor_user_id=$1 AND action='language.disabled' AND object_id=$2 AND object_type=5`, f.ownerID, f.languageID) != 1 {
		t.Fatal("missing language enablement audit")
	}
	_, err = f.repo.UpdateLanguage(ctx, f.languageID, UpdateLanguageInput{Enabled: new(true)}, 999999)
	if err == nil {
		t.Fatal("expected audit insert failure")
	}
	if row, err := f.repo.GetLanguage(ctx, f.languageID); err != nil || row.Enabled {
		t.Fatal("failed audit did not roll back catalog change")
	}
	profiles := []language.Profile{
		{Slug: "go", Name: "Go 1.26", TimeLimitMS: 100, MemoryLimitKB: 1000},
		{Slug: "cpp17", Name: "C++ 17", TimeLimitMS: 500, MemoryLimitKB: 4096},
	}
	if err := f.repo.ReconcileLanguages(ctx, profiles); err != nil {
		t.Fatal(err)
	}
	goRow, err := f.repo.GetLanguage(ctx, f.languageID)
	if err != nil || goRow.Slug != "go" || goRow.Name != "Go 1.26" || goRow.Enabled || goRow.TimeLimit != record.TimeLimit || goRow.MemoryKB != record.MemoryKB {
		t.Fatalf("catalog overwrote admin changes: %+v err=%v", goRow, err)
	}
	rows, total, err := service.ListPublicLanguages(ctx, auth.Actor{}, ListLanguagesInput{Enabled: new(false)})
	if err != nil || total != 1 || len(rows) != 1 || rows[0].Slug != "cpp17" || rows[0].TimeLimit.Milliseconds() != 500 {
		t.Fatalf("public catalog=%v,%d,%v", rows, total, err)
	}
	if err := f.repo.ReconcileLanguages(ctx, profiles[:1]); err != nil {
		t.Fatal(err)
	}
	if removed, err := f.repo.GetLanguage(ctx, rows[0].ID); err != nil || removed.Enabled {
		t.Fatal("removed slug not disabled")
	}
	if _, total, err := service.ListLanguages(ctx, admin, ListLanguagesInput{Enabled: new(false)}); err != nil || total != 2 {
		t.Fatalf("disabled count=%d,%v", total, err)
	}
	if _, err := f.repo.CreateSubmissionWithAttempt(ctx, f.userID, f.input(nil)); err == nil {
		t.Fatal("disabled language admitted")
	}
}

func TestLanguageValidation(t *testing.T) {
	ctx := t.Context()
	repo := &SQLRepository{}
	for _, profile := range []language.Profile{
		{Slug: "A", Name: "Go", TimeLimitMS: 1, MemoryLimitKB: 1},
		{Slug: strings.Repeat("a", 33), Name: "Go", TimeLimitMS: 1, MemoryLimitKB: 1},
		{Slug: "go", Name: strings.Repeat("字", 65), TimeLimitMS: 1, MemoryLimitKB: 1},
		{Slug: "go", Name: "  ", TimeLimitMS: 1, MemoryLimitKB: 1},
		{Slug: "go", Name: "Go", TimeLimitMS: 0, MemoryLimitKB: 1},
		{Slug: "go", Name: "Go", TimeLimitMS: 1, MemoryLimitKB: math.MaxInt32 + 1},
	} {
		if err := repo.ReconcileLanguages(ctx, []language.Profile{profile}); err == nil || !strings.Contains(err.Error(), "invalid language catalog entry") {
			t.Errorf("invalid profile did not fail before SQL: %v", err)
		}
	}
	service := NewLanguageService(languageStoreStub{})
	actor := auth.Actor{UserID: 5, Permissions: []auth.Permission{authz.PermissionSystemManage}}
	for _, patch := range []UpdateLanguageInput{{}, {TimeLimitMS: new(int32(0))}, {MemoryLimitKB: new(int32(-1))}} {
		if _, err := service.UpdateLanguage(ctx, actor, 1, patch); err == nil {
			t.Error("accepted invalid patch")
		}
	}
}
