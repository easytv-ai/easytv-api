package model

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// 与线上相同的 MySQL 锁、引用投影和清理入口。使用独立联调库，结束即回滚。
func TestAssetLabDraftAndExplicitCleanup(t *testing.T) {
	tx := labDB(t).Begin()
	defer tx.Rollback()
	DB = tx
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(tx.Error)
	u := User{Username: NewTaskNo()}
	must(tx.Create(&u).Error)
	p := Project{UserId: u.Id, Name: "draft origin"}
	must(tx.Create(&p).Error)
	cv := Canvas{UserId: u.Id, ProjectId: p.Id, Graph: `{"nodes":[]}`}
	must(tx.Create(&cv).Error)
	add := func(src string) Asset {
		key := "draft-" + NewTaskNo()
		a := Asset{UserId: u.Id, ProjectId: p.Id, Type: AssetTypeImage, Source: src, Size: 19, Url: "/upload/" + key, StorageKey: key}
		f, err := BeginStorageFile(tx, "local", "synthetic", "", key)
		must(err)
		must(FinishStorageFile(tx, f.Id, a.Url, digest(key), a.Size, true))
		must(a.InsertTx(tx))
		must(tx.Model(&a).UpdateColumn("created_at", time.Now().Unix()-120*daySeconds).Error)
		must(tx.First(&a, a.Id).Error)
		return a
	}
	a, b := add(AssetSourceGenerated), add(AssetSourceUpload)
	tk := GenerationTask{TaskNo: NewTaskNo(), UserId: u.Id, ProjectId: p.Id, Status: TaskStatusSucceeded, Type: TaskTypeImage, ResultAssetId: a.Id, ResultUrl: a.Url}
	must(tx.Create(&tk).Error)
	ctx := context.Background()
	preview := func(tag string) []AssetCleanupItem {
		t.Helper()
		res, err := PreviewAssetCleanup(ctx, u.Id, 0, AssetCleanupFilters{tag}, 0)
		must(err)
		return res.Items
	}
	if items := preview("unused"); len(items) != 0 {
		t.Fatalf("active sources shown by default: %+v", items)
	}
	if items := preview("unused_project"); len(items) != 2 || items[0].ProjectId != p.Id || items[0].OriginProjectName != p.Name ||
		items[0].Url != b.Url || items[1].Url != a.Url {
		t.Fatalf("project identity: %+v", items)
	}
	missing, err := HoldDraftAssets(ctx, u.Id, 0, cv.Id, []int{a.Id, 999999999})
	must(err)
	if !slices.Equal(missing, []int{999999999}) || len(preview("unused_project")) != 2 {
		t.Fatal("partial draft accepted")
	}
	if _, err = HoldDraftAssets(ctx, u.Id+1, 0, cv.Id, []int{a.Id}); err == nil {
		t.Fatal("foreign draft accepted")
	}
	for range 2 {
		missing, err = HoldDraftAssets(ctx, u.Id, 0, cv.Id, []int{b.Id})
		must(err)
		if len(missing) != 0 {
			t.Fatalf("unexpected missing: %v", missing)
		}
	}
	if items := preview("unused_project"); len(items) != 1 || items[0].Id != a.Id {
		t.Fatalf("draft can be removed: %+v", items)
	}
	res, err := ConfirmAssetCleanupWithFiles(ctx, u.Id, 0, AssetCleanupFilters{"unused_project"}, []int{a.Id, b.Id}, func(StorageFile) bool { return true })
	must(err)
	if !slices.Equal(res.QueuedIDs, []int{a.Id}) || !slices.Equal(res.Missing, []int{b.Id}) || len(res.KeptIDs) != 0 {
		t.Fatalf("late draft ignored: %+v", res)
	}
	var after GenerationTask
	must(tx.First(&after, tk.Id).Error)
	must(MaskRemovedTaskOutputs([]*GenerationTask{&after}))
	if after.ResultUrl != "" || after.ResultExpired || !after.ResultRemoved {
		t.Fatalf("manual removal mislabelled: %+v", after)
	}
	must(tx.Model(&cv).Update("graph", fmt.Sprintf(`{"nodes":[{"data":{"asset_ids":["%d"]}}]}`, b.Id)).Error)
	var n int64
	must(tx.Model(&StorageFileRef{}).Where("owner_type='canvas_draft' AND owner_id=?", cv.Id).Count(&n).Error)
	if n != 0 {
		t.Fatal("saved draft still held")
	}
	r := AssetRemovalRequest{Scope: AssetSourceUpload, IDs: []int{b.Id}, PurgeIDs: []int{b.Id}, PurgeFiles: true}
	res, err = r.Apply(ctx, u.Id, 0, func(StorageFile) bool { return true })
	must(err)
	if !slices.Equal(res.KeptIDs, []int{b.Id}) || len(res.QueuedIDs) != 0 {
		t.Fatal("saved file not protected")
	}
	must(tx.First(&b, b.Id).Error)
	if b.Url == "" || b.SourceRemoveReason != "manual" {
		t.Fatal("expected history removed, original retained")
	}
	c := add(AssetSourceUpload)
	_, err = HoldDraftAssets(ctx, u.Id, 0, cv.Id, []int{c.Id})
	must(err)
	must(tx.Model(&StorageFileRef{}).Where("owner_type='canvas_draft' AND owner_id=?", cv.Id).UpdateColumn("updated_at", time.Now().Unix()-601).Error)
	if items := preview("unused_project"); len(items) != 1 || items[0].Id != c.Id {
		t.Fatalf("expired draft changed usage time: %+v", items)
	}
	must(tx.Model(&cv).Update("thumbnail_url", c.Url).Error)
	must(tx.Model(&cv).Update("thumbnail_url", b.Url).Error)
	flags, err := lifecycleState(tx, []int{c.Id})
	must(err)
	if flags[c.Id].Used || flags[c.Id].Released <= 0 {
		t.Fatalf("thumbnail release not recorded: %+v", flags)
	}
	must(TrashProject(u.Id, p.Id))
	must(DecorateAssetDetail(&c, u.Id))
	if !c.ProjectRecovering || !c.Protected {
		t.Fatal("unassigned item in a recoverable project not protected")
	}
	target, err := ComposeOutputCanvas(&ComposeJob{CanvasId: cv.Id, UserId: u.Id})
	must(err)
	if target.ProjectId != p.Id {
		t.Fatal("lost project while rendering")
	}
}
