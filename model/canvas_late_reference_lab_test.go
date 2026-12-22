package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"gorm.io/gorm"
)

// 旧标签在删除事务提交之后才保存。只写隔离事务，文件停留在待清理队列。
func TestAssetLabCanvasLateReference(t *testing.T) {
	lab := newCleanupMatrixLab(t, false)
	cv := Canvas{UserId: lab.user, Graph: `{"nodes":[]}`}
	lab.must(lab.tx.Create(&cv).Error)
	a := lab.asset(lab.object(), AssetSourceUpload, 0, nil)
	removed := lab.remove(AssetSourceUpload, a.Id)
	if !slices.Equal(removed.QueuedIDs, []int{a.Id}) {
		t.Fatalf("expected queued original: %+v", removed)
	}
	missing, err := HoldDraftAssets(context.Background(), lab.user, 0, cv.Id, []int{a.Id})
	lab.must(err)
	if !slices.Equal(missing, []int{a.Id}) {
		t.Fatal("late hold accepted")
	}
	node := func(id int) string {
		return fmt.Sprintf(`{"nodes":[{"data":{"assetId":%d}}]}`, id)
	}
	save := func(row *Canvas, graph string) error {
		_, _, err := SaveCanvasDraft(lab.user, row, row.Version, map[string]any{"graph": graph}, CanvasVersionSourceManual, "")
		return err
	}
	if err := save(&cv, node(a.Id)); !errors.Is(err, ErrAssetInTrash) {
		t.Errorf("accepted late canvas ID: %v", err)
	}
	if _, err := SaveCanvasTimeline(lab.user, cv.Id, 0, &Timeline{BgmAssetId: a.Id}); !errors.Is(err, ErrAssetInTrash) {
		t.Errorf("accepted late timeline ID: %v", err)
	}
	for _, suffix := range []string{"", "?version=1", "#preview"} {
		other := Canvas{UserId: lab.user, Graph: cv.Graph}
		lab.must(lab.tx.Create(&other).Error)
		if _, _, err := SaveCanvas(lab.user, other.Id, other.Version, map[string]any{"thumbnail_url": a.Url + suffix}); !errors.Is(err, ErrAssetInTrash) {
			t.Errorf("accepted late thumbnail %s: %v", suffix, err)
		}
	}
	var after Canvas
	lab.must(lab.tx.First(&after, cv.Id).Error)
	if after.Version != cv.Version || after.Graph != cv.Graph {
		t.Fatal("failed late save must roll back the draft")
	}
	for _, table := range []string{"canvas_version", "canvas_timeline"} {
		var n int64
		lab.must(lab.tx.Table(table).Where("canvas_id=?", cv.Id).Count(&n).Error)
		if n != 0 {
			t.Fatalf("failed save left %s rows", table)
		}
	}

	// 迁移以前已存在的旧引用可以原样编辑、保存版本和取消引用。
	old := Canvas{UserId: lab.user, Graph: node(a.Id)}
	lab.must(lab.tx.Session(&gorm.Session{SkipHooks: true}).Create(&old).Error)
	lab.must(save(&old, old.Graph))
	lab.must(lab.tx.First(&old, old.Id).Error)
	lab.must(save(&old, cv.Graph))
	// 旧版本保存过失效 ID 会留下空的引用占位和完整覆盖标记。只允许
	// 保留当时就在文档中的编号，移除后再引入同一编号仍应失败。
	placeholder := Canvas{UserId: lab.user, Graph: node(a.Id)}
	lab.must(lab.tx.Session(&gorm.Session{SkipHooks: true}).Create(&placeholder).Error)
	lab.must(syncStorageCoverage(lab.tx, "canvas", &storageProjection{Id: placeholder.Id, Graph: placeholder.Graph}, false))
	lab.must(lab.tx.Create(&StorageFileRef{OwnerType: "canvas", OwnerId: placeholder.Id, Slot: fmt.Sprintf("asset.%d", a.Id)}).Error)
	lab.must(save(&placeholder, placeholder.Graph))
	lab.must(lab.tx.First(&placeholder, placeholder.Id).Error)
	lab.must(save(&placeholder, cv.Graph))
	lab.must(lab.tx.First(&placeholder, placeholder.Id).Error)
	if err := save(&placeholder, node(a.Id)); !errors.Is(err, ErrAssetInTrash) {
		t.Errorf("reintroduced retired input: %v", err)
	}
	// 未知 ID 没有退役凭证，沿用旧版兼容策略。正常素材必须建立有效引用。
	lab.must(save(&cv, node(999999999)))
	lab.must(lab.tx.First(&cv, cv.Id).Error)
	live := lab.asset(lab.object(), AssetSourceUpload, 0, nil)
	lab.must(save(&cv, node(live.Id)))
	var bound StorageFileRef
	lab.must(lab.tx.Where("owner_type='canvas' AND owner_id=? AND active=1 AND asset_id=?", cv.Id, live.Id).Take(&bound).Error)
	if bound.FileId != live.FileId {
		t.Fatal("active file binding changed")
	}
	// 查询串仅保护原地址。不能借此认领原文件，也不能跨域匹配文件名。
	for _, url := range []string{live.Url + "?v=1", "https://outside.example" + a.Url + "#preview"} {
		lab.must(lab.tx.Model(&cv).Update("thumbnail_url", url).Error)
		var thumb StorageFileRef
		lab.must(lab.tx.Where("owner_type='canvas' AND owner_id=? AND slot='thumbnail' AND active=1", cv.Id).Take(&thumb).Error)
		if thumb.FileId != 0 || thumb.URLHash != digest(url) {
			t.Fatal("alias unexpectedly claimed a file")
		}
	}
}
