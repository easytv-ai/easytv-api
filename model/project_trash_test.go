package model

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestProjectTrashPreviewOnlyIncludesOwnersUnsavedHistory(t *testing.T) {
	m := useEnrollmentDB(t)
	// MySQL 将 GENERATED 识别为关键字，sqlmock 本身不会检查 SQL 语法。
	m.ExpectQuery("SELECT COUNT.* AS `generated`, COUNT.* AS `upload` FROM .asset. WHERE .*asset.project_id.*generation_task.*user_id = .*team_id = .*source_removed_at IS NULL.*library_category.*purpose.*deleted_at. IS NULL").
		WithArgs(AssetSourceGenerated, AssetSourceCompose, AssetSourceUpload, AssetSourceImport, 7, 2, 6).
		WillReturnRows(sqlmock.NewRows([]string{"generated", "upload"}).AddRow(3, 4))
	if got, err := PreviewProjectTrash(context.Background(), 2, 6, 7); err != nil || got.Generated != 3 || got.Upload != 4 {
		t.Fatalf("preview: %+v, %v", got, err)
	}
}

func TestProjectTrashRejectsStalePermissions(t *testing.T) {
	m := useEnrollmentDB(t)
	for _, perm := range []string{TeamPermEditor, TeamPermViewer} {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .team_member. .* FOR UPDATE").WithArgs(6, 2).
			WillReturnRows(sqlmock.NewRows([]string{"role", "permission"}).AddRow(TeamRoleMember, perm))
		m.ExpectRollback()
		if _, err := RestoreProjectInSpace(2, 6, 1, 7); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s restored another user's project: %v", perm, err)
		}
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .project. WHERE .*user_id = .*team_id = .* FOR UPDATE").WithArgs(7, 1, 0).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectRollback()
	if _, err := RestoreProjectInSpace(1, 0, 1, 7); !errors.Is(err, ErrNotFound) {
		t.Fatalf("project moved to a different space: %v", err)
	}
}

func TestProjectTrashChoiceOnlyChangesProjectAndResetsOnRestore(t *testing.T) {
	m := useEnrollmentDB(t)
	policy := currentRetention.Load()
	t.Cleanup(func() { currentRetention.Store(policy) })
	// 这里核对业务写入，文件绑定回调由独立用例覆盖。
	DB = DB.Session(&gorm.Session{SkipHooks: true})
	for _, follow := range []bool{false, true} {
		expectEnrollmentPolicy(m, false)
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .project. WHERE .*user_id = .*team_id = .* FOR UPDATE").WithArgs(7, 1, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}).AddRow(7, 1))
		m.ExpectExec("UPDATE .project. SET .trash_assets.=.,.trash_batch.=.,.trash_expires_at.=.,.trash_policy.=.").
			WithArgs(follow, sqlmock.AnyArg(), sqlmock.AnyArg(), projectTrashPolicy, 7).
			WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectExec("UPDATE .project. SET .deleted_at.=").WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectExec("UPDATE .canvas. SET .*share_enabled.*share_token.*trash_batch.=. WHERE project_id = . AND user_id = .$").
			WithArgs(false, "", sqlmock.AnyArg(), 7, 1).WillReturnResult(sqlmock.NewResult(0, 2))
		m.ExpectExec("UPDATE .canvas. SET .deleted_at.=").WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectCommit()
		if err := TrashProjectInSpace(1, 0, 1, 7, follow); err != nil {
			t.Fatal(err)
		}
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .project. WHERE .*user_id = .*team_id = .* FOR UPDATE").WithArgs(7, 1, 0).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "trash_batch", "trash_assets"}).AddRow(7, 1, "batch", follow))
		m.ExpectExec("UPDATE .project. SET .deleted_at.=.,.trash_assets.=.,.trash_batch.=.,.trash_expires_at.=.,.trash_policy.=.").
			WithArgs(nil, false, "", 0, 0, 7).
			WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectExec("UPDATE .canvas. SET .*trash_batch.=. WHERE .*deleted_at IS NOT NULL").WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectCommit()
		if err := RestoreProject(1, 7); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCanvasInsertRechecksParentAfterTrash(t *testing.T) {
	m := useEnrollmentDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .project. WHERE .*user_id = .*team_id = .*deleted_at. IS NULL.*FOR UPDATE").
		WithArgs(7, 1, 0).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectRollback()
	cv := Canvas{ProjectId: 7, UserId: 1}
	if err := cv.InsertInSpace(0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("creation after project moved to trash: %v", err)
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .team_member. .* FOR UPDATE").WithArgs(6, 1).
		WillReturnRows(sqlmock.NewRows([]string{"role", "permission"}).AddRow(TeamRoleMember, TeamPermViewer))
	m.ExpectRollback()
	if err := cv.InsertInSpace(6); !errors.Is(err, ErrNotFound) {
		t.Fatalf("viewer created canvas: %v", err)
	}
}

func TestLegacyRecoveryRejectsViewerAndStaleProject(t *testing.T) {
	m := useEnrollmentDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .team_member. .* FOR UPDATE").WithArgs(6, 2).
		WillReturnRows(sqlmock.NewRows([]string{"role", "permission"}).AddRow(TeamRoleMember, TeamPermViewer))
	m.ExpectRollback()
	if _, err := RecoverLegacyCanvases(2, 6, 7); !errors.Is(err, ErrNotFound) {
		t.Fatalf("viewer recovery: %v", err)
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .project. WHERE .*user_id = .*team_id = .*deleted_at. IS NULL.*FOR UPDATE").
		WithArgs(7, 2, 0).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectRollback()
	if _, err := RecoverLegacyCanvases(2, 0, 7); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale recovery: %v", err)
	}
}
