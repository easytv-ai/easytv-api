package service

import (
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestBrowserFrameHandoff(t *testing.T) {
	db := mockDB(t)
	b := &model.GenerationBatch{Id: 7, UserId: 8, CanvasId: 29, Status: model.BatchRunning}
	prev := &model.GenerationBatchItem{NodeId: "v1", Status: model.BatchItemSubmitted}
	next := &model.GenerationBatchItem{Id: 2, NodeId: "v2", Type: "video", Model: "fit", Params: `{"resolution":"720p","ratio":"9:16"}`, Inputs: "[]", Status: model.BatchItemWaiting,
		Depends: `[{"node_id":"v1","role":"first_frame","from":"browser_frame"}]`}
	items := []*model.GenerationBatchItem{prev, next}
	nodes := map[string]*model.GenerationBatchItem{"v1": prev, "v2": next}
	var graph map[string]composeGraphNode
	fillBrowserFrameRequests(b, items)
	if next.BrowserFrame != nil || dependsOnLastFrame(next, false) {
		t.Fatal("still waiting for source, no server extraction")
	}
	prev.Status, prev.AssetId = model.BatchItemSucceeded, 555
	db.ExpectQuery("SELECT .* FROM `model_price`").WillReturnRows(sqlmock.NewRows([]string{"model", "frame_match"}).AddRow("fit", 1))
	fillBrowserFrameRequests(b, items)
	req := next.BrowserFrame
	if req == nil || req.SourceAssetId != 555 || req.Width != 720 || req.Height != 1280 {
		t.Fatalf("request: %+v", req)
	}
	if _, ready, err := batchInputs(b, next, nodes, &graph); err != nil || ready {
		t.Fatalf("must wait for browser: %v", err)
	}
	if validBrowserFrame(req, &model.Asset{Type: "video", Width: 720, Height: 1280}) || validBrowserFrame(req, &model.Asset{Type: "image", Width: 1280, Height: 720}) {
		t.Fatal("invalid image accepted")
	}
	if !validBrowserFrame(req, &model.Asset{Type: "image", Width: 720, Height: 1280}) {
		t.Fatal("valid image rejected")
	}
	next.Depends = `[{"node_id":"v1","role":"first_frame","from":"browser_frame","asset_id":999}]`
	inputs, ready, err := batchInputs(b, next, nodes, &graph)
	if err != nil || !ready || len(inputs) != 1 || inputs[0].AssetId != 999 || inputs[0].Role != "first_frame" || next.SettledFrameAssetId() != 999 {
		t.Fatalf("inputs=%+v ready=%v err=%v", inputs, ready, err)
	}
	b.Status = model.BatchPaused
	if err := AcceptBrowserFrame(b, BrowserFrameResult{ItemId: 2, SourceAssetId: 555, AssetId: 999}); err != model.ErrBatchStatus {
		t.Fatal("paused batch accepted frame")
	}
	if err := db.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestBrowserFrameAcceptOnce(t *testing.T) {
	db := mockDB(t)
	b := &model.GenerationBatch{Id: 7, UserId: 8, CanvasId: 29, Status: model.BatchRunning}
	rows := func() {
		db.ExpectQuery("SELECT .* FROM `generation_batch_item`").WillReturnRows(batchItemRows().
			AddRow(1, 7, "v1", "video", "video", "fit", "one", "{}", "[]", "[]", "succeeded", 2, 100, 555, 1, 0).
			AddRow(2, 7, "v2", "video", "video", "fit", "two", "{}", "[]", `[{"node_id":"v1","role":"first_frame","from":"browser_frame"}]`, "waiting", 2, 0, 0, 0, 1))
		db.ExpectQuery("SELECT .* FROM `model_price`").WillReturnRows(sqlmock.NewRows([]string{"model", "frame_match"}).AddRow("fit", 0))
	}
	rows()
	if err := AcceptBrowserFrame(b, BrowserFrameResult{ItemId: 2, SourceAssetId: 123, AssetId: 999}); err != model.ErrBatchStatus {
		t.Fatal("accepted stale source")
	}
	rows()
	db.ExpectQuery("SELECT .* FROM `asset`").WillReturnRows(sqlmock.NewRows([]string{"id", "type"}).AddRow(555, "video"))
	db.ExpectQuery("SELECT .* FROM `asset`").WillReturnRows(sqlmock.NewRows([]string{"id", "type"}).AddRow(999, "image"))
	db.ExpectBegin()
	db.ExpectExec("UPDATE `generation_batch_item`.*batch_id IN .*SELECT .*generation_batch.*AND depends =").WillReturnResult(sqlmock.NewResult(0, 1))
	db.ExpectCommit()
	if err := AcceptBrowserFrame(b, BrowserFrameResult{ItemId: 2, SourceAssetId: 555, AssetId: 999}); err != nil {
		t.Fatal(err)
	}
	if err := db.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestBrowserFrameResumeOlderStudioBatch(t *testing.T) {
	it := &model.GenerationBatchItem{Layer: "video", Type: model.TaskTypeVideo,
		Depends: `[{"node_id":"v1","role":"first_frame","from":"last_frame"}]`}
	if dependsOnLastFrame(it, false) || !browserFrameDependency(it, it.ParseDepends()[0]) {
		t.Fatal("pending shots in an older studio batch should wait for the browser")
	}
	it.Layer = "viral_shot"
	if !dependsOnLastFrame(it, true) || browserFrameDependency(it, it.ParseDepends()[0]) {
		t.Fatal("unrelated jobs must retain their original dependency handling")
	}
}
