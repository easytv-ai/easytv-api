package model

import (
	"errors"
	"slices"
	"testing"
	"time"

	"easytv-api/common"
)

// 使用隔离库的真实 NULL、行锁和软删除语义。fixtures 与所有修改均在外层事务回滚。
func TestAssetLabLibraryCategory(t *testing.T) {
	db := labDB(t)
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	DB = tx
	defer func() { tx.Rollback(); DB = db }()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uid := int(time.Now().UnixNano() / 1000)
	owner, viewer, former := uid+1, uid+2, uid+3
	team := Team{OwnerId: owner, Name: "library"}
	must(tx.Create(&team).Error)
	must(tx.Create(&TeamMember{TeamId: team.Id, UserId: owner, Role: TeamRoleOwner}).Error)
	must(tx.Create(&TeamMember{TeamId: team.Id, UserId: uid, Role: TeamRoleMember, Permission: TeamPermEditor}).Error)
	must(tx.Create(&TeamMember{TeamId: team.Id, UserId: viewer, Role: TeamRoleMember, Permission: TeamPermViewer}).Error)
	add := func(user, space int, source, purpose string) *Asset {
		t.Helper()
		a := &Asset{UserId: user, TeamId: space, Type: AssetTypeImage, Name: "library", Url: "/upload/library-" + NewTaskNo(), Source: source, Purpose: purpose}
		must(a.InsertTx(tx))
		return a
	}
	expectIDs := func(rows []*Asset, total int64, want ...int) {
		t.Helper()
		got := make([]int, 0, len(rows))
		for _, a := range rows {
			got = append(got, a.Id)
		}
		slices.Sort(got)
		slices.Sort(want)
		if total != int64(len(want)) || !slices.Equal(got, want) {
			t.Fatalf("total=%d ids=%v, want %v", total, got, want)
		}
	}
	page := &common.PageInfo{Page: 1, PageSize: 100}
	list := func(user, space int, source, category string, want ...int) {
		t.Helper()
		rows, total, err := GetAssets(AssetFilter{UserId: user, TeamId: space, Space: true, OmitMedia: source == "", Source: source, LibraryCategory: category}, page)
		must(err)
		expectIDs(rows, total, want...)
	}
	trash := func(source string, want ...int) {
		t.Helper()
		rows, total, err := GetUserTrashAssets(uid, 0, source, page)
		must(err)
		expectIDs(rows, total, want...)
	}
	denied := func(user, space, id int, previous, category string) {
		t.Helper()
		if err := SetLibraryCategory(user, space, id, previous, category); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unexpected classification result for user=%d team=%d asset=%d: %v", user, space, id, err)
		}
	}

	upload := add(uid, 0, AssetSourceUpload, "")
	generated := add(uid, 0, AssetSourceGenerated, "")
	compose := add(uid, 0, AssetSourceCompose, "")
	media := add(uid, 0, AssetSourceMedia, "")
	temporary := add(uid, 0, AssetSourceMedia, "")
	aux := add(uid, 0, AssetSourceMedia, AssetPurposeAuxiliary)
	// 老记录的两个新增字段可能为 NULL 或空串，不应改变原来的上传和生成列表。
	must(tx.Model(upload).Updates(map[string]any{"purpose": nil, "library_category": nil}).Error)
	must(tx.Model(generated).Updates(map[string]any{"purpose": "", "library_category": ""}).Error)
	teamUpload := add(uid, team.Id, AssetSourceUpload, "")
	teamMedia := add(uid, team.Id, AssetSourceMedia, "")
	teamAux := add(uid, team.Id, AssetSourceMedia, AssetPurposeAuxiliary)
	imported := teamUpload.NewImportCopy(uid, 0, teamUpload.Id)
	projectCopy := teamMedia.NewImportCopy(uid, 0, teamMedia.Id)
	auxCopy := teamAux.NewImportCopy(uid, 0, teamAux.Id)
	for _, a := range []*Asset{imported, projectCopy, auxCopy} {
		must(a.InsertTx(tx))
	}
	list(uid, 0, "", "", upload.Id, generated.Id, compose.Id, imported.Id)
	list(uid, 0, AssetSourceUpload, "", upload.Id, imported.Id)
	list(uid, 0, AssetSourceGenerated, "", generated.Id, compose.Id)
	list(uid, 0, AssetLibrary, "")
	denied(uid, 0, aux.Id, "", "other")
	denied(uid, 0, auxCopy.Id, "", "scene")
	denied(uid, 0, upload.Id, "", "invalid")
	denied(owner, 0, upload.Id, "", "character")

	must(SetLibraryCategory(uid, 0, media.Id, "", "scene"))
	must(SetLibraryCategory(uid, 0, media.Id, "", "scene")) // 同一请求重试
	must(SetLibraryCategory(uid, 0, projectCopy.Id, "", "scene"))
	must(SetLibraryCategory(uid, 0, generated.Id, "", "character"))
	must(SetLibraryCategory(uid, 0, generated.Id, "character", "prop"))
	if err := SetLibraryCategory(uid, 0, generated.Id, "character", ""); !errors.Is(err, ErrLibraryChanged) {
		t.Fatalf("stale removal must not overwrite the new category: %v", err)
	}
	list(uid, 0, AssetLibrary, "", media.Id, projectCopy.Id, generated.Id)
	list(uid, 0, AssetLibrary, "scene", media.Id, projectCopy.Id)
	list(uid, 0, AssetLibrary, "prop", generated.Id)
	list(uid, 0, AssetSourceUpload, "", upload.Id, imported.Id)
	list(uid, 0, AssetSourceGenerated, "", generated.Id, compose.Id)
	list(uid, 0, "", "", upload.Id, generated.Id, compose.Id, imported.Id, media.Id, projectCopy.Id)
	must(SetLibraryCategory(uid, 0, generated.Id, "prop", ""))
	must(SetLibraryCategory(uid, 0, media.Id, "scene", ""))
	list(uid, 0, AssetLibrary, "", projectCopy.Id)
	list(uid, 0, "", "", upload.Id, generated.Id, compose.Id, imported.Id, projectCopy.Id)
	must(SetLibraryCategory(uid, 0, media.Id, "", "style"))

	// 团队成员可查看已收录素材，但只有仍在该团队且可编辑的上传者能修改分类。
	viewerAsset := add(viewer, team.Id, AssetSourceUpload, "")
	formerAsset := add(former, team.Id, AssetSourceUpload, "")
	denied(viewer, team.Id, viewerAsset.Id, "", "style")
	denied(former, team.Id, formerAsset.Id, "", "style")
	denied(uid, 0, teamMedia.Id, "", "style")
	denied(uid, team.Id, media.Id, "style", "")
	must(SetLibraryCategory(uid, team.Id, teamMedia.Id, "", "video"))
	denied(owner, team.Id, teamMedia.Id, "video", "")
	list(viewer, team.Id, AssetLibrary, "video", teamMedia.Id)
	list(uid, 0, AssetLibrary, "video")

	// 自动清理只能命中未收录的原生加工文件。用户主动移入回收站后仍可按分类找回。
	must(TrashTemporaryMedia(uid, 0, []int{temporary.Id, media.Id, projectCopy.Id, aux.Id}))
	var hidden int64
	must(tx.Model(&Asset{}).Where("id = ?", temporary.Id).Count(&hidden).Error)
	if hidden != 0 {
		t.Fatal("unused temporary media was not retired")
	}
	must(tx.First(&Asset{}, aux.Id).Error)
	trash("")
	list(uid, 0, AssetLibrary, "", media.Id, projectCopy.Id)
	_, err := TrashUserAssets(uid, 0, []int{upload.Id, media.Id, projectCopy.Id})
	must(err)
	denied(uid, 0, media.Id, "style", "scene")
	list(uid, 0, AssetLibrary, "")
	trash("", upload.Id, media.Id, projectCopy.Id)
	trash(AssetLibrary, media.Id, projectCopy.Id)
	trash(AssetSourceUpload, upload.Id)
	must(RestoreAsset(uid, 0, media.Id))
	list(uid, 0, AssetLibrary, "style", media.Id)
	trash(AssetLibrary, projectCopy.Id)
}
