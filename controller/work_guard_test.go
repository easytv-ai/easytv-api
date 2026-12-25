package controller

import (
	"errors"
	"strings"
	"testing"

	"easytv-api/model"
	"easytv-api/service"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestFeaturePublishedWorkKeepsReservedOrder(t *testing.T) {
	m := publicationMock(t)
	for _, state := range []string{"new", "already featured", "unlisted"} {
		m.ExpectBegin()
		rows := sqlmock.NewRows([]string{"id", "featured"})
		switch state {
		case "new":
			rows.AddRow(9, 0)
		case "already featured":
			rows.AddRow(9, 1)
		}
		m.ExpectQuery("SELECT id,featured FROM .work. WHERE .*id = . AND status = .*FOR UPDATE").
			WithArgs(9, 1).WillReturnRows(rows)
		if state == "new" {
			m.ExpectQuery("SELECT COALESCE.*MAX.*sort_order.*FROM .work. WHERE featured = . AND .work...deleted_at. IS NULL").
				WithArgs(1).WillReturnRows(sqlmock.NewRows([]string{"max"}).AddRow(11))
			m.ExpectExec("UPDATE .work. SET .featured.=.,.recommend_blocked.=.,.sort_order.=.,.updated_at.=. WHERE").
				WithArgs(1, false, 12, sqlmock.AnyArg(), 9).WillReturnResult(sqlmock.NewResult(0, 1))
		}
		if state == "unlisted" {
			m.ExpectRollback()
		} else {
			m.ExpectCommit()
		}
		err := model.AdminUpdateWork(9, map[string]any{"featured": 1})
		if state == "unlisted" && !errors.Is(err, model.ErrNotFound) || state != "unlisted" && err != nil {
			t.Fatalf("%s: %v", state, err)
		}
	}
}

func TestLegacyProcessRequiresRepublishConsent(t *testing.T) {
	m := publicationMock(t)
	w := &model.Work{Id: 8, UserId: 2, Status: model.WorkStatusUnlisted, ShowProcess: true, CanvasId: 7}
	if err := publishWork(w, map[string]any{"status": model.WorkStatusPublished}, false); !errors.Is(err, model.ErrWorkPublishConsent) {
		t.Fatalf("缺少作者确认: %v", err)
	}
	for _, test := range []struct {
		status   int
		review   bool
		snapshot int
		allowed  bool
	}{
		{model.WorkStatusUnlisted, false, 0, false},
		{model.WorkStatusPendingReview, true, 0, false},
		{model.WorkStatusPendingReview, true, 13, true},
		{model.WorkStatusUnlisted, false, 13, true},
	} {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .work. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "status", "snapshot_id", "show_process", "canvas_id", "video_url"}).AddRow(8, test.status, test.snapshot, true, 7, "video"))
		if test.allowed {
			m.ExpectExec("UPDATE .work. SET .*status.*").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectCommit()
		} else {
			m.ExpectRollback()
		}
		var err error
		if test.review {
			pending := model.Work{Id: 8, SnapshotId: test.snapshot, ShowProcess: true, VideoUrl: "video"}
			_, err = model.ReviewWork(8, model.WorkReviewApproved, "", pending.SubmissionToken())
		} else {
			err = model.SetWorkStatus(8, model.WorkStatusPublished, "")
		}
		if test.allowed && err != nil || !test.allowed && !errors.Is(err, model.ErrWorkPublishConsent) {
			t.Fatalf("%v err=%v", test, err)
		}
	}
	// 作者明确确认后锁定当前画布，随作品一同提交。
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .canvas. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "graph"}).AddRow(7, 2, model.EmptyCanvasGraph))
	m.ExpectExec("INSERT INTO .work_version.").WillReturnResult(sqlmock.NewResult(22, 1))
	m.ExpectExec("UPDATE .work. SET .*snapshot_id.*status.*").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	if err := publishWork(w, map[string]any{"status": model.WorkStatusPublished}, true); err != nil || w.SnapshotId != 22 {
		t.Fatalf("refresh err=%v snapshot=%d", err, w.SnapshotId)
	}
}

func TestFreezeBeforeCanvasEdit(t *testing.T) {
	m := publicationMock(t)
	const graph = `{"nodes":[{"id":"a","data":{"kind":"text","content":"already public"}}]}`
	const next = `{"nodes":[{"id":"b","data":{"kind":"text","content":"new private edit"}}]}`
	for _, scenario := range []string{"version mismatch", "unchanged", "freeze error", "concurrent change", "saved"} {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .canvas. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "version", "name", "graph"}).AddRow(7, 2, 3, "old", graph))
		version := 3
		sent := next
		if scenario == "version mismatch" {
			version = 1
		}
		if scenario == "unchanged" {
			sent = graph
		}
		if version == 3 && sent != graph {
			m.ExpectQuery("SELECT .* FROM .work. .*status=.*snapshot_id.*show_process.*open_source.*FOR UPDATE").WithArgs(2, 1, 7, 7, 7).
				WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "canvas_id", "show_process", "status"}).AddRow(9, 2, 7, true, 1))
			m.ExpectQuery("SELECT .* FROM .canvas. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "name", "graph"}).AddRow(7, 2, "old", graph))
			insert := m.ExpectExec("INSERT INTO .work_version.")
			if scenario == "freeze error" {
				insert.WillReturnError(errors.New("fail"))
			} else {
				insert.WillReturnResult(sqlmock.NewResult(12, 1))
				rows := int64(1)
				if scenario == "concurrent change" {
					rows = 0
				}
				m.ExpectExec("UPDATE .work. SET .snapshot_id.=.*COALESCE").WillReturnResult(sqlmock.NewResult(0, rows))
			}
		}
		success := scenario == "unchanged" || scenario == "saved"
		if scenario == "saved" {
			for _, table := range []string{"campaign_entry", "ugc_submission", "banner", "banner"} {
				m.ExpectExec("UPDATE ." + table + ". SET .*work_snapshot_id.*WHERE .*work_id.*work_snapshot_id = 0.*work_media_hash").WillReturnResult(sqlmock.NewResult(0, 0))
			}
		}
		if success {
			m.ExpectExec("UPDATE .canvas. SET .*graph.*version.*").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectExec("INSERT INTO .canvas_version.").WillReturnResult(sqlmock.NewResult(1, 1))
			m.ExpectQuery("SELECT .* FROM .canvas_version. WHERE ").WillReturnRows(sqlmock.NewRows([]string{"id"}))
			m.ExpectCommit()
		} else {
			m.ExpectRollback()
		}
		cv := &model.Canvas{Id: 7, UserId: 2}
		_, _, err := model.SaveCanvasDraft(8, cv, version, map[string]any{"graph": sent}, model.CanvasVersionSourceManual, "")
		if success != (err == nil) || (scenario == "saved" && cv.FrozenWorks != 1) {
			t.Fatalf("%s: frozen=%d error=%v", scenario, cv.FrozenWorks, err)
		}
	}
}

func TestWorkCoverChangesReusePublishedGraph(t *testing.T) {
	m := publicationMock(t)
	w := &model.Work{Id: 8, UserId: 2, Status: 1, ShowProcess: true, CanvasId: 7, SnapshotId: 9, CoverUrl: "old", CoverAssetId: 4}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .work_version.").WithArgs(9, 8, 2).WillReturnRows(sqlmock.NewRows([]string{"id", "canvas_id", "graph"}).AddRow(9, 7, `{"canvas":{"id":7}}`))
	m.ExpectExec("INSERT INTO .work_version.").WillReturnResult(sqlmock.NewResult(12, 1))
	m.ExpectExec("UPDATE .work. SET .*cover_asset_id.*cover_url.*snapshot_id.*WHERE .*cover_url.*").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	if err := publishWork(w, map[string]any{"cover_url": "new", "cover_asset_id": 0}, false); err != nil || w.SnapshotId != 12 || w.CoverUrl != "new" || w.CoverAssetId != 0 {
		t.Fatalf("work=%+v err=%v", w, err)
	}
}

func TestCloneHintsPrivateInputsNeverCopied(t *testing.T) {
	m := publicationMock(t)
	w := &model.Work{Id: 8, UserId: 2, Status: 1, ShowProcess: true, CanvasId: 7, SourceCanvasId: 7, OpenSource: 1}
	const graph = `{"nodes":[{"id":"n","data":{"kind":"video","taskId":23,"subjectIds":[42]}}]}`
	m.ExpectQuery("SELECT .* FROM .canvas. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "graph"}).AddRow(7, 2, graph))
	m.ExpectQuery("SELECT .* FROM .generation_task. .*user_id=.*id IN").WithArgs(2, 23).WillReturnRows(sqlmock.NewRows([]string{"id", "model", "type", "params"}).AddRow(23, "sample", "video", `{"prompt":"private","duration":12,"resolution":"720p","url":"private-link"}`))
	v, _, err := model.FreezeWorkVersion(model.DB, w, w, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(v.CloneHints, "private") || !strings.Contains(v.CloneHints, "duration") || !strings.Contains(v.CloneHints, "has_subjects") || !strings.Contains(v.CloneHints, "sample") {
		t.Fatalf("unexpected hints %s", v.CloneHints)
	}
	for _, field := range []string{"sample", "subjectIds", "taskId", "private"} {
		if strings.Contains(v.Data, field) || strings.Contains(v.Graph, field) {
			t.Errorf("public content contains %s", field)
		}
	}
}

func TestCampaignSettlementUsesPublishedVersionAndRollsBack(t *testing.T) {
	m := publicationMock(t)
	for _, scenario := range []string{"already settled", "rank conflict", "award failure", "no matching entries", "success"} {
		m.ExpectBegin()
		status := model.CampaignStatusEnded
		if scenario == "already settled" {
			status = model.CampaignStatusSettled
		}
		prizes := "[]"
		if scenario == "award failure" {
			prizes = `[{"rank_from":1,"rank_to":1,"member_days":2}]`
		}
		m.ExpectQuery("SELECT .* FROM .campaign. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "status", "prizes"}).AddRow(7, status, prizes))
		if status != model.CampaignStatusSettled {
			candidates := sqlmock.NewRows([]string{"id", "user_id", "work_id", "revision", "rank", "likes_snapshot"})
			if scenario != "no matching entries" {
				candidates.AddRow(88, 2, 9, 3, 0, 42)
			}
			m.ExpectQuery("SELECT .* FROM .campaign_entry. JOIN work w ON .*w.user_id=campaign_entry.user_id.*w.status=.*w.deleted_at IS NULL.*work_snapshot_id.*work_media_hash.*ORDER BY w.like_count DESC.*FOR UPDATE").WillReturnRows(candidates)
			if scenario != "no matching entries" {
				rows := int64(1)
				if scenario == "rank conflict" {
					rows = 0
				}
				m.ExpectExec("UPDATE .campaign_entry. SET .*likes_snapshot.*rank.*revision.*rank").WillReturnResult(sqlmock.NewResult(0, rows))
				if scenario == "award failure" {
					m.ExpectQuery("SELECT .* FROM .membership.").WillReturnError(errors.New("failed to extend"))
				}
			}
		}
		success := scenario == "success" || scenario == "no matching entries"
		if success {
			m.ExpectExec("UPDATE .campaign. SET .*status.*WHERE .*status").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectCommit()
		} else {
			m.ExpectRollback()
		}
		if n, err := service.SettleCampaign(7); n != 0 || (err == nil) != success {
			t.Fatalf("%s awarded=%d err=%v", scenario, n, err)
		}
	}
}

func TestCampaignResubmit(t *testing.T) {
	m := publicationMock(t)
	w := samplePublicationWork()
	entry := &model.CampaignEntry{CampaignId: 7, WorkId: w.Id, UserId: w.UserId, WorkPublication: model.PublicationOf(w)}
	token := ""
	for i := 0; i < 3; i++ {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .work. .*FOR UPDATE").WillReturnRows(publicationRows(w))
		m.ExpectQuery("SELECT .* FROM .campaign. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "status"}).AddRow(7, 1))
		m.ExpectQuery("SELECT .* FROM .campaign_entry. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "campaign_id", "work_id", "work_snapshot_id", "work_media_hash", "revision", "status"}).AddRow(52, w.UserId, 7, w.Id, 3, "stale", 4, 1))
		if i == 2 {
			m.ExpectExec("UPDATE .campaign_entry. SET .*prize_points.*revision.*status.*work_media_hash.*work_snapshot_id.*WHERE .*revision").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectCommit()
		} else {
			m.ExpectRollback()
		}
		sent := token
		if i == 1 {
			sent = "no longer valid"
		}
		err := entry.Submit(sent)
		if i == 0 {
			var stale *model.CampaignResubmitRequired
			if !errors.As(err, &stale) || stale.Token == "" {
				t.Fatalf("missing challenge %v", err)
			}
			token = stale.Token
		} else if i == 1 {
			if !errors.Is(err, model.ErrPublicationChanged) {
				t.Fatal(err)
			}
		} else if err != nil || entry.Id != 52 || entry.Revision != 5 || entry.Status != model.CampaignEntryPending {
			t.Fatalf("entry=%+v err=%v", entry, err)
		}
	}
	for _, fields := range []map[string]any{{"rank": 1}, {"status": model.CampaignEntryApproved}} {
		m.ExpectBegin()
		m.ExpectExec("UPDATE .campaign_entry. SET .*revision.*work_id IN .*work_snapshot_id.*work_media_hash").WillReturnResult(sqlmock.NewResult(0, 0))
		m.ExpectCommit()
		if err := model.UpdateCampaignEntryRevision(52, 4, fields); !errors.Is(err, model.ErrNotFound) {
			t.Fatal(err)
		}
	}
}
