package model

import (
	"context"
	"testing"
	"time"

	"easytv-api/common"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestAssetOriginList(t *testing.T) {
	m := useEnrollmentDB(t)
	m.ExpectQuery("SELECT count.*FROM .asset. LEFT JOIN .*src_team=asset.team_id.*user_id = .* AND team_id = 0").
		WillReturnRows(sqlmock.NewRows([]string{"total"}).AddRow(5))
	m.ExpectQuery("SELECT asset.\\*, src_name, .* AS bucket FROM .asset. LEFT JOIN .*ORDER BY created_at desc, id desc").
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "project_id", "origin_project_id", "origin_project_name", "src_name", "recovering", "bucket"}).
			AddRow(5, 1, 12, 0, "", "current", false, 12).
			AddRow(4, 1, 10, 0, "", "keep", true, 0).
			AddRow(3, 1, 9, 0, "", "follow", true, -1).
			AddRow(2, 1, 0, 7, "archive", nil, false, 0).
			AddRow(1, 1, 0, 0, "", nil, false, 0))
	m.ExpectQuery("SELECT id,.* AS used,.* AS project_retained,.* AS released FROM .asset.").WillReturnRows(sqlmock.NewRows([]string{"id", "used", "project_retained", "released"}).
		AddRow(5, false, true, 0).AddRow(4, false, true, 0).AddRow(3, true, true, 0))
	list, n, err := GetAssets(AssetFilter{UserId: 1, Space: true, Source: AssetSourceUpload}, &common.PageInfo{Page: 1, PageSize: 20})
	if err != nil || n != 5 || len(list) != 5 {
		t.Fatalf("list: %v %d %v", list, n, err)
	}
	if list[0].RetentionStatus != "project" || list[1].RetentionStatus != "recovering" || list[2].RetentionStatus != "in_use" {
		t.Fatal("project recovery and active references must be distinguishable")
	}
	for i, want := range []struct {
		state, name     string
		project, origin int
		protected       bool
	}{
		{"active", "current", 12, 12, false}, {"deleted", "keep", 0, 10, true}, {"trashed", "follow", 0, 9, true},
		{"deleted", "archive", 0, 7, false}, {"unassigned", "", 0, 0, false},
	} {
		a := list[i]
		if a.ProjectState != want.state || a.OriginProjectName != want.name || a.ProjectId != want.project || a.OriginProjectId != want.origin || a.Protected != want.protected {
			t.Fatalf("wrong projection: %+v", a)
		}
	}
}

func TestProjectStopsAutomaticExpiryOnly(t *testing.T) {
	m := useEnrollmentDB(t)
	defer currentRetention.Store(currentRetention.Load())
	p := DefaultRetentionPolicy()
	p.Enabled, p.Revision = true, 1
	currentRetention.Store(&p)
	now := time.Now().Unix()
	var assets []*Asset
	for i := 1; i <= 3; i++ {
		assets = append(assets, &Asset{Id: i, Source: AssetSourceGenerated, RetentionPolicy: 1, SourceExpiresAt: now - 1})
	}
	// 项目保留、无来源、已解除项目保护但尚在宽限期。
	assets[0].ProjectId, assets[2].LastUnreferencedAt = 5, now
	flags := sqlmock.NewRows([]string{"id", "used", "project_retained", "released"}).
		AddRow(1, false, true, 0).AddRow(2, false, false, 0).AddRow(3, false, false, 0)
	m.ExpectQuery("SELECT id,.* AS project_retained,.* AS released FROM .*generation_task.*canvas").WillReturnRows(flags)
	if err := decorateLifecycle(assets, AssetFilter{}); err != nil {
		t.Fatal(err)
	}
	if assets[0].RetentionStatus != "project" || assets[0].Protected || assets[0].SourceExpiresAt != 0 ||
		assets[1].RetentionStatus != "expiring" || assets[2].RetentionStatus != "expiring" || assets[2].SourceExpiresAt != now+30*daySeconds {
		t.Fatalf("wrong deadlines: %+v %+v %+v", *assets[0], *assets[1], *assets[2])
	}
	assets[0].SourceExpiresAt = now - 1
	m.ExpectQuery("SELECT asset.id AS asset_id,.*AS project_retained,.*FROM asset").WillReturnRows(
		sqlmock.NewRows([]string{"asset_id", "project_retained"}).AddRow(1, true).AddRow(2, false).AddRow(3, false))
	usage, err := AdminAssetRetention(context.Background(), assets)
	if err != nil || !usage[1].ProjectRetained || usage[1].ExpiresAt != 0 || usage[2].ExpiresAt != now-1 || usage[3].ExpiresAt != now+30*daySeconds {
		t.Fatalf("admin deadlines: %+v %v", usage, err)
	}

	// 旧规则已过期、用户主动移除、普通到期，三者没有任何实际引用。
	removed := []Asset{*assets[0], *assets[0], *assets[1]}
	for i, reason := range []string{"expired", "manual", "expired"} {
		removed[i].Id, removed[i].SourceRemoveReason, removed[i].SourceRemovedAt = i+1, reason, now-40*daySeconds
	}
	expectEnrollmentPolicy(m, true)
	m.ExpectQuery("SELECT id,.*AS project_retained,.* AS released").WillReturnRows(sqlmock.NewRows([]string{"id", "used", "project_retained", "released"}).
		AddRow(1, false, true, 0).AddRow(2, false, true, 0).AddRow(3, false, false, 0))
	protected := map[int]bool{}
	// expectEnrollmentPolicy 的启用提醒期尚未结束，旧自动过期项同样等待。
	if err := recheckSourceRetention(DB, removed, now, protected); err != nil || !protected[1] || protected[2] || !protected[3] {
		t.Fatalf("project retention leaked into manual removal: %v %v", protected, err)
	}
}

func TestDeletedProjectExpiryVisibility(t *testing.T) {
	m := useEnrollmentDB(t)
	defer currentRetention.Store(currentRetention.Load())
	p := DefaultRetentionPolicy()
	now := time.Now().Unix()
	for _, enabled := range []bool{true, false} {
		p.Enabled = enabled
		currentRetention.Store(&p)
		rows := sqlmock.NewRows([]string{"id", "used", "project_retained", "released"})
		var assets []*Asset
		for i := 1; i <= 7; i++ {
			assets = append(assets, &Asset{Id: i, OriginProjectId: 7, RetentionPolicy: 1, SourceExpiresAt: now - 1, LastUnreferencedAt: now})
			rows.AddRow(i, i == 3, i == 5, 0)
		}
		assets[1].SourceExpiresAt = now + 90*daySeconds
		assets[3].LibraryCategory = "scene"
		assets[4].Protected = true // 仍可恢复
		assets[5].RetentionPolicy = 0
		assets[6].OriginProjectId = 0 // 从未关联项目，也应立即显示倒计时
		m.ExpectQuery("SELECT id,.* AS project_retained,.* AS released").WillReturnRows(rows)
		if err := decorateLifecycle(assets, AssetFilter{}); err != nil {
			t.Fatal(err)
		}
		want := []string{"expiring", "expiring", "in_use", "library", "recovering", "unknown", "expiring"}
		if !enabled {
			want[0], want[1], want[6] = "available", "available", "available"
		}
		for i, a := range assets {
			if a.RetentionStatus != want[i] || (!enabled && a.SourceExpiresAt != 0) {
				t.Fatalf("enabled=%v id=%d: status=%s deadline=%d", enabled, a.Id, a.RetentionStatus, a.SourceExpiresAt)
			}
		}
		if enabled && (assets[0].SourceExpiresAt != now+30*daySeconds || assets[1].SourceExpiresAt != now+90*daySeconds) {
			t.Fatal("early visibility must not shorten grace or original deadlines")
		}
	}
}

func TestExpiringFilterIncludesDeletedProjectOutsideNotice(t *testing.T) {
	m := useEnrollmentDB(t)
	defer currentRetention.Store(currentRetention.Load())
	p := DefaultRetentionPolicy()
	p.Enabled = true
	currentRetention.Store(&p)
	deadline := time.Now().Unix() + 30*daySeconds
	// 计数、分页都必须在未收录、未使用、项目已解除且期限有效的条件内扩展范围。
	where := "library_category.*AND NOT EXISTS.*src_id IS NULL AND COALESCE.*project_id.*=0.*retention_policy>0 AND source_expires_at>0"
	m.ExpectQuery("SELECT count.*" + where).WillReturnRows(sqlmock.NewRows([]string{"total"}).AddRow(1))
	m.ExpectQuery("SELECT asset.*" + where).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "origin_project_id", "retention_policy", "source_expires_at"}).
		AddRow(1, 1, 7, 1, deadline))
	m.ExpectQuery("SELECT id,.* AS project_retained,.* AS released").WillReturnRows(sqlmock.NewRows([]string{"id", "used", "project_retained", "released"}).
		AddRow(1, false, false, 0))
	list, total, err := GetAssets(AssetFilter{UserId: 1, Space: true, Source: AssetSourceGenerated, Retention: "expiring"}, &common.PageInfo{Page: 1, PageSize: 20})
	if err != nil || total != 1 || len(list) != 1 || list[0].ProjectState != "deleted" || list[0].RetentionStatus != "expiring" || list[0].SourceExpiresAt != deadline {
		t.Fatalf("expiring list: %v %d %v", list, total, err)
	}
}

func TestAssetGroupsRespectTeamAndFilters(t *testing.T) {
	m := useEnrollmentDB(t)
	filter := AssetFilter{Space: true, UserId: 1, TeamId: 7, Source: AssetSourceGenerated, Keyword: "demo", Type: "image"}
	where := "WHERE team_id = .*type = .*source_removed_at IS NULL.*src_name LIKE .*user_id = .*team_id = .*prompt LIKE .*asset.*deleted_at.*IS NULL"
	m.ExpectQuery("SELECT COUNT.*DISTINCT CASE.*src_owner=asset.user_id.*" + where).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	m.ExpectQuery("SELECT CASE.* AS bucket,.*COUNT.*MAX.*" + where + " GROUP BY .bucket. ORDER BY latest_at DESC, bucket DESC LIMIT .*OFFSET").
		WillReturnRows(sqlmock.NewRows([]string{"bucket", "name", "total", "latest_at"}).AddRow(-1, "", 4, 27))
	rows, n, err := GetAssetGroups(filter, &common.PageInfo{Page: 2, PageSize: 1})
	if err != nil || n != 2 || len(rows) != 1 || rows[0].ProjectId != -1 || rows[0].Total != 4 || rows[0].LatestAt != 27 {
		t.Fatalf("groups: %+v %d %v", rows, n, err)
	}
}

func TestHiddenOriginsDoNotExposeNames(t *testing.T) {
	for _, id := range []int{0, 5} {
		row := assetListRow{Asset: Asset{UserId: 3, TeamId: 4, ProjectId: id, OriginProjectId: 5, OriginProjectName: "private"}}
		if a := row.displayAsset(1); a.OriginProjectName != "" || a.ProjectId != 0 {
			t.Fatalf("leaked origin: %+v", a)
		}
	}
}

func TestLegacyTaskOriginProjection(t *testing.T) {
	row := assetListRow{Asset: Asset{UserId: 1}, SrcId: 17, SrcName: "task project", Bucket: 17}
	a := row.displayAsset(1)
	if a.ProjectId != 17 || a.OriginProjectId != 17 || a.ProjectState != "active" || a.Protected {
		t.Fatalf("legacy task did not rejoin its project: %+v", a)
	}
}
