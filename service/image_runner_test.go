package service

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestImageRunnerRestart(t *testing.T) {
	mock := agentTestDB(t)
	path := filepath.Join(t.TempDir(), "runner")
	old, release, err := claimImageRunner(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, unlock, err := claimImageRunner(path); err == nil {
		unlock()
		t.Fatal("不能接管还在运行的图片生成进程")
	}
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .generation_task. SET .image_runner.=.*WHERE id = .* AND status IN").
		WithArgs(old, sqlmock.AnyArg(), sqlmock.AnyArg(), "running", 41, "pending").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if err := model.SetTaskRunningWithImageRunner(41, old); err != nil {
		t.Fatal(err)
	}
	release()

	guard := regexp.QuoteMeta("image_runner = ? AND type = ? AND status = ? AND provider_task_id = '' AND result_asset_id = 0")
	mock.ExpectQuery("SELECT .id. FROM .generation_task. WHERE "+guard).
		WithArgs(old, "image", "running").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(41).AddRow(42))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .generation_task. SET .*WHERE .*"+guard+".* AND .*id = ").
		WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), "failed", old, "image", "running", 41, "pending", "running").
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT .* FROM .generation_task. WHERE id = ").WillReturnRows(
		sqlmock.NewRows([]string{"id", "user_id", "payer_id", "points_frozen", "task_no", "type"}).
			AddRow(41, 8, 8, 5, "GT-041", "image"))
	mock.ExpectExec("UPDATE .generation_task. SET .points_frozen.=.* AND points_frozen > 0").
		WithArgs(0, 41).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO .point_lot.").WillReturnResult(sqlmock.NewResult(8, 1))
	mock.ExpectQuery("SELECT COALESCE.*FROM .point_lot.").WillReturnRows(sqlmock.NewRows([]string{"Total"}).AddRow(100))
	mock.ExpectExec("INSERT INTO .point_log.").WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT .* FROM .generation_task. WHERE id = ").WillReturnRows(sqlmock.NewRows([]string{"id"}))

	// 查询后 42 已经完成或由其他维护任务处理，不允许再次退分。
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .generation_task. SET .*WHERE .*" + guard).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	next, unlock, err := claimImageRunner(path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if next == old || next == "" {
		t.Fatal("重启后必须用新的进程标记")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestImageRunnerRecoveryFailureKeepsMarker(t *testing.T) {
	mock := agentTestDB(t)
	path := filepath.Join(t.TempDir(), "runner")
	old, release, err := claimImageRunner(path)
	if err != nil {
		t.Fatal(err)
	}
	release()
	dbErr := errors.New("db down")
	mock.ExpectQuery("SELECT .id. FROM .generation_task.").WillReturnError(dbErr)
	if _, _, err := claimImageRunner(path); !errors.Is(err, dbErr) {
		t.Fatalf("查询失败应保留恢复机会，得到 %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != old {
		t.Fatal("原标记丢失")
	}
	mock.ExpectQuery("SELECT .id. FROM .generation_task.").WithArgs(old, "image", "running").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	_, unlock, err := claimImageRunner(path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
