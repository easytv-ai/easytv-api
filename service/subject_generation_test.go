package service

import (
	"errors"
	"slices"
	"testing"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestSubjectGenerationSelection(t *testing.T) {
	for kind := range model.SubjectKinds {
		views, err := selectSubjectViews(kind, nil)
		if err != nil || len(views) != 3 {
			t.Fatalf("default %s: %v %v", kind, views, err)
		}
	}
	views, err := selectSubjectViews(model.SubjectKindCharacter, []string{"面部", "背面", "正面"})
	if err != nil || len(views) != 3 || views[0].Label != "正面" || views[1].Label != "背面" || views[2].Label != "面部" {
		t.Fatalf("wrong anchor or order: %v %v", views, err)
	}
	for _, labels := range [][]string{{}, {"全景", "全景"}, {"正面"}} {
		if _, err := selectSubjectViews(model.SubjectKindScene, labels); err == nil {
			t.Errorf("accepted invalid views %q", labels)
		}
	}
}

func TestSubjectGenerationCheckQuoteAndCapacity(t *testing.T) {
	s := &model.Subject{Refs: `[{"label":"正面"},{},{},{},{},{}]`}
	q := &SubjectViewQuote{Model: "m", Points: 3, views: []subjectView{{Label: "正面"}}, inputs: `[{"asset_id":8}]`}
	points := 3
	req := SubjectViewRequest{Model: "m", ExpectedPoints: &points}
	if err := q.check(s, req); err != nil {
		t.Fatalf("same label at capacity: %v", err)
	}
	points = 2
	if q.check(s, req) == nil {
		t.Fatal("stale price was accepted")
	}
	points = 3
	q.views[0].Label = "背面"
	if q.check(s, req) == nil {
		t.Fatal("accepted seventh image")
	}
	q.inputs = "[]"
	s.Refs = "[]"
	if q.check(s, req) == nil {
		t.Fatal("no image or description")
	}
}

func TestSubjectGenerationPreservesOrderAndFailures(t *testing.T) {
	s := &model.Subject{Id: 5, Refs: `[{"asset_id":2,"label":"原图"},{"asset_id":4,"label":"侧面"},{"asset_id":7,"label":"正面"}]`}
	tasks := []*model.GenerationTask{
		{NodeId: "subject-5-正面", Status: model.TaskStatusFailed},
		{NodeId: "subject-5-背面", Status: model.TaskStatusSucceeded, ResultAssetId: 8},
		{NodeId: "subject-5-侧面", Status: model.TaskStatusSucceeded, ResultAssetId: 9},
	}
	want := []model.SubjectRef{{AssetId: 2, Label: "原图"}, {AssetId: 9, Label: "侧面"}, {AssetId: 7, Label: "正面"}, {AssetId: 8, Label: "背面"}}
	refs, err := mergeSubjectViews(s, tasks)
	if err != nil || !slices.Equal(refs, want) {
		t.Fatalf("merged refs: %v %v", refs, err)
	}
	tasks[0].Status = model.TaskStatusPending
	if _, err := mergeSubjectViews(s, tasks); err == nil {
		t.Fatal("synced an incomplete batch")
	}
}

func TestSubjectGenerationPrivateProgressAndStaleSync(t *testing.T) {
	s := &model.Subject{UserId: 7, Generation: model.SubjectGeneration{TaskIds: []int{4, 5}}}
	s.FillView(7)
	if !slices.Equal(s.GenerationTaskIds, []int{4, 5}) {
		t.Fatal("owner cannot recover running tasks")
	}
	s.FillView(9)
	if len(s.GenerationTaskIds) > 0 {
		t.Fatal("tasks visible to other users")
	}
	if SyncSubjectRefs(s, []int{3, 4}) == nil {
		t.Fatal("accepted stale sync")
	}
	if !errors.Is(s.UpdateFields(map[string]any{"refs": "[]"}), model.ErrTaskStatus) || !errors.Is(s.DeleteIfIdle(), model.ErrTaskStatus) {
		t.Fatal("in-flight generation must prevent edits and deletion")
	}
	s.Generation.Synced = true
	if err := SyncSubjectRefs(s, []int{4, 5}); err != nil {
		t.Fatal(err)
	}
}

func TestSubjectGenerationInputsPreferCover(t *testing.T) {
	mock := agentTestDB(t)
	mock.ExpectQuery("SELECT .* FROM .asset. WHERE").WithArgs(7, 4, 1, 2, 3).WillReturnRows(
		sqlmock.NewRows([]string{"id", "type", "team_id"}).AddRow(2, "image", 1).AddRow(1, "image", 0).AddRow(4, "image", 1).AddRow(3, "image", 1))
	got, err := subjectImageInputs(&model.Subject{UserId: 7, TeamId: 1, CoverAssetId: 4, Refs: `[{"asset_id":1},{"asset_id":2},{"asset_id":4},{"asset_id":3}]`})
	if err != nil || got != `[{"asset_id":4,"role":"image"},{"asset_id":2,"role":"image"}]` {
		t.Fatalf("inputs: %s %v", got, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSubjectGenerationDuplicateRequest(t *testing.T) {
	mock := agentTestDB(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM .subject. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "generation"}).AddRow(5, 7, `{"request_id":"req","task_ids":[42]}`))
	mock.ExpectCommit()
	s := &model.Subject{Id: 5, UserId: 7}
	tasks, err := reserveSubjectViews(s, &SubjectViewQuote{}, "req", "mock", 7)
	if err != nil || len(tasks) > 0 || !slices.Equal(s.Generation.TaskIds, []int{42}) {
		t.Fatalf("duplicate request: %v %v", tasks, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestSubjectGenerationReservationRollsBack(t *testing.T) {
	mock := agentTestDB(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM .subject. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id"}).AddRow(5, 7))
	mock.ExpectExec("INSERT INTO .generation_task.").WillReturnResult(sqlmock.NewResult(12, 1))
	mock.ExpectExec("UPDATE .generation_task. SET .*payer_id").WillReturnResult(sqlmock.NewResult(0, 1))
	injected := errors.New("second task failed")
	mock.ExpectExec("INSERT INTO .generation_task.").WillReturnError(injected)
	mock.ExpectRollback()
	s := &model.Subject{Id: 5, UserId: 7}
	q := &SubjectViewQuote{Model: "m", CanReference: true, views: []subjectView{{Label: "正面"}, {Label: "侧面"}}, inputs: "[]"}
	_, err := reserveSubjectViews(s, q, "req", "mock", 7)
	if !errors.Is(err, injected) {
		t.Fatalf("batch failure: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
