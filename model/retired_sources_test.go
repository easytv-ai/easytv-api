package model

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"easytv-api/common"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestRetiredSourceEnrollmentGuards(t *testing.T) {
	m := useEnrollmentDB(t)
	m.ExpectBegin()
	expectEnrollmentPolicy(m, false)
	m.ExpectRollback()
	if _, err := BackfillRetiredSources(DB, 1, 0, 0, 1, []int{17}); !errors.Is(err, ErrPurgePaused) {
		t.Fatalf("disabled: %v", err)
	}
	m.ExpectBegin()
	expectEnrollmentPolicy(m, true)
	m.ExpectRollback()
	if _, err := BackfillRetiredSources(DB, 1, 0, 0, 2, []int{17}); !errors.Is(err, ErrRetentionConflict) {
		t.Fatalf("stale revision: %v", err)
	}
	m.ExpectBegin()
	expectEnrollmentPolicy(m, true)
	m.ExpectQuery("SELECT .* FROM .asset. .*retention_policy.*project_id=0.*source_expires_at.*library_category.*origin_project_id>0.*NOT EXISTS .*project.*user_id=.*team_id=.*id IN .*ORDER BY id LIMIT .* FOR UPDATE").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectCommit()
	report, err := BackfillRetiredSources(DB, 1, 0, 0, 1, []int{17})
	if err != nil || report.Scanned != 0 || len(report.Eligible) != 0 {
		t.Fatalf("already enrolled: %+v %v", report, err)
	}
}

func TestAssetLabRetiredSourceEnrollment(t *testing.T) {
	l := newProjectDeleteLab(t)
	ctx := context.Background()
	// 联调实例不启动自动清理。显式补登记与彻删在提醒期内均可生效。
	t.Setenv("WORKER_TAG", "retired-source-lab")
	policy, err := readPolicy(l.tx)
	l.must(err)
	policy.Revision++
	policy.Enabled = true
	now := time.Now().Unix()
	policy.AutoAfter = now + 7*daySeconds
	policy.GeneratedDays, policy.UploadDays, policy.ComposeDays, policy.GraceDays = 30, 60, 90, 30
	l.must(l.tx.Create(&policy).Error)
	currentRetention.Store(&policy)
	u := l.user()
	p := Project{UserId: u, Name: "retired"}
	l.must(l.tx.Create(&p).Error)
	other := Project{UserId: u, Name: "active"}
	l.must(l.tx.Create(&other).Error)
	legacy := func(project Project, source string) Asset {
		a := l.source(project, u, source)
		l.must(l.tx.Model(&a).UpdateColumns(map[string]any{
			"retention_policy": 0, "source_expires_at": 0, "created_at": now - 400*daySeconds,
		}).Error)
		return a
	}
	gen, upload := legacy(p, AssetSourceGenerated), legacy(p, AssetSourceUpload)
	saved, used := legacy(p, AssetSourceUpload), legacy(p, AssetSourceGenerated)
	active, never := legacy(other, AssetSourceGenerated), legacy(Project{}, AssetSourceUpload)
	registered := l.source(p, u, AssetSourceCompose)
	l.must(SetLibraryCategoryTx(l.tx, u, 0, saved.Id, "", "scene", nil))
	cv := l.canvas(other)
	_, err = HoldDraftAssets(ctx, u, 0, cv.Id, []int{used.Id})
	l.must(err)
	l.must(TrashProject(u, p.Id))
	plan := l.preview(p, u, "")
	l.assertCount(&Asset{}, 4, "project_id=? AND source_expires_at=0", p.Id)
	l.must(ConfirmProjectPurge(ctx, u, 0, p.Id, plan.Revision, false))
	l.assertCount(&Asset{}, 1, "id=? AND source_expires_at=?", registered.Id, registered.SourceExpiresAt)
	l.assertCount(&Asset{}, 4, "id IN ? AND source_expires_at=0", []int{used.Id, saved.Id, active.Id, never.Id})
	for id, days := range map[int]int64{gen.Id: 30, upload.Id: 60} {
		l.assertCount(&Asset{}, 1, "id=? AND origin_project_id=? AND project_id=0 AND retention_policy=? AND source_expires_at BETWEEN ? AND ?",
			id, p.Id, policy.Revision+1, now+days*daySeconds, time.Now().Unix()+days*daySeconds)
	}
	list, n, err := GetAssets(AssetFilter{UserId: u, Space: true, Source: AssetSourceGenerated, Retention: "expiring"}, &common.PageInfo{Page: 1, PageSize: 20})
	l.must(err)
	if n != 2 || len(list) != 2 {
		t.Fatalf("expected generated and compose records in expiring, got %d", n)
	}
	// 模拟旧版彻删留下的素材。只读预览、过期策略版本、重复确认都不能改写期限。
	l.must(l.tx.Model(&gen).UpdateColumns(map[string]any{"retention_policy": 0, "source_expires_at": 0}).Error)
	report, err := BackfillRetiredSources(l.tx, u, 0, 0, 0, nil)
	l.must(err)
	if !slices.Equal(report.Eligible, []int{gen.Id}) || report.Protected != 1 {
		t.Fatalf("preview: %+v", report)
	}
	l.assertCount(&Asset{}, 1, "id=? AND source_expires_at=0", gen.Id)
	ids := []int{gen.Id, used.Id, saved.Id, registered.Id, never.Id, active.Id}
	report, err = BackfillRetiredSources(l.tx, u, 0, 0, policy.Revision, ids)
	l.must(err)
	if !slices.Equal(report.Eligible, []int{gen.Id}) {
		t.Fatalf("backfill: %+v", report)
	}
	report, err = BackfillRetiredSources(l.tx, u, 0, 0, policy.Revision, ids)
	l.must(err)
	if len(report.Eligible) != 0 {
		t.Fatalf("already registered: %+v", report)
	}
	l.assertCount(&Asset{}, 1, "id=? AND source_expires_at>=? AND source_removed_at IS NULL", gen.Id, now+30*daySeconds)
	// 无原项目的来源须单独选择。真实到期日早于或晚于通知窗口都在同一个列表中。
	report, err = BackfillUnassignedSources(l.tx, u, 0, 0, 0, nil)
	l.must(err)
	if !slices.Equal(report.Eligible, []int{never.Id}) {
		t.Fatalf("unassigned preview: %+v", report)
	}
	l.assertCount(&Asset{}, 1, "id=? AND source_expires_at=0", never.Id)
	report, err = BackfillUnassignedSources(l.tx, u, 0, 0, policy.Revision, ids)
	l.must(err)
	if !slices.Equal(report.Eligible, []int{never.Id}) {
		t.Fatalf("unassigned backfill: %+v", report)
	}
	l.assertCount(&Asset{}, 1, "id=? AND source_expires_at>=? AND origin_project_id=0", never.Id, now+60*daySeconds)
	list, n, err = GetAssets(AssetFilter{UserId: u, Space: true, Source: AssetSourceUpload, Retention: "expiring", Unassigned: true}, &common.PageInfo{Page: 1, PageSize: 20})
	l.must(err)
	if n != 2 || len(list) != 2 || list[0].RetentionStatus != "expiring" || list[1].RetentionStatus != "expiring" {
		t.Fatalf("expected both upload countdowns, got %d", n)
	}
	report, err = BackfillUnassignedSources(l.tx, u, 0, 0, policy.Revision, ids)
	l.must(err)
	if len(report.Eligible) != 0 {
		t.Fatal("unassigned deadline rewritten")
	}
}
