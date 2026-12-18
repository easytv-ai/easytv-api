package service

import (
	"errors"
	"testing"
	"time"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestTemporaryMediaRestoreChecksLockedCategory(t *testing.T) {
	m := reservationDB(t, false)
	for _, manual := range []bool{false, true} {
		m.ExpectQuery("SELECT .* FROM .asset. WHERE .*deleted_at IS NOT NULL").WithArgs(7, 8, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id"}).AddRow(7, 8, 0))
		m.ExpectQuery("SELECT .* FROM .membership. WHERE ").WithArgs(8).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .user. WHERE .*FOR UPDATE").WithArgs(8).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(8))
		m.ExpectQuery("SELECT .* FROM .asset. WHERE .*deleted_at IS NOT NULL.*FOR UPDATE").WithArgs(7, 8, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "source", "library_category", "deleted_at"}).AddRow(7, 8, 0, "media", "audio", time.Now()))
		if manual {
			m.ExpectExec("UPDATE .asset. SET .deleted_at.=.* WHERE .*id. = ").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectCommit()
			if err := RestoreLibraryAsset(8, 0, 7, false); err != nil {
				t.Fatal(err)
			}
		} else {
			m.ExpectRollback()
			// 首次发现时还未收录，期间用户已收录再主动删除。
			stale := &model.Asset{Id: 7, UserId: 8, Source: "media"}
			if err := restoreTemporaryMedia(stale); !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("unexpected automatic restore: %v", err)
			}
		}
	}
}

func TestTemporaryMediaTaskRejectsRemovedLibraryAndAuxiliary(t *testing.T) {
	m := reservationDB(t, false)
	task := &model.GenerationTask{UserId: 8, Inputs: `[{"asset_id":7}]`}
	for _, tc := range []struct{ purpose, category string }{{"", "audio"}, {"auxiliary", ""}} {
		m.ExpectQuery("SELECT .*purpose.*library_category.* FROM .asset. WHERE id IN ").WithArgs(7).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "url", "source", "purpose", "library_category", "deleted_at"}).
				AddRow(7, 8, "/upload/audio", "media", tc.purpose, tc.category, time.Now()))
		if err := prepareTaskInputs(task); err == nil {
			t.Fatal("removed library asset cannot be implicitly restored")
		}
	}
}

func TestTemporaryMediaCleanupIgnoresFormerTeamAndCollectedFiles(t *testing.T) {
	reservationDB(t, false)
	for _, scope := range []mediaScope{{userId: 8}, {userId: 8, teamId: 4}} {
		if scope.owns(&model.Asset{UserId: 8, TeamId: 3}) {
			t.Fatal("former members cannot recycle team assets")
		}
	}
	discardMediaAssets([]*model.Asset{nil,
		{Id: 7, UserId: 8, Source: "media", LibraryCategory: "audio"},
		{Id: 8, UserId: 8, Source: "media", Purpose: "auxiliary"},
		{Id: 9, UserId: 8, Source: "import", Purpose: "project"},
	})
}

func TestAssetImportMediaAndExistingTarget(t *testing.T) {
	m := reservationDB(t, false)
	var inserted []model.Asset
	if err := model.DB.Callback().Create().Before("gorm:create").Register("test:inspect_import", func(tx *gorm.DB) {
		if a, ok := tx.Statement.Dest.(*model.Asset); ok {
			inserted = append(inserted, *a)
		}
	}); err != nil {
		t.Fatal(err)
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .team_member. JOIN team .* WHERE team_member.user_id = .*FOR UPDATE").WithArgs(8).
		WillReturnRows(sqlmock.NewRows([]string{"team_id", "asset_copy_policy", "allow_asset_copy"}).AddRow(3, "approved", true))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*FOR UPDATE").WithArgs(7, 8, 9, 8, 3).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "source", "purpose", "library_category"}).
			AddRow(7, 19, 3, "media", nil, "style").AddRow(8, 19, 3, "media", "auxiliary", nil).AddRow(9, 19, 3, "media", nil, nil))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*source = .*team_id = .*user_id = ").WithArgs("import", 7, 8, 9, 0, 8).
		WillReturnRows(sqlmock.NewRows([]string{"id", "import_from"}).AddRow(83, 9))
	m.ExpectExec("INSERT INTO .asset.").WillReturnResult(sqlmock.NewResult(81, 1))
	m.ExpectExec("INSERT INTO .asset.").WillReturnResult(sqlmock.NewResult(82, 1))
	m.ExpectCommit()
	result, err := ImportAssets(8, 0, []int{7, 8, 9})
	if err != nil || result.Copied != 2 || result.Items[2].To != 83 || result.Items[2].Status != AssetImportSame ||
		len(inserted) != 2 || inserted[0].Purpose != "project" || inserted[0].LibraryCategory != "" || inserted[1].Purpose != "auxiliary" {
		t.Fatalf("import=%+v rows=%+v err=%v", result, inserted, err)
	}
}
