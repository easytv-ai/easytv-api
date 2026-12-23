package model

import (
	"context"
	"easytv-api/common"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestRetentionPreviewIncludesCountdownOutsideNotice(t *testing.T) {
	m := cleanupDB(t)
	defer currentRetention.Store(currentRetention.Load())
	expectEnrollmentPolicy(m, true)
	m.ExpectBegin()
	a, f, ref := purgeFixture()
	deadline := time.Now().Unix() + 30*daySeconds
	// 试算不带提醒截止时间参数，清理时仍需按到期时间单独筛选。
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*source_expires_at>0.*ORDER BY source_expires_at, id LIMIT 501$").
		WithArgs("generated", "compose", "upload", "import").
		WillReturnRows(sqlmock.NewRows([]string{"id", "file_id", "storage_key", "url", "size", "source", "retention_policy", "source_expires_at"}).
			AddRow(a.Id, a.FileId, a.StorageKey, a.Url, a.Size, a.Source, 2, deadline))
	m.ExpectQuery("SELECT id,.* AS released FROM .asset.").WillReturnRows(sqlmock.NewRows([]string{"id", "used"}).AddRow(a.Id, false))
	for _, table := range legacyProtectionTables {
		m.ExpectQuery("SELECT .* FROM ." + table + ". WHERE ").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	m.ExpectQuery("SELECT .* FROM .storage_file. ").WillReturnRows(mediaFileRows(f, FileReady, 0))
	m.ExpectQuery("SELECT .* FROM .storage_file_ref. ").WillReturnRows(sqlmock.NewRows([]string{"owner_type", "owner_id", "file_id", "slot", "url_hash", "active"}).
		AddRow(ref.OwnerType, ref.OwnerId, ref.FileId, ref.Slot, ref.URLHash, ref.Active))
	m.ExpectQuery("SELECT id, .* AS pinned FROM .asset.").WillReturnRows(sqlmock.NewRows([]string{"id", "pinned"}).AddRow(a.Id, false))
	m.ExpectCommit()
	got, err := PreviewRetention(context.Background())
	if err != nil || got != (RetentionPreview{Scanned: 1, Expiring: 1}) {
		t.Fatalf("preview %+v, err=%v", got, err)
	}
}

func TestRetentionDeadlines(t *testing.T) {
	p := DefaultRetentionPolicy()
	if !p.valid() || p.Enabled {
		t.Fatal(p)
	}
	for source, days := range map[string]int{AssetSourceUpload: 90, AssetSourceGenerated: 30, AssetSourceImport: 90, AssetSourceCompose: 90} {
		a := Asset{ProjectId: 12, CreatedAt: 1, Source: source}
		p.initialize(&a)
		if a.OriginProjectId != 12 || a.SourceExpiresAt != 1+int64(days)*daySeconds {
			t.Fatal(a)
		}
		release := 180 * daySeconds
		if retentionDeadline(a, release, p) != release+30*daySeconds {
			t.Fatal("last saved reference must restart protection")
		}
	}
	if retentionDeadline(Asset{SourceExpiresAt: 1}, 100, p) != 0 {
		t.Fatal("legacy data should not expire")
	}
	p.GraceDays = 29
	if p.valid() {
		t.Fatal("minimum protection lost")
	}
}

func TestRetireSingleOutput(t *testing.T) {
	a := Asset{Id: 5, Url: "/5"}
	for _, c := range []struct {
		src, want string
		pack      bool
	}{
		{`{"srt_asset_id":5,"srt_url":"/5","voice_asset_id":6,"voice_url":"/6"}`, `{"srt_asset_id":0,"srt_url":"","voice_asset_id":6,"voice_url":"/6"}`, true},
		{`[{"asset_id":5,"url":"/5"},{"asset_id":6,"url":"/6"}]`, `[{"asset_id":0,"url":""},{"asset_id":6,"url":"/6"}]`, false},
	} {
		got, changed, err := clearOutputFields(c.src, a, c.pack)
		if got != c.want || !changed || err != nil {
			t.Fatalf("%s %v", got, err)
		}
	}
	if _, _, err := clearOutputFields(`[{"asset_id":5,"url":"/other"}]`, a, false); err == nil {
		t.Fatal("mismatch should be protected")
	}
}

// Isolated test database only. Never invoke an actual storage provider.
func TestAssetLabLifecycle(t *testing.T) {
	tx := labDB(t).Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	DB = tx
	old := currentRetention.Load()
	defer currentRetention.Store(old)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := DefaultRetentionPolicy()
	p.Enabled = true
	p.Revision = time.Now().Unix()
	must(tx.Create(&p).Error)
	currentRetention.Store(&p)
	user := User{Username: NewTaskNo()}
	must(tx.Create(&user).Error)
	now := time.Now().Unix()
	add := func(src string) Asset {
		k := "fixture-" + NewTaskNo()
		a := Asset{Type: "image", Source: src, UserId: user.Id, Size: 22, StorageKey: k, Url: "/upload/" + k}
		f, err := BeginStorageFile(tx, "local", "lab", "", ""+k)
		must(err)
		must(FinishStorageFile(tx, f.Id, a.Url, digest(k), a.Size, true))
		must(a.InsertTx(tx))
		must(tx.Model(&a).Updates(map[string]any{"created_at": now - 100*daySeconds, "source_expires_at": now - 1}).Error)
		must(tx.First(&a, a.Id).Error)
		return a
	}
	orphan := add(AssetSourceGenerated)
	pinned := add(AssetSourceGenerated)
	saved := add(AssetSourceUpload)
	must(SetLibraryCategoryTx(tx, user.Id, 0, saved.Id, "", "scene", nil))
	graph := fmt.Sprintf(`{"nodes":[{"data":{"assetId":%d}}],"edges":[]}`, pinned.Id)
	cv := Canvas{Graph: graph, UserId: user.Id}
	must(tx.Create(&cv).Error)
	task := GenerationTask{TaskNo: NewTaskNo(), UserId: user.Id, Status: TaskStatusSucceeded, ResultAssetId: orphan.Id, ResultUrl: orphan.Url, CostPoints: 123, Type: "image"}
	must(tx.Create(&task).Error)
	page := &common.PageInfo{Page: 1, PageSize: 100}
	filter := AssetFilter{UserId: user.Id, Space: true, Source: "generated", Retention: "unused"}
	rows, n, err := GetAssets(filter, page)
	must(err)
	if len(rows) != 1 || n != 1 || rows[0].Id != orphan.Id {
		t.Fatalf("unused %d %#v", n, rows)
	}
	var all []Asset
	must(tx.Where("user_id=?", user.Id).Find(&all).Error)
	preview := RetentionPreview{}
	must(checkLifecyclePage(tx, p, now, all, &preview, map[int]bool{}))
	if preview.Eligible != 1 || preview.Protected != 2 || preview.Bytes != 22 {
		t.Fatalf("dry run %+v", preview)
	}
	must(checkLifecyclePage(tx, p, now, all, nil, nil))
	filter.Retention = "expired"
	rows, n, err = GetAssets(filter, page)
	must(err)
	if n != 1 || rows[0].Url != "" || rows[0].Id != orphan.Id {
		t.Fatalf("expired %d %+v", n, rows)
	}
	output := task
	must(MaskRemovedTaskOutputs([]*GenerationTask{&output}))
	if output.ResultUrl != "" || !output.ResultExpired {
		t.Fatal("download link remains")
	}
	must(tx.Model(&cv).Update("graph", `{"nodes":[]}`).Error)
	must(checkLifecyclePage(tx, p, now, []Asset{pinned}, nil, nil))
	must(tx.First(&pinned, pinned.Id).Error)
	if pinned.SourceExpiresAt < now+30*daySeconds || pinned.SourceRemovedAt != 0 {
		t.Fatal("lost protection on reference release")
	}
	// 活跃项目中的未收录、零引用来源不参与自动清理。旧任务仅能由结果和画布反查项目。
	project := Project{UserId: user.Id, Name: "keep"}
	must(tx.Create(&project).Error)
	must(tx.Model(&cv).Update("project_id", project.Id).Error)
	legacy := add(AssetSourceGenerated)
	must(tx.Create(&GenerationTask{TaskNo: NewTaskNo(), UserId: user.Id, CanvasId: cv.Id, Status: TaskStatusSucceeded, ResultAssetId: legacy.Id, ResultUrl: legacy.Url, Type: "image"}).Error)
	linked := []Asset{legacy}
	for _, source := range []string{AssetSourceGenerated, AssetSourceUpload, AssetSourceCompose} {
		a := add(source)
		must(tx.Model(&a).Update("project_id", project.Id).Error)
		linked = append(linked, a)
	}
	linkedIDs := []int{legacy.Id, linked[1].Id, linked[2].Id, linked[3].Id}
	var count int64
	must(lifecycleCandidates(tx, now).Where("id IN ?", linkedIDs).Count(&count).Error)
	if count != 0 {
		t.Fatal("project asset selected for automatic expiry")
	}
	preview = RetentionPreview{}
	must(checkLifecyclePage(tx, p, now, linked, &preview, map[int]bool{}))
	if preview.Protected != len(linked) || preview.Eligible != 0 {
		t.Fatalf("unsafe preview %+v", preview)
	}
	must(checkLifecyclePage(tx, p, now, linked, nil, nil))
	must(tx.Model(&Asset{}).Where("id IN ? AND source_removed_at IS NULL", linkedIDs).Count(&count).Error)
	if count != int64(len(linked)) {
		t.Fatal("lost project record")
	}
	filter.ProjectId, filter.Retention = project.Id, "expiring"
	_, n, err = GetAssets(filter, page)
	must(err)
	if n != 0 {
		t.Fatalf("unexpected project reminders %d", n)
	}
	filter.Retention = "unused"
	rows, n, err = GetAssets(filter, page)
	must(err)
	if n != 3 || len(rows) != 3 || rows[0].RetentionStatus != "project" || rows[0].Protected || rows[0].SourceExpiresAt != 0 {
		t.Fatalf("manual selection: %d %+v", n, rows)
	}
	req := AssetRemovalRequest{Scope: AssetSourceUpload, IDs: []int{linked[2].Id}, PurgeFiles: true, PurgeIDs: []int{linked[2].Id}}
	removed, err := req.Apply(context.Background(), user.Id, 0, func(StorageFile) bool { return true })
	must(err)
	if len(removed.PendingFileIDs) != 1 || removed.PendingFileIDs[0] != linked[2].FileId {
		t.Fatal("project prevented explicit removal of the last unused entry")
	}
	must(tx.Model(&orphan).Updates(map[string]any{"source_removed_at": now - 32*daySeconds, "recycle_after": now - 1}).Error)
	result, err := purgeAssets(context.Background(), user.Id, 0, []int{orphan.Id}, purgeRemovedSource, func(StorageFile) bool { return true })
	must(err)
	if len(result.Queued) != 1 {
		t.Fatalf("not queued %+v", result)
	}
	var after GenerationTask
	must(tx.First(&after, task.Id).Error)
	if !after.ResultExpired || after.ResultUrl != "" || after.CostPoints != 123 || after.Status != TaskStatusSucceeded {
		t.Fatal("billing or retention state")
	}
	// 旧画布文档可能从未写入过文件投影。即使到期，当文件只被 URL 引用时仍保留历史。
	older := add(AssetSourceUpload)
	must(tx.Exec("UPDATE canvas SET thumbnail_url=? WHERE id=?", older.Url, cv.Id).Error)
	must(checkLifecyclePage(tx, p, now, []Asset{older}, nil, nil))
	must(tx.First(&older, older.Id).Error)
	if older.SourceRemovedAt > 0 {
		t.Fatal("URL-only legacy canvas lost its source")
	}
	// Disabling scheduled expiry still honors explicit user removal.
	p.Enabled = false
	p, err = SaveRetentionPolicy(p, user.Id)
	must(err)
	manual := add(AssetSourceGenerated)
	task = GenerationTask{TaskNo: NewTaskNo(), UserId: user.Id, Status: TaskStatusSucceeded, ResultAssetId: manual.Id, ResultUrl: manual.Url, Type: "image"}
	must(tx.Create(&task).Error)
	must(tx.Model(&manual).Updates(map[string]any{"source_removed_at": now - 32*daySeconds, "source_remove_reason": "manual", "recycle_after": now - 1}).Error)
	result, err = purgeAssets(context.Background(), user.Id, 0, []int{manual.Id}, purgeRemovedSource, func(StorageFile) bool { return true })
	must(err)
	if len(result.Queued) != 1 {
		t.Fatalf("manual removal left a task pointer: %+v", result)
	}
}

func TestAssetLabProjectRemovalOptions(t *testing.T) {
	for _, mode := range []string{"automatic", "manual", "manual_remove_unused", "manual_purge_files"} {
		t.Run(mode, func(t *testing.T) { checkLabProjectSources(t, mode) })
	}
}

func checkLabProjectSources(t *testing.T, mode string) {
	tx := labDB(t).Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	DB = tx
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	user := User{Username: NewTaskNo()}
	must(tx.Create(&user).Error)
	a := Project{UserId: user.Id, Name: "origin"}
	b := Project{UserId: user.Id, Name: "reuse"}
	must(tx.Create(&a).Error)
	must(tx.Create(&b).Error)
	add := func() Asset {
		key := "origin-" + NewTaskNo()
		item := Asset{ProjectId: a.Id, UserId: user.Id, Type: "image", Source: "upload", Url: "/upload/" + key, StorageKey: key, Size: 22}
		file, err := BeginStorageFile(tx, "local", "lab", "", key)
		must(err)
		must(FinishStorageFile(tx, file.Id, item.Url, digest(key), 22, true))
		must(item.InsertTx(tx))
		return item
	}
	saved, used, unused := add(), add(), add()
	must(SetLibraryCategoryTx(tx, user.Id, 0, saved.Id, "", "scene", nil))
	addGraph := func(id, asset int) {
		graph := fmt.Sprintf(`{"nodes":[{"id":"one","data":{"assetId":%d}}],"edges":[]}`, asset)
		must(tx.Create(&Canvas{ProjectId: id, UserId: user.Id, Graph: graph}).Error)
	}
	addGraph(a.Id, unused.Id)
	addGraph(b.Id, used.Id)
	must(TrashProject(user.Id, a.Id))
	ctx := context.Background()
	purgeFiles := mode == "manual_purge_files"
	removeUnused := mode == "manual_remove_unused" || purgeFiles
	if mode == "automatic" {
		var trash Project
		must(tx.Unscoped().First(&trash, a.Id).Error)
		request := projectPurgeRequest{batch: trash.TrashBatch, policy: trash.TrashPolicy, cutoff: time.Now().Unix() - daySeconds, expires: trash.TrashExpiresAt}
		if err := request.execute(tx, user.Id, 0, a.Id); err != ErrProjectPurgeChanged {
			t.Fatalf("premature expiry %v", err)
		}
		request.expires = time.Now().Unix() - 1
		must(tx.Unscoped().Model(&trash).UpdateColumns(map[string]any{"deleted_at": time.Now().Add(-40 * 24 * time.Hour), "trash_expires_at": request.expires}).Error)
		must(request.execute(tx, user.Id, 0, a.Id))
	} else {
		plan, err := PreviewProjectPurge(ctx, user.Id, 0, a.Id)
		must(err)
		if plan.Unused != 1 || plan.InUse != 1 || plan.Library != 1 || plan.Total != 3 || plan.Revision == "" {
			t.Fatalf("plan %+v", plan)
		}
		must(SetLibraryCategoryTx(tx, user.Id, 0, unused.Id, "", "prop", nil))
		if err := ConfirmProjectPurge(ctx, user.Id, 0, a.Id, plan.Revision, true); err != ErrProjectPurgeChanged {
			t.Fatalf("stale preview: %v", err)
		}
		if err := SetLibraryCategoryTx(tx, user.Id, 0, unused.Id, "prop", "", nil); err != ErrLibraryChanged {
			t.Fatalf("unlist while recovering: %v", err)
		}
		skipped, err := RemoveAssetRecords(user.Id, 0, AssetSourceUpload, []int{unused.Id})
		must(err)
		if len(skipped.Removed) != 0 || len(skipped.Missing) != 1 {
			t.Fatal("removed source during project recovery")
		}
		must(RestoreProject(user.Id, a.Id))
		must(SetLibraryCategoryTx(tx, user.Id, 0, unused.Id, "prop", "", nil))
		must(TrashProject(user.Id, a.Id))
		plan, err = PreviewProjectPurge(ctx, user.Id, 0, a.Id)
		must(err)
		if purgeFiles {
			ids, err := ConfirmProjectFilePurge(ctx, user.Id, 0, a.Id, plan.Revision, func(StorageFile) bool { return true })
			must(err)
			var f StorageFile
			must(tx.Where("storage_key=?", unused.StorageKey).First(&f).Error)
			if len(ids) != 1 || ids[0] != f.Id || f.State != FilePurgePending || f.PurgeAssetId != unused.Id {
				t.Fatalf("expected only the unused original to be queued, got %v, state=%s", ids, f.State)
			}
		} else {
			must(ConfirmProjectPurge(ctx, user.Id, 0, a.Id, plan.Revision, removeUnused))
		}
	}
	list, n, err := GetAssets(AssetFilter{UserId: user.Id, Space: true, Source: "upload", ProjectState: "deleted"}, &common.PageInfo{Page: 1, PageSize: 100})
	must(err)
	want := 3
	if removeUnused {
		want--
	}
	if n != int64(want) || len(list) != want {
		t.Fatalf("deleted-origin filter returned %d", n)
	}
	for _, v := range list {
		if v.OriginProjectName != a.Name || v.ProjectId != 0 || v.OriginProjectId != a.Id || (v.Id != unused.Id && !v.Protected) {
			t.Fatalf("lost protections %+v", v)
		}
	}
	if purgeFiles {
		var n int64
		must(tx.Unscoped().Model(&Asset{}).Where("id=?", unused.Id).Count(&n).Error)
		if n != 0 {
			t.Fatal("confirmed unused record retained")
		}
	} else {
		var kept Asset
		must(tx.First(&kept, unused.Id).Error)
		if removeUnused {
			if kept.SourceRemovedAt == 0 || kept.SourceRemoveReason != "project" || kept.RecycleAfter <= time.Now().Unix() {
				t.Fatal("missing protection period for legacy request")
			}
		} else if kept.SourceRemovedAt != 0 || kept.SourceExpiresAt != unused.SourceExpiresAt || kept.LastUnreferencedAt < unused.CreatedAt {
			t.Fatal("project removal changed source lifetime without consent")
		}
	}
	_, err = AdditionalProtection(user.Id, 0, used.Id)
	must(err)
	ref := fmt.Sprintf(`[{"asset_id":%d,"role":"image"}]`, saved.Id)
	task := GenerationTask{TaskNo: NewTaskNo(), UserId: user.Id, Status: TaskStatusFailed, Type: TaskTypeImage, Inputs: ref, Params: `{"seed":456}`, FinishedAt: time.Now().Unix() - 31*daySeconds}
	must(task.Insert())
	p := DefaultRetentionPolicy()
	p.Enabled = true
	p.Revision = time.Now().Unix()
	must(tx.Create(&p).Error)
	_, err = SweepRetryMedia(ctx, p, 0)
	must(err)
	var after GenerationTask
	must(tx.First(&after, task.Id).Error)
	if !after.ResultExpired || after.Inputs != `[{"role":"image"}]` || after.Params != `{"seed":456}` {
		t.Fatalf("retry snapshot %+v", after)
	}

}

func TestAssetLabPolicyAndReadOnlyPreview(t *testing.T) {
	tx := labDB(t).Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	DB = tx
	old := currentRetention.Load()
	defer currentRetention.Store(old)
	before, err := ReadRetentionPolicy()
	if err != nil {
		t.Fatal(err)
	}
	next, err := SaveRetentionPolicy(before, 1)
	if err != nil || next.Revision != before.Revision+1 || next.ActorID != 1 {
		t.Fatalf("save %+v %v", next, err)
	}
	if _, err = SaveRetentionPolicy(before, 2); err != ErrRetentionConflict {
		t.Fatalf("stale revision %v", err)
	}
	next.Enabled = true
	active, err := SaveRetentionPolicy(next, 1)
	if err != nil || active.AutoAfter != active.CreatedAt+int64(active.NoticeDays)*daySeconds ||
		active.AutomaticDue(active.CreatedAt) || !active.AutomaticDue(active.AutoAfter) {
		t.Fatalf("activation notice %+v %v", active, err)
	}
	if _, err = PreviewRetention(context.Background()); err != nil {
		t.Fatal(err)
	}
}
