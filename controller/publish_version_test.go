package controller

import (
	"errors"
	"strings"
	"testing"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestPublishedVersionKeepsDraftAndReviewSeparate(t *testing.T) {
	mock := publicationMock(t)
	live := model.Skill{Id: 9, UserId: 2, Status: 1, ReviewStatus: model.SkillReviewPending,
		PublishedVersionId: 10, PendingVersionId: 11, DraftVersionId: 12, Title: "online", Guide: "approved", ReviewRemark: "hidden",
		SubmittedAt: 300, ReviewRevision: 5}
	if !live.PublicVisible() || live.Editable() {
		t.Fatal("线上版本必须可用且不可原地修改")
	}
	owner, admin, public := live, live, live
	versions := func(id int, kind, title string) {
		mock.ExpectQuery("SELECT .* FROM .skill_version. WHERE id IN").WithArgs(id).WillReturnRows(sqlmock.NewRows(
			[]string{"id", "skill_id", "user_id", "kind", "title", "guide", "graph", "cover_asset_id"},
		).AddRow(id, 9, 2, kind, title, title+"-instructions", `{"nodes":[]}`, id+90))
	}
	versions(12, "draft", "private")
	if err := model.AttachSkillVersions([]*model.Skill{&owner}, 2); err != nil || !owner.HasDraft || owner.Title != "private" || owner.CoverAssetId != 102 {
		t.Fatalf("owner=%+v err=%v", owner, err)
	}
	versions(11, "submitted", "submitted")
	if err := model.AttachSkillVersions([]*model.Skill{&admin}, 0); err != nil || admin.Guide != "submitted-instructions" || admin.CoverAssetId != 101 {
		t.Fatalf("admin=%+v err=%v", admin, err)
	}
	public.PublicView()
	if public.Title != "online" || public.Guide != "approved" || public.ReviewRemark != "" || public.ReviewStatus != 2 || public.PendingVersionId != 0 {
		t.Fatalf("public=%+v", public)
	}
	admin.ReviewRevision++
	if admin.SubmissionToken() != live.SubmissionToken() {
		t.Fatal("存草稿不应改变本次已固定的审核批次")
	}
	fields := map[string]any{"review_status": model.SkillReviewPublished}
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .*skill.* SET .*pending_version_id.*published_version_id.*review_revision.*WHERE .*COALESCE").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if err := model.ApproveSkillVersion(&admin, fields); err != nil {
		t.Fatal(err)
	}
	if _, erased := fields["draft_version_id"]; erased || fields["title"] != "submitted" || fields["published_version_id"] != 11 {
		t.Fatalf("审批发布错版或吞掉新草稿: %v", fields)
	}
}

func TestDraftVersionCASRollsBackOnReviewRace(t *testing.T) {
	mock := publicationMock(t)
	s := &model.Skill{Id: 9, UserId: 2, Status: 1, ReviewStatus: 2, ReviewRevision: 3}
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO .skill_version.").WillReturnResult(sqlmock.NewResult(77, 1))
	mock.ExpectExec("UPDATE .*skill.* SET .*draft_version_id.*review_revision.*WHERE .*COALESCE").
		WithArgs(77, 4, sqlmock.AnyArg(), 9, 2, 1, 2, 3).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	if err := model.SaveSkillDraft(s, map[string]any{"title": "private"}); !errors.Is(err, model.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestPublishedVersionRejectAndWithdraw(t *testing.T) {
	mock := publicationMock(t)
	for _, state := range []int{model.SkillReviewRejected, model.SkillReviewPrivate} {
		s := &model.Skill{Id: 9, UserId: 2, Status: 1, ReviewStatus: 1, ReviewRevision: 3,
			PublishedVersionId: 7, PendingVersionId: 8, DraftVersionId: 8}
		fields := map[string]any{"review_status": state}
		mock.ExpectBegin()
		mock.ExpectExec("UPDATE .*skill.* SET .*pending_version_id.*review_revision.*WHERE .*COALESCE").WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()
		if err := model.CloseSkillReview(s, fields, false); err != nil {
			t.Fatal(err)
		}
		if _, changed := fields["published_version_id"]; changed {
			t.Fatal("撤审、驳回不应撤销线上版")
		}
		if state == model.SkillReviewPrivate && fields["review_status"] != model.SkillReviewPublished {
			t.Fatal("撤审后应恢复已上架")
		}
	}
}

func TestFrozenWorkProcessAndClone(t *testing.T) {
	mock := publicationMock(t)
	w := &model.Work{Id: 8, UserId: 2, CanvasId: 7, SourceCanvasId: 7, ShowProcess: true, OpenSource: 1, Status: model.WorkStatusPublished}
	mock.ExpectQuery("SELECT .* FROM .canvas. .*ORDER BY id FOR UPDATE").WithArgs(2, 7).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "name", "graph"}).AddRow(7, 2, "canvas",
			`{"nodes":[{"id":"n1","data":{"kind":"text","content":"published","taskId":88,"assetId":99,"taskError":"private"}}],"edges":[]}`))
	mock.ExpectQuery("SELECT .* FROM .generation_task.").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	v, src, err := model.FreezeWorkVersion(model.DB, w, w, true)
	if err != nil || src == nil || !strings.Contains(v.Graph, "published") || !strings.Contains(v.Data, "published") {
		t.Fatalf("v=%+v err=%v", v, err)
	}
	for _, secret := range []string{"taskId", "assetId", "private"} {
		if strings.Contains(v.Graph, secret) || strings.Contains(v.Data, secret) {
			t.Fatalf("公开快照含 %s", secret)
		}
	}
	w.SnapshotId = 123
	expect := func() {
		mock.ExpectQuery("SELECT .* FROM .work_version. WHERE id = .*work_id = .*user_id = ").WithArgs(123, 8, 2).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "work_id", "canvas_id", "source_canvas_id", "graph", "data"}).AddRow(123, 2, 8, 7, 7, v.Graph, v.Data))
	}
	expect()
	process, err := readWorkProcess(w)
	if err != nil || len(process.Nodes) != 1 || process.Nodes[0]["content"] != "published" {
		t.Fatalf("process=%+v err=%v", process, err)
	}
	expect()
	clone, err := w.CloneSource()
	if err != nil || clone.Graph != v.Data {
		t.Fatalf("clone=%+v err=%v", clone, err)
	}
	next := *w
	next.OpenSource = 0
	expect()
	narrow, src, err := model.FreezeWorkVersion(model.DB, w, &next, false)
	if err != nil || src != nil || narrow.Graph != v.Graph || narrow.Data != "" {
		t.Fatalf("narrow=%+v err=%v", narrow, err)
	}
	w.Status = model.WorkStatusUnlisted
	if _, err := w.CloneSource(); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("下架作品不得再做同款")
	}
}

func TestFrozenWorkMissingDoesNotReadCurrentCanvas(t *testing.T) {
	mock := publicationMock(t)
	w := &model.Work{Id: 8, UserId: 2, CanvasId: 7, SourceCanvasId: 7, ShowProcess: true, OpenSource: 1, Status: model.WorkStatusPublished, SnapshotId: 123}
	for i := 0; i < 2; i++ {
		mock.ExpectQuery("SELECT .* FROM .work_version.").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	if _, err := w.CloneSource(); !errors.Is(err, model.ErrNotFound) {
		t.Fatal(err)
	}
	if _, err := readWorkProcess(w); !errors.Is(err, model.ErrNotFound) {
		t.Fatal(err)
	}
	w.SnapshotId = 0
	if _, changed := nextWorkSnapshot(w, map[string]any{"title": "title", "show_process": true, "open_source": 1}); changed {
		t.Fatal("旧作品普通编辑不应隐式升级")
	}
	if _, changed := nextWorkSnapshot(w, map[string]any{"show_process": false, "open_source": 0}); !changed {
		t.Fatal("变更权限时应冻结当前授权")
	}
}

func TestFrozenVideoOnlyAtomicCreation(t *testing.T) {
	mock := publicationMock(t)
	for _, success := range []bool{true, false} {
		w := &model.Work{UserId: 2, CanvasId: 7, Status: model.WorkStatusPublished}
		mock.ExpectBegin()
		mock.ExpectExec("INSERT INTO .work. ").WillReturnResult(sqlmock.NewResult(8, 1))
		insert := mock.ExpectExec("INSERT INTO .work_version. ")
		if success {
			insert.WillReturnResult(sqlmock.NewResult(123, 1))
			mock.ExpectExec("UPDATE .*work.* SET .*snapshot_id.*WHERE .*COALESCE").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit()
		} else {
			insert.WillReturnError(errors.New("snapshot failed"))
			mock.ExpectRollback()
		}
		err := publishWork(w, nil, true)
		if success && (err != nil || w.SnapshotId != 123) || !success && (err == nil || w.Id != 0) {
			t.Fatalf("success=%v w=%+v err=%v", success, w, err)
		}
	}
}
