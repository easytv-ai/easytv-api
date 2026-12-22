package model

import (
	"fmt"
	"slices"
	"testing"

	"gorm.io/gorm"
)

func TestLegacyBindingsVerified(t *testing.T) {
	a := Asset{Id: 5, UserId: 8, FileId: 16, CoverFileId: 17, Url: "/upload/image", CoverUrl: "/upload/preview", StorageKey: "image", Size: 55, Source: AssetSourceGenerated}
	files := map[int]StorageFile{}
	refs := bindingSet{}
	for slot, id := range map[string]int{"original": a.FileId, "cover": a.CoverFileId} {
		k, url := a.StorageKey, a.Url
		if slot == "cover" {
			k, url = "preview", a.CoverUrl
		}
		f := NewStorageFile("local", "lab", "", k)
		f.Id, f.State, f.Size, f.Checksum, f.URLHash = id, FileReady, a.Size, digest(k), digest(url)
		files[id] = f
		refs[slot] = StorageFileRef{OwnerType: "asset", OwnerId: a.Id, FileId: id, Slot: slot, URLHash: f.URLHash, Active: true}
	}
	if !legacyBindingsVerified(a, files, refs) {
		t.Fatal("complete registration rejected")
	}
	for _, mutate := range []func(*Asset){
		func(r *Asset) { r.CoverFileId = 0 },
		func(r *Asset) { r.CoverUrl = "" },
		func(r *Asset) { r.StorageCheck = "unverified" },
		func(r *Asset) { r.StorageRetryAt = 123 },
		func(r *Asset) { r.RetentionPolicy = -1 },
		func(r *Asset) { r.SourceExpiresAt = 100 },
		func(r *Asset) { r.SourceRemovedAt = 1 },
		func(r *Asset) { r.StorageKey = "other" },
	} {
		r := a
		mutate(&r)
		if legacyBindingsVerified(r, files, refs) {
			t.Fatal("unconfirmed registration accepted")
		}
	}
	delete(refs, "cover")
	if legacyBindingsVerified(a, files, refs) {
		t.Fatal("missing cover binding accepted")
	}
}

func TestAssetLabLegacyClassification(t *testing.T) {
	tx := labDB(t).Begin()
	defer tx.Rollback()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(tx.Error)
	user := User{Username: NewTaskNo()}
	must(tx.Create(&user).Error)
	trash := Project{UserId: user.Id, Name: "test"}
	must(tx.Create(&trash).Error)
	must(tx.Delete(&trash).Error)
	add := func(a Asset) Asset {
		key := "fixture-" + NewTaskNo()
		a.UserId, a.Type, a.Size, a.Url, a.StorageKey = user.Id, AssetTypeImage, 20, "/upload/"+key, key
		f, err := BeginStorageFile(tx, "local", "lab", "", key)
		must(err)
		must(FinishStorageFile(tx, f.Id, a.Url, digest(key), a.Size, true))
		// Existing rows predate InsertTx's automatic retention stamp.
		must(tx.Create(&a).Error)
		must(tx.First(&a, a.Id).Error)
		return a
	}
	used := add(Asset{})
	old := add(Asset{})
	urlOnly := add(Asset{})
	add(Asset{ProjectId: trash.Id})
	add(Asset{LibraryCategory: "scene"})
	add(Asset{CoverUrl: "/upload/unregistered-" + NewTaskNo()})
	add(Asset{ProjectId: trash.Id + 999999})
	add(Asset{Source: AssetSourceMedia})
	add(Asset{RetentionPolicy: -1})
	add(Asset{RetentionPolicy: 1})
	add(Asset{SourceRemovedAt: 1})
	add(Asset{Purpose: AssetPurposeProject})
	add(Asset{Purpose: AssetPurposeAuxiliary})
	original := add(Asset{Source: AssetSourceGenerated})
	upload := add(Asset{})
	composed := add(Asset{Source: AssetSourceCompose})
	imported := Asset{UserId: user.Id, Type: AssetTypeImage, Source: AssetSourceImport, FileId: original.FileId, ImportFrom: original.Id, Url: original.Url}
	must(tx.Create(&imported).Error)
	must(tx.Create(&GenerationTask{TaskNo: NewTaskNo(), UserId: user.Id, Status: TaskStatusSucceeded, ResultAssetId: original.Id, ResultUrl: original.Url}).Error)
	graph := func(id int) string { return fmt.Sprintf(`{"nodes":[{"assetId":%d}]}`, id) }
	must(tx.Create(&Canvas{UserId: user.Id, Graph: graph(used.Id)}).Error)
	// Simulate writes from the old service, before reference tracking existed.
	must(tx.Session(&gorm.Session{SkipHooks: true}).Create(&Canvas{UserId: user.Id, Graph: graph(old.Id)}).Error)
	must(tx.Session(&gorm.Session{SkipHooks: true}).Create(&Canvas{UserId: user.Id, Graph: fmt.Sprintf(`{"src":%q}`, urlOnly.Url)}).Error)
	var rows []Asset
	must(legacyAssetRows(tx).Where("user_id=?", user.Id).Order("id").Find(&rows).Error)
	if len(rows) != 11 {
		t.Fatalf("expected only old visible sources, got %d", len(rows))
	}
	check := func(lock bool, want []int, n int) {
		t.Helper()
		got, protected, unresolved, err := classifyLegacyAssets(tx, rows, lock)
		must(err)
		if !slices.Equal(got, want) || protected != 5 || unresolved != n {
			t.Fatalf("eligible=%v (want %v), protected=%d unresolved=%d", got, want, protected, unresolved)
		}
	}
	check(false, []int{original.Id, upload.Id, composed.Id, imported.Id}, 2)
	must(tx.Model(&AssetGrant{}).Where("asset_id=?", imported.Id).Update("active", false).Error)
	check(true, []int{original.Id, upload.Id, composed.Id}, 3)
}
