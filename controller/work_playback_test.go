package controller

import (
	"errors"
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestNewWorkWaitsForManualReview(t *testing.T) {
	m := publicationMock(t)
	w := &model.Work{UserId: 2, AssetId: 7, VideoUrl: "original", Status: model.WorkStatusPublished}
	m.ExpectBegin()
	m.ExpectExec("INSERT INTO .work. ").WillReturnResult(sqlmock.NewResult(88, 1))
	m.ExpectExec("INSERT INTO .work_version. ").WillReturnResult(sqlmock.NewResult(21, 1))
	m.ExpectExec("UPDATE .work. SET .*snapshot_id.*").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	if err := publishWork(w, nil, true); err != nil || w.Status != model.WorkStatusPendingReview || w.ReviewStatus != model.WorkReviewPending || w.PublishedAt != 0 {
		t.Fatalf("new work: %+v %v", w, err)
	}
	if err := publishWork(w, map[string]any{"status": model.WorkStatusPublished}, false); !errors.Is(err, model.ErrWorkReviewChanged) {
		t.Fatalf("pending work cannot be published by its author: %v", err)
	}
	w.Status, w.ReviewStatus = model.WorkStatusUnlisted, model.WorkReviewApproved
	m.ExpectBegin()
	m.ExpectExec("UPDATE .work. SET .remark.=.,.review_status.=.,.status.=.,.updated_at.=. WHERE .*status = .*playback_status.*").
		WithArgs("", model.WorkReviewPending, model.WorkStatusPendingReview, sqlmock.AnyArg(), 88, 2, model.WorkStatusRejected, model.WorkStatusUnlisted).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	if err := publishWork(w, map[string]any{"status": model.WorkStatusPublished}, false); err != nil {
		t.Fatal(err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkReviewTransitions(t *testing.T) {
	m := publicationMock(t)
	for _, tc := range []struct {
		name           string
		status, result int
		want           error
	}{
		{"first", 3, 1, nil}, {"relist", 3, 1, nil}, {"reject", 3, 2, nil},
		{"duplicate", 1, 1, model.ErrWorkReviewChanged}, {"withdrawn", 2, 1, model.ErrWorkReviewChanged},
		{"rejected", -1, 1, model.ErrWorkReviewChanged}, {"processing", 0, 1, model.ErrWorkReviewChanged},
		{"edited", 3, 1, model.ErrWorkReviewChanged}, {"failed", 3, 1, model.ErrPlaybackPending},
	} {
		w := model.Work{Id: 9, Status: tc.status, VideoUrl: "video", Title: "title"}
		if tc.name == "relist" {
			w.PublishedAt = 123
		}
		if tc.name == "failed" {
			w.PlaybackStatus = model.PlaybackFailed
		}
		token := w.SubmissionToken()
		if tc.name == "edited" {
			w.Title = "new"
		}
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .work. .*FOR UPDATE").WithArgs(w.Id).WillReturnRows(
			sqlmock.NewRows([]string{"id", "status", "video_url", "title", "published_at", "playback_status"}).
				AddRow(w.Id, w.Status, w.VideoUrl, w.Title, w.PublishedAt, w.PlaybackStatus))
		if tc.want != nil {
			m.ExpectRollback()
		} else {
			if tc.result == model.WorkReviewApproved {
				m.ExpectExec("UPDATE .work. SET .published_at.=.,.remark.=.,.review_status.=.,.status.=.,.updated_at.=. WHERE").
					WithArgs(sqlmock.AnyArg(), "", 1, 1, sqlmock.AnyArg(), 9).WillReturnResult(sqlmock.NewResult(0, 1))
			} else {
				m.ExpectExec("UPDATE .work. SET .featured.=.,.remark.=.,.review_status.=.,.status.=.,.updated_at.=. WHERE").
					WithArgs(0, "", 2, -1, sqlmock.AnyArg(), 9).WillReturnResult(sqlmock.NewResult(0, 1))
			}
			m.ExpectCommit()
		}
		first, err := model.ReviewWork(w.Id, tc.result, "", token)
		if !errors.Is(err, tc.want) || (first != nil) != (tc.name == "first") || first != nil && (first.PublishedAt == 0 || first.Status != model.WorkStatusPublished) {
			t.Fatalf("%s: first=%+v err=%v", tc.name, first, err)
		}
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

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
