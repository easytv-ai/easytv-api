package model

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"easytv-api/common"
)

// 在隔离 MySQL 内模拟保护期结束。包含文件跟踪和清理回调，所有写入最终回滚。
func TestAssetLabRemovedSources(t *testing.T) {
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
	user := User{Username: NewTaskNo()}
	must(tx.Create(&user).Error)
	uid := user.Id
	add := func(source string) int {
		t.Helper()
		key := "lab-" + NewTaskNo()
		a := Asset{UserId: uid, Type: AssetTypeImage, Source: source, Size: 14, Url: "/upload/" + key, StorageKey: key}
		f, err := BeginStorageFile(tx, "local", "synthetic", "", key)
		must(err)
		must(FinishStorageFile(tx, f.Id, a.Url, digest(key), a.Size, true))
		must(a.InsertTx(tx))
		return a.Id
	}
	list := func(source string, fav bool, want ...int) {
		t.Helper()
		rows, total, err := GetAssets(AssetFilter{UserId: uid, Space: true, Source: source, Favorite: fav}, &common.PageInfo{Page: 1, PageSize: 100})
		must(err)
		var got []int
		for _, row := range rows {
			got = append(got, row.Id)
		}
		slices.Sort(got)
		if total != int64(len(want)) || !slices.Equal(got, want) {
			t.Fatalf("source=%q favorite=%v got %v, want %v", source, fav, got, want)
		}
	}
	linked, saved, orphan := add(AssetSourceGenerated), add(AssetSourceGenerated), add(AssetSourceCompose)
	upload := add(AssetSourceUpload)
	must(tx.Create(&AssetFavorite{UserId: uid, AssetId: linked}).Error)
	must(SetLibraryCategoryTx(tx, uid, 0, linked, "", "scene", nil))
	graph := fmt.Sprintf(`{"nodes":[{"id":"n1","data":{"kind":"image","assetId":%d}}],"edges":[]}`, linked)
	cv := Canvas{UserId: uid, Graph: graph}
	list(AssetSourceGenerated, false, linked, saved, orphan)
	result, err := RemoveAssetRecords(uid, 0, AssetSourceGenerated, []int{orphan, linked, upload, saved})
	must(err)
	if !slices.Equal(result.Removed, []int{orphan, linked, saved}) || !slices.Equal(result.Missing, []int{upload}) {
		t.Fatalf("scope or ordering changed: %+v", result)
	}
	list(AssetSourceGenerated, false)
	list(AssetSourceCompose, false)
	list(AssetSourceUpload, false, upload)
	list(AssetLibrary, false, linked)
	list("", true, linked)
	_, err = RemoveAssetRecords(uid, 0, AssetLibrary, []int{linked})
	must(err)
	list("", true)
	// 两个入口都移除后仍可将同一 ID 绑定到新的画布。
	must(tx.Create(&cv).Error)
	list(AssetLibrary, false)
	// 从画布重新收录不应恢复历史。已收录项、刚移除项均不能进入清理。
	must(SetLibraryCategoryTx(tx, uid, 0, saved, "", "scene", nil))
	list(AssetSourceGenerated, false)
	list(AssetLibrary, false, saved)
	ids := []int{linked, saved, orphan}
	purge := func() *AssetPurgeResult {
		t.Helper()
		result, err := purgeAssets(context.Background(), uid, 0, ids, purgeRemovedSource, func(StorageFile) bool { return true })
		must(err)
		return result
	}
	if result := purge(); !slices.Equal(result.Missing, ids) {
		t.Fatalf("retention bypassed: %+v", result)
	}
	old := time.Now().Add(-trashRetention - time.Hour).Unix()
	must(tx.Model(&Asset{}).Where("id IN ?", ids).Updates(map[string]any{"source_removed_at": old, "recycle_after": old + int64(trashRetention/time.Second)}).Error)
	must(TrashCanvas(uid, cv.Id))
	if result := purge(); !slices.Equal(result.Protected, []int{linked}) || !slices.Equal(result.Missing, []int{saved}) ||
		!slices.Equal(result.Purged, []int{orphan}) || len(result.Queued) != 1 {
		t.Fatalf("expired source cleanup: %+v", result)
	}
	must(RestoreCanvas(uid, cv.Id))
	must(SetLibraryCategoryTx(tx, uid, 0, saved, "scene", "", nil))
	if result := purge(); !slices.Equal(result.Protected, []int{linked}) || len(result.Purged) != 0 {
		t.Fatalf("restored canvas or renewed retention lost: %+v", result)
	}
	var a Asset
	must(tx.First(&a, linked).Error)
	if a.FileId == 0 || a.Url == "" || a.SourceRemovedAt == 0 {
		t.Fatal("removed record lost its backing file")
	}
}
