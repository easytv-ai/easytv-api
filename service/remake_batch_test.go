package service

import (
	"encoding/json"
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestRemakeAnalysisLimitsAndAccents(t *testing.T) {
	params := map[string]any{"model": "vision", "prompt": "分析分镜", "times": []float64{0, 1, 4.9}, "budget_points": 1}
	if _, err := parseViralAnalysis(params); err != nil {
		t.Fatal(err)
	}
	for _, times := range [][]float64{nil, {-1}, {2, 1}, make([]float64, 17)} {
		params["times"] = times
		if _, err := parseViralAnalysis(params); err == nil {
			t.Fatalf("bad times %v", times)
		}
	}
	samples := make([]byte, 32000)
	for _, i := range []int{0, 2, 10} {
		for j := 1600*i + 1; j < 1600*(i+1); j += 2 {
			samples[j] = 100
		}
	}
	if got := viralAccents(samples); len(got) != 2 || got[0] != 0 || got[1] != 0.5 {
		t.Fatal(got)
	}
}

func TestRemakeRejectsForeignRetakeTask(t *testing.T) {
	mock := mockDB(t)
	mock.ExpectQuery("SELECT .* FROM .generation_task").WillReturnRows(sqlmock.NewRows([]string{"id", "type", "canvas_id", "node_id"}).AddRow(7, "video", 1, "other"))
	if _, err := queueRetakeStitch(&model.MediaJob{UserId: 1, CanvasId: 1, NodeId: "target"}, &model.Asset{Duration: 6}, map[string]any{"clip_task_id": 7}); err == nil {
		t.Fatal("attached a task from another node")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRemakeTrimSlotAndReference(t *testing.T) {
	item := &model.GenerationBatchItem{TrimSlot: 2, Inputs: `[{"asset_id":9,"role":"reference"}]`}
	outputs := []model.MediaOutput{{Type: "video", AssetId: 10, Url: "/upload/a.mp4", Duration: 7.7}, {Type: "video", AssetId: 11, Url: "/upload/b.mp4", Duration: 9.3}}
	if bindTrimmedShot(item, outputs[:1]) == nil {
		t.Fatal("accepted missing slot")
	}
	if err := bindTrimmedShot(item, outputs); err != nil {
		t.Fatal(err)
	}
	var inputs []BatchInput
	if json.Unmarshal([]byte(item.Inputs), &inputs) != nil || len(inputs) != 2 || inputs[0].AssetId != 11 || inputs[0].Role != "reference_video" || inputs[1].AssetId != 9 || item.TrimUrl != outputs[1].Url {
		t.Fatal(item)
	}
}

func TestRemakeRequiresExplicitBudgetIncrease(t *testing.T) {
	b := &model.GenerationBatch{Id: 2, Status: model.BatchPaused, RemakeStage: remakeGenerate, BudgetPoints: 0, EstimatePoints: 13}
	if ResumeBatch(b) == nil || ApproveRemakeBudget(b, 12) == nil || ApproveRemakeBudget(b, 14) == nil {
		t.Fatal("incorrect approval")
	}
	mock := mockDB(t)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .generation_batch.*estimate_points = .*budget_points = .*remake_stage = ").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if err := ApproveRemakeBudget(b, 13); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRemakeComposeOrderAndSize(t *testing.T) {
	items := []*model.GenerationBatchItem{{NodeId: "b", Seq: 0, AssetId: 21, Status: "succeeded"}, {NodeId: "a", Seq: 1, AssetId: 17, Status: "succeeded"}}
	asset := func(id int) (*model.Asset, error) {
		return &model.Asset{Id: id, Type: "video", Url: "/upload/video.mp4"}, nil
	}
	clips, err := remakeClips(items, asset)
	if err != nil || len(clips) != 2 || clips[0].AssetId != 21 || clips[1].AssetId != 17 || *clips[0].OrigVolume != 1 {
		t.Fatal(clips, err)
	}
	items[1].Status = "failed"
	if _, err := remakeClips(items, asset); err == nil {
		t.Fatal("accepted failed shot")
	}
	if w, h := composeOutputSize("9:16", "480p"); w != 480 || h != 854 {
		t.Fatal(w, h)
	}
	if w, h := composeOutputSize("4:3", "480p"); w != 640 || h != 480 {
		t.Fatal(w, h)
	}
}

func TestRemakeOfflineComposeCompletion(t *testing.T) {
	mock := mockDB(t)
	b := &model.GenerationBatch{Id: 5, UserId: 7, Status: "running", RemakeStage: remakeMerge, ComposeJobId: 15, TrimJobId: 10}
	mock.ExpectQuery("SELECT .* FROM .generation_batch_item").WillReturnRows(batchItemRows())
	mock.ExpectQuery("SELECT .* FROM .compose_job").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "status", "output_asset_id", "output_url"}).AddRow(15, 7, 2, 91, "/upload/done.mp4"))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .generation_batch.*output_asset_id.*output_url.*remake_stage.*compose_job_id").WithArgs(sqlmock.AnyArg(), 91, "/upload/done.mp4", "done", "done", sqlmock.AnyArg(), 5, "running", "composing", 10, 15).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	advanceBatch(b)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRemakeFrameWaitAndRecover(t *testing.T) {
	mock := mockDB(t)
	b := &model.GenerationBatch{UserId: 8}
	it := &model.GenerationBatchItem{FrameJobId: 15}
	video := &model.Asset{Id: 20, Type: "video"}
	for _, status := range []int{1, 2} {
		mock.ExpectQuery("SELECT .* FROM .media_job").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "action", "source_asset_id", "status", "outputs"}).AddRow(15, 8, "extract_frame", 20, status, `[{"type":"image","asset_id":42}]`))
		frame, err := remakeFrame(b, it, video)
		if status == 1 && err != errFramePending || status == 2 && (err != nil || frame.Id != 42) {
			t.Fatal(frame, err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRemakeComposeRetryOnlyResumesAssembly(t *testing.T) {
	mock := mockDB(t)
	b := &model.GenerationBatch{Id: 5, Status: "done", RemakeError: "timeout", RemakeStage: remakeMerge, ComposeJobId: 14}
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .generation_batch.*compose_job_id.*remake_stage.*compose_job_id").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if n, err := retryRemakeStage(b); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
