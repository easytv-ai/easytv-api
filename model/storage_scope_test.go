package model

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestStorageScopeRefusesUnrelatedCanvasIDAndURL(t *testing.T) {
	db, m := trackingDB(t)
	p := storageProjection{Id: 8, UserId: 1, Graph: `{"assetId":7,"src":"/upload/x"}`}
	refs, _ := p.bindings("canvas")
	m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN .*FOR UPDATE").WithArgs(7).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "file_id"}).AddRow(7, 2, 0, 6))
	m.ExpectQuery("SELECT .* FROM .storage_file. WHERE url_hash IN ").
		WillReturnRows(sqlmock.NewRows([]string{"id", "url_hash"}).AddRow(6, digest("/upload/x")))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE file_id IN .*cover_file_id IN ").WithArgs(6, 6).
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "team_id", "file_id"}).AddRow(2, 0, 6))
	if err := p.resolveFileRefs(db, "canvas", refs, true); err != nil {
		t.Fatal(err)
	}
	for _, r := range refs {
		if r.Active || r.AssetId != 0 || r.FileId != 0 || r.RequiresAsset {
			t.Fatalf("foreign asset became a binding: %+v", r)
		}
	}
}

func TestStorageScopeKeepsProjectAndSubjectGrants(t *testing.T) {
	db, m := trackingDB(t)
	p := storageProjection{Id: 8, ProjectId: 12, UserId: 1, Graph: `{"assetIds":[6,7,8,9]}`}
	refs, _ := p.bindings("canvas")
	m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN .*FOR UPDATE").WithArgs(6, 7, 8, 9).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "file_id"}).
			AddRow(6, 1, 0, 16).AddRow(7, 2, 3, 17).AddRow(8, 2, 0, 18).AddRow(9, 2, 0, 19))
	m.ExpectQuery("SELECT .* FROM .project. WHERE id = ").WithArgs(12).
		WillReturnRows(sqlmock.NewRows([]string{"team_id"}).AddRow(3))
	m.ExpectQuery("SELECT .* FROM .subject. WHERE .*shared = 1").
		WillReturnRows(sqlmock.NewRows([]string{"user_id", "refs"}).AddRow(2, `[{"asset_id":8}]`))
	if err := p.resolveFileRefs(db, "canvas", refs, true); err != nil {
		t.Fatal(err)
	}
	for _, slot := range []string{"asset.6", "asset.7", "asset.8"} {
		if r := refs[slot]; !r.Active || !r.RequiresAsset || r.FileId != 10+r.AssetId {
			t.Fatalf("lost authorized asset %s: %+v", slot, r)
		}
	}
	if refs["asset.9"].Active {
		t.Fatal("same-team relationship granted other private assets")
	}
}

func TestStorageScopeFirstLegacyEditPreservesOnlyPriorForeignID(t *testing.T) {
	db, m := trackingDB(t)
	graph := `{"assetIds":[7,8]}`
	m.ExpectBegin()
	m.ExpectQuery("SELECT .*storage_coverage.* FROM .canvas. .*FOR UPDATE").
		WillReturnRows(sqlmock.NewRows([]string{"id", "graph"}).AddRow(6, `{"assetId":7}`))
	m.ExpectExec("UPDATE .canvas. SET").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectQuery("SELECT .* FROM .canvas. WHERE id IN").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "graph"}).AddRow(6, 1, graph))
	m.ExpectQuery("SELECT .* FROM .storage_file_ref.").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN .*FOR UPDATE").
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "file_id"}).AddRow(7, 2, 17).AddRow(8, 2, 18))
	m.ExpectExec("INSERT INTO .storage_file_ref. .*ON DUPLICATE KEY UPDATE").WillReturnResult(sqlmock.NewResult(1, 2))
	m.ExpectExec("INSERT INTO .storage_coverage.").WillReturnResult(sqlmock.NewResult(1, 1))
	m.ExpectExec("INSERT INTO .storage_change.").WillReturnResult(sqlmock.NewResult(1, 1))
	m.ExpectCommit()
	if err := db.Model(&Canvas{}).Where("id = ?", 6).Update("graph", graph).Error; err != nil {
		t.Fatal(err)
	}
	p := storageProjection{UserId: 1, Graph: graph, priorAssets: map[int]bool{7: true}}
	refs, _ := p.bindings("canvas")
	if err := p.checkAssetScope(db, "canvas", refs, map[int]Asset{7: {UserId: 2}, 8: {UserId: 2}}); err != nil {
		t.Fatal(err)
	}
	if !refs["asset.7"].RequiresAsset || refs["asset.7"].FileId != 0 || refs["asset.8"].Active {
		t.Fatalf("unverified old asset must be protected without granting access: %+v", refs)
	}
}

func TestWorkVersionRetentionEndsWhenWorkDeleted(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .work. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(9))
	m.ExpectExec("UPDATE .work. SET .deleted_at.").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectQuery("SELECT .* FROM .work. WHERE id IN").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "deleted_at"}).AddRow(9, 2, db.NowFunc()))
	m.ExpectQuery("SELECT .* FROM .storage_file_ref.").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectExec("UPDATE .storage_file_ref. SET .requires_asset.=.* WHERE owner_type = .* AND owner_id IN .*SELECT .* FROM .work_version. WHERE work_id IN ").
		WithArgs(false, sqlmock.AnyArg(), "work_version", 9, true).WillReturnResult(sqlmock.NewResult(0, 2))
	m.ExpectExec("INSERT INTO .storage_change.").WillReturnResult(sqlmock.NewResult(1, 1))
	m.ExpectCommit()
	if err := db.Where("id = ? AND user_id = ?", 9, 2).Delete(&Work{}).Error; err != nil {
		t.Fatal(err)
	}
}
