package model

import (
	"context"
	"easytv-api/common"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestLegacyRejectInvalidConfirmation(t *testing.T) {
	ctx := context.Background()
	for _, c := range []LegacyCursor{{-2, 0}, {0, -2}, {-1, -1}} {
		if _, err := PreviewLegacyMigration(ctx, c); !errors.Is(err, ErrLegacyPage) {
			t.Fatalf("invalid cursor: %v", err)
		}
	}
	if _, err := ConfirmLegacyMigration(ctx, LegacyCursor{}, strings.Repeat("f", 64), AuditLog{UserId: 1, ActorRole: common.RoleAdminUser}); !errors.Is(err, ErrLegacyPage) {
		t.Fatalf("non-root confirmation: %v", err)
	}
	if _, err := ConfirmLegacyMigration(ctx, LegacyCursor{}, "", AuditLog{UserId: 1, ActorRole: common.RoleRootUser}); !errors.Is(err, ErrLegacyPage) {
		t.Fatalf("missing preview: %v", err)
	}
}

func TestAssetLabLegacyMigration(t *testing.T) {
	db := labDB(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// Exercise the driver's real read-only transaction, not just a savepoint.
	_, err := PreviewLegacyMigration(ctx, LegacyCursor{})
	must(err)
	tx := db.Begin()
	must(tx.Error)
	defer tx.Rollback()
	DB = tx
	old := currentRetention.Load()
	defer currentRetention.Store(old)
	user := User{Username: NewTaskNo(), Role: common.RoleRootUser}
	must(tx.Create(&user).Error)
	actor := AuditLog{UserId: user.Id, ActorRole: user.Role}
	now := time.Now().Unix()
	add := func(source string) Asset {
		key := "legacy-" + NewTaskNo()
		a := Asset{Type: "image", UserId: user.Id, Source: source, Size: 20, StorageKey: key, Url: "/upload/" + key, CreatedAt: now - 400*daySeconds}
		f, err := BeginStorageFile(tx, "local", "lab", "", key)
		must(err)
		must(FinishStorageFile(tx, f.Id, a.Url, digest(key), a.Size, true))
		must(tx.Create(&a).Error)
		return a
	}
	generated := add(AssetSourceGenerated)
	uploaded := add(AssetSourceUpload)
	compose := add(AssetSourceCompose)
	saved := add(AssetSourceUpload)
	removed := add(AssetSourceUpload)
	p := Project{UserId: user.Id, Name: "legacy", TrashBatch: strings.Repeat("X", 32)}
	must(tx.Create(&p).Error)
	must(tx.Delete(&p).Error)
	cursor := LegacyCursor{AfterAsset: generated.Id - 1, AfterProject: p.Id - 1}
	preview, err := PreviewLegacyMigration(ctx, cursor)
	must(err)
	if preview.Scanned != 5 || preview.EligibleUpload != 3 || preview.EligibleProjects != 1 || preview.HasMore {
		t.Fatalf("preview %+v", preview)
	}
	status, err := ReadLegacyMigration(ctx, true)
	must(err)
	if status.PendingAssets != 0 || status.PendingProjects != 0 || status.Last != nil || status.Enabled {
		t.Fatalf("preview wrote changes %+v", status)
	}
	must(SetLibraryCategoryTx(tx, user.Id, 0, saved.Id, "", "scene", nil))
	if _, err := ConfirmLegacyMigration(ctx, cursor, preview.Revision, actor); !errors.Is(err, ErrLegacyChanged) {
		t.Fatalf("stale preview: %v", err)
	}
	preview, err = PreviewLegacyMigration(ctx, cursor)
	must(err)
	if preview.Protected != 1 || preview.EligibleUpload != 2 {
		t.Fatalf("reclassification %+v", preview)
	}
	report, err := ConfirmLegacyMigration(ctx, cursor, preview.Revision, actor)
	must(err)
	if report.ActorID != user.Id || report.CreatedAt < now || report.EligibleGenerated != 1 || report.EligibleCompose != 1 {
		t.Fatalf("result %+v", report)
	}
	if _, err := ConfirmLegacyMigration(ctx, cursor, preview.Revision, actor); !errors.Is(err, ErrLegacyChanged) {
		t.Fatalf("replay: %v", err)
	}
	status, err = ReadLegacyMigration(ctx, true)
	must(err)
	if status.PendingAssets != 4 || status.PendingProjects != 1 || status.Enabled || status.Last == nil || *status.Last != report {
		t.Fatalf("missing result %+v %+v", status, status.Last)
	}
	limited, err := ReadLegacyMigration(ctx, false)
	must(err)
	if limited.Last == nil || limited.Last.ActorID != 0 {
		t.Fatal("operator exposed")
	}
	get := func(id int) Asset { var a Asset; must(tx.First(&a, id).Error); return a }
	if a := get(generated.Id); a.RetentionPolicy != legacyAssetWaiting || a.SourceExpiresAt != 0 || a.SourceRemovedAt != 0 || a.CreatedAt != generated.CreatedAt {
		t.Fatalf("premature expiry %+v", a)
	}
	if _, err = RemoveAssetRecords(user.Id, 0, AssetSourceUpload, []int{removed.Id}); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadRetentionPolicy()
	must(err)
	cfg.GeneratedDays = 42
	cfg, err = SaveRetentionPolicy(cfg, user.Id)
	must(err)
	if get(generated.Id).SourceExpiresAt != 0 {
		t.Fatal("saving disabled rules started clock")
	}
	cfg.Enabled = true
	cfg, err = SaveRetentionPolicy(cfg, user.Id)
	must(err)
	if _, err := ConfirmLegacyMigration(ctx, cursor, report.Revision, actor); !errors.Is(err, ErrLegacyEnabled) {
		t.Fatalf("enabled: %v", err)
	}
	for id, days := range map[int]int{generated.Id: 42, uploaded.Id: 90, compose.Id: 90} {
		a := get(id)
		if a.SourceExpiresAt != cfg.CreatedAt+int64(days)*daySeconds || a.RetentionPolicy != int(cfg.Revision)+1 || a.SourceRemovedAt != 0 {
			t.Fatalf("bad deadline %+v", a)
		}
	}
	if get(saved.Id).RetentionPolicy != 0 || get(removed.Id).SourceExpiresAt != 0 {
		t.Fatal("included protected or removed source")
	}
	if err := tx.Unscoped().First(&p, p.Id).Error; err != nil || p.TrashExpiresAt != cfg.CreatedAt+30*daySeconds {
		t.Fatalf("project deadline: %+v %v", p, err)
	}
	status, err = ReadLegacyMigration(ctx, true)
	must(err)
	if !status.Enabled || status.PendingAssets != 0 || status.PendingProjects != 0 {
		t.Fatalf("activation %+v", status)
	}
	deadline := get(generated.Id).SourceExpiresAt
	cfg.Enabled = false
	cfg, err = SaveRetentionPolicy(cfg, user.Id)
	must(err)
	cfg.GeneratedDays = 10
	cfg.Enabled = true
	_, err = SaveRetentionPolicy(cfg, user.Id)
	must(err)
	if get(generated.Id).SourceExpiresAt != deadline {
		t.Fatal("second activation rewrote deadline")
	}
}

func TestAssetLabLegacyPaging(t *testing.T) {
	tx := labDB(t).Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	DB = tx
	u := User{Username: NewTaskNo()}
	if err := tx.Create(&u).Error; err != nil {
		t.Fatal(err)
	}
	projects := make([]Project, legacyProjectPage+1)
	for i := range projects {
		// 空批次且无依赖的旧项目已可正常纳入。用不合法的批次核验阻塞项目不影响分页。
		projects[i] = Project{UserId: u.Id, TrashBatch: "invalid-batch"}
	}
	if err := tx.Create(&projects).Error; err != nil {
		t.Fatal(err)
	}
	if err := tx.Where("user_id=?", u.Id).Delete(&Project{}).Error; err != nil {
		t.Fatal(err)
	}
	a, err := PreviewLegacyMigration(context.Background(), LegacyCursor{AfterAsset: -1, AfterProject: projects[0].Id - 1})
	if err != nil || !a.HasMore || a.NextAsset != -1 || a.NextProject != projects[legacyProjectPage-1].Id || a.ProjectsUnresolved != legacyProjectPage {
		t.Fatalf("page one %+v %v", a, err)
	}
	b, err := PreviewLegacyMigration(context.Background(), LegacyCursor{a.NextAsset, a.NextProject})
	if err != nil || b.HasMore || b.ProjectsScanned != 1 || b.ProjectsUnresolved != 1 {
		t.Fatalf("page two %+v %v", b, err)
	}
}
