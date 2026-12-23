package controller

import (
	"errors"
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

// 处理中的视频不能通过普通上架、改封面、刷新授权或管理员操作绕过。
func TestPlaybackVisibilityGuards(t *testing.T) {
	m := publicationMock(t)
	for _, state := range []string{model.PlaybackQueued, model.PlaybackProcessing, model.PlaybackFailed} {
		w := &model.Work{Id: 9, UserId: 2, SnapshotId: 42, Status: model.WorkStatusDraft, PlaybackStatus: state}
		for _, fields := range []map[string]any{{"status": model.WorkStatusPublished}, {"cover_url": "new-cover"}, {"show_process": true}} {
			if err := publishWork(w, fields, false); !errors.Is(err, model.ErrPlaybackPending) {
				t.Fatalf("unexpected update %v: %v", state, err)
			}
		}
		if err := publishWork(w, map[string]any{}, true); !errors.Is(err, model.ErrPlaybackPending) {
			t.Fatalf("unexpected refresh %v: %v", state, err)
		}
		m.ExpectBegin()
		m.ExpectQuery("SELECT .*playback_status.* FROM .work. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "status", "snapshot_id", "playback_status"}).AddRow(9, 0, 42, state))
		m.ExpectRollback()
		if err := model.SetWorkStatus(9, model.WorkStatusPublished, ""); !errors.Is(err, model.ErrPlaybackPending) {
			t.Fatalf("unexpected admin publish %s: %v", state, err)
		}
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPlaybackSnapshotRollback(t *testing.T) {
	m := publicationMock(t)
	w := &model.Work{UserId: 2, AssetId: 7, VideoUrl: "original", Status: model.WorkStatusPublished}
	j := &model.PlaybackJob{UserId: 2, AssetId: 7, SourceUrl: "original", PlaybackKey: "abc", Status: model.PlaybackQueued}
	broken := errors.New("snapshot failed")
	m.ExpectBegin()
	m.ExpectExec("INSERT INTO .playback_job. .*ON DUPLICATE KEY UPDATE").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectQuery("SELECT .* FROM .playback_job. .*FOR UPDATE").WillReturnRows(
		sqlmock.NewRows([]string{"user_id", "asset_id", "source_url", "playback_key", "status"}).AddRow(2, 7, "original", "abc", model.PlaybackQueued))
	m.ExpectExec("INSERT INTO .work. ").WillReturnResult(sqlmock.NewResult(88, 1))
	m.ExpectExec("INSERT INTO .work_version. ").WillReturnError(broken)
	m.ExpectRollback()
	if err := publishWorkWithPlayback(w, nil, true, j); !errors.Is(err, broken) || w.Id != 0 {
		t.Fatalf("failed snapshot escaped rollback: %v %d", err, w.Id)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
