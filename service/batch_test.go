package service

import (
	"fmt"
	"strings"
	"testing"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestStopPendingBatchPreventsStaleSubmit(t *testing.T) {
	mock := mockDB(t)
	stubNoLiveTask(t)
	old := batchSubmitter
	t.Cleanup(func() { batchSubmitter = old })
	batchSubmitter = func(*model.GenerationTask) (*model.GenerationTask, error) {
		t.Fatal("stale worker submitted a cancelled item")
		return nil, nil
	}
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch`").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE `generation_batch_item`.*batch_id = .*status = ").WithArgs("cancelled", sqlmock.AnyArg(), 7, "waiting").WillReturnResult(sqlmock.NewResult(0, 3))
	mock.ExpectCommit()
	if err := model.StopPendingBatch(7); err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("SELECT .* FROM `generation_batch_item`").WillReturnRows(batchItemRows().
		AddRow(2, 7, "video-2", "viral_shot", "video", "wan", "镜头2", "{}", "[]", "[]", "waiting", 2, 0, 0, 0, 1))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch_item`.*batch_id IN .*SELECT .*generation_batch").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch`").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	advanceBatch(&model.GenerationBatch{Id: 7, UserId: 8, CanvasId: 29, Status: model.BatchRunning})
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestReferenceOnlyShotDependsOnOrder(t *testing.T) {
	previous := &model.GenerationBatchItem{Status: model.BatchItemSubmitted, AssetId: 9}
	nodes := map[string]*model.GenerationBatchItem{"a": previous}
	item := &model.GenerationBatchItem{Inputs: `[{"asset_id":42,"role":"reference"}]`, Depends: `[{"node_id":"a","role":""}]`}
	if _, ok, err := batchInputs(nil, item, nodes, nil); ok || err != nil {
		t.Fatal("second shot did not wait")
	}
	previous.Status = model.BatchItemSucceeded
	if refs, ok, err := batchInputs(nil, item, nodes, nil); err != nil || !ok || len(refs) != 1 || refs[0].AssetId != 42 {
		t.Fatalf("unexpected references: %+v", refs)
	}
}

func TestBatchCycle(t *testing.T) {
	ok := []BatchItemRequest{
		{NodeId: "image-1"},
		{NodeId: "image-2", Depends: []model.BatchDepend{{NodeId: "image-1", Role: "character"}}},
		{NodeId: "video-1", Depends: []model.BatchDepend{{NodeId: "image-2", Role: "first_frame"}}},
	}
	if c := batchCycle(ok); c != "" {
		t.Fatalf("无环却报环: %s", c)
	}
	bad := append(ok, BatchItemRequest{NodeId: "image-1", Depends: []model.BatchDepend{{NodeId: "video-1"}}})
	bad[0].Depends = []model.BatchDepend{{NodeId: "video-1"}}
	if c := batchCycle(bad); c == "" {
		t.Fatal("成环应报错")
	}
}

func batchItemRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "batch_id", "node_id", "layer", "type", "model", "prompt", "params", "inputs", "depends", "status", "estimate", "task_id", "asset_id", "attempts", "seq"})
}

func stubNoLiveTask(t *testing.T) {
	t.Helper()
	old := batchExistingTask
	batchExistingTask = func(*model.GenerationBatch, string) (int, string, int) { return 0, "", 0 }
	t.Cleanup(func() { batchExistingTask = old })
}

// TestAdvanceBatchDependencyOrder 依赖没就绪不提交；上游成功后下游带着上游产物（按依赖角色）提交。
func TestAdvanceBatchDependencyOrder(t *testing.T) {
	stubNoLiveTask(t)
	mock := mockDB(t)
	var submitted []*model.GenerationTask
	old := batchSubmitter
	batchSubmitter = func(task *model.GenerationTask) (*model.GenerationTask, error) {
		task.Id, task.PointsFrozen, task.Status = 100+len(submitted), 2, model.TaskStatusPending
		submitted = append(submitted, task)
		return task, nil
	}
	defer func() { batchSubmitter = old }()
	b := &model.GenerationBatch{Id: 7, UserId: 8, CanvasId: 29, Status: model.BatchRunning}

	// 第 1 轮：角色图可以提交，分镜图等角色图
	mock.ExpectQuery("SELECT .* FROM `generation_batch_item`").WillReturnRows(batchItemRows().
		AddRow(1, 7, "image-1", "character", "image", "gpt-image-2", "角色", "{}", `[]`, `[]`, "waiting", 2, 0, 0, 0, 0).
		AddRow(2, 7, "image-2", "shot_image", "image", "gpt-image-2", "分镜", "{}", `[{"asset_id":9,"role":"style"}]`, `[{"node_id":"image-1","role":"character"}]`, "waiting", 2, 0, 0, 0, 1))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch_item`.*batch_id IN .*SELECT .*generation_batch").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch_item`").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch`").WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectCommit()
	advanceBatch(b)
	if len(submitted) != 1 || submitted[0].NodeId != "image-1" {
		t.Fatalf("第 1 轮应只提交 image-1: %+v", submitted)
	}

	// 第 2 轮：角色图任务成功（产物 555）→ 分镜图带 style 静态输入 + character=555 提交
	mock.ExpectQuery("SELECT .* FROM `generation_batch_item`").WillReturnRows(batchItemRows().
		AddRow(1, 7, "image-1", "character", "image", "gpt-image-2", "角色", "{}", `[]`, `[]`, "submitted", 2, 100, 0, 1, 0).
		AddRow(2, 7, "image-2", "shot_image", "image", "gpt-image-2", "分镜", "{}", `[{"asset_id":9,"role":"style"}]`, `[{"node_id":"image-1","role":"character"}]`, "waiting", 2, 0, 0, 0, 1))
	mock.ExpectQuery("SELECT .* FROM `generation_task`").WillReturnRows(sqlmock.NewRows([]string{"id", "status", "result_asset_id"}).AddRow(100, "succeeded", 555))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch_item`").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch_item`.*batch_id IN .*SELECT .*generation_batch").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch_item`").WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch`").WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectCommit()
	b.SpentPoints = 2
	advanceBatch(b)
	if len(submitted) != 2 || submitted[1].NodeId != "image-2" {
		t.Fatalf("第 2 轮应提交 image-2: %+v", submitted)
	}
	if !strings.Contains(submitted[1].Inputs, `{"asset_id":9,"role":"style"}`) || !strings.Contains(submitted[1].Inputs, `{"asset_id":555,"role":"character"}`) {
		t.Fatalf("分镜图输入 = %s", submitted[1].Inputs)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// TestAdvanceBatchBudgetPause 再提交会超预算就暂停批次，不提交。
func TestAdvanceBatchBudgetPause(t *testing.T) {
	stubNoLiveTask(t)
	mock := mockDB(t)
	old := batchSubmitter
	batchSubmitter = func(task *model.GenerationTask) (*model.GenerationTask, error) {
		t.Fatal("超预算不该提交")
		return nil, nil
	}
	defer func() { batchSubmitter = old }()
	b := &model.GenerationBatch{Id: 7, UserId: 8, CanvasId: 29, Status: model.BatchRunning, BudgetPoints: 10, SpentPoints: 8}
	mock.ExpectQuery("SELECT .* FROM `generation_batch_item`").WillReturnRows(batchItemRows().
		AddRow(3, 7, "video-1", "shot_video", "video", "hailuo-02", "镜头", "{}", `[]`, `[]`, "waiting", 18, 0, 0, 0, 0))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch` SET .*pause_reason").WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch` SET").WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectCommit()
	advanceBatch(b)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

// TestAdvanceBatchSkipDownstream 上游失败，下游级联标跳过。
func TestAdvanceBatchSkipDownstream(t *testing.T) {
	stubNoLiveTask(t)
	mock := mockDB(t)
	mock.MatchExpectationsInOrder(true)
	b := &model.GenerationBatch{Id: 7, UserId: 8, CanvasId: 29, Status: model.BatchPaused}
	mock.ExpectQuery("SELECT .* FROM `generation_batch_item`").WillReturnRows(batchItemRows().
		AddRow(1, 7, "image-2", "shot_image", "image", "m", "分镜", "{}", `[]`, `[]`, "failed", 2, 100, 0, 1, 0).
		AddRow(2, 7, "video-1", "shot_video", "video", "m", "镜头", "{}", `[]`, `[{"node_id":"image-2","role":"first_frame"}]`, "waiting", 2, 0, 0, 0, 1).
		AddRow(3, 7, "audio-1", "voice", "audio", "m", "配音", "{}", `[]`, `[{"node_id":"video-1"}]`, "waiting", 2, 0, 0, 0, 2))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch_item` SET `error`=\\?,`status`=\\?").WithArgs("上游节点 image-2 没有生成成功", "skipped", sqlmock.AnyArg(), 2, "waiting").WillReturnResult(sqlmock.NewResult(2, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch_item` SET `error`=\\?,`status`=\\?").WithArgs("上游节点 video-1 没有生成成功", "skipped", sqlmock.AnyArg(), 3, "waiting").WillReturnResult(sqlmock.NewResult(3, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch` SET").WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectCommit()
	// 全部结束 → 批次标 done（后面的埋点 / 站内信写库不在这里断言）
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch` SET .*finished_at").WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectCommit()
	advanceBatch(b)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

func TestBatchInputsLastFrame(t *testing.T) {
	b := &model.GenerationBatch{Id: 7, UserId: 8}
	var graph map[string]composeGraphNode
	byNode := map[string]*model.GenerationBatchItem{
		"video-1": {Status: model.BatchItemSucceeded, AssetId: 555},
	}
	waiting := &model.GenerationBatchItem{
		Inputs:  `[{"asset_id":7,"role":"reference_video"}]`,
		Depends: `[{"node_id":"video-1","role":"first_frame","from":"last_frame"}]`,
	}
	if _, ready, err := batchInputs(b, waiting, byNode, &graph); ready || err != nil {
		t.Fatal("末帧还没抽，不该提交")
	}
	readyItem := &model.GenerationBatchItem{
		Inputs:  `[{"asset_id":7,"role":"reference_video"}]`,
		Depends: `[{"node_id":"video-1","role":"first_frame","from":"last_frame","asset_id":900}]`,
	}
	inputs, ready, err := batchInputs(b, readyItem, byNode, &graph)
	if !ready || err != nil {
		t.Fatal("末帧已抽，应该可以提交")
	}
	got := ""
	for _, in := range inputs {
		got += fmt.Sprintf("%d:%s ", in.AssetId, in.Role)
	}
	if !strings.Contains(got, "7:reference_video") || !strings.Contains(got, "900:first_frame") || strings.Contains(got, "555:") {
		t.Fatalf("输入应是原片参考视频 + 末帧图，得到 %s", got)
	}
}

func TestSettleLastFrameExtractsAndStripsReferenceVideo(t *testing.T) {
	calls := 0
	oldExtract, oldRoles := lastFrameExtractor, videoRoleReader
	lastFrameExtractor = func(userId int, video *model.Asset) (*model.Asset, error) {
		calls++
		if userId != 8 || video.Id != 555 || video.Type != model.AssetTypeVideo {
			t.Fatalf("抽错了视频 user=%d asset=%+v", userId, video)
		}
		return &model.Asset{Id: 900, Type: model.AssetTypeImage}, nil
	}
	videoRoleReader = func(string) (bool, bool, bool) { return true, false, true }
	oldAsset := batchOwnedAsset
	batchOwnedAsset = func(userId, teamId, assetId int) (*model.Asset, error) {
		if assetId == 900 {
			return &model.Asset{Id: 900, Type: model.AssetTypeImage}, nil
		}
		return nil, fmt.Errorf("missing")
	}
	t.Cleanup(func() {
		lastFrameExtractor, videoRoleReader, batchOwnedAsset = oldExtract, oldRoles, oldAsset
	})
	it := &model.GenerationBatchItem{
		Model:   "kling",
		Params:  `{"mode":"reference","duration":5}`,
		Inputs:  `[{"asset_id":7,"role":"reference_video"},{"asset_id":8,"role":"reference"}]`,
		Depends: `[{"node_id":"video-1","role":"first_frame","from":"last_frame"}]`,
	}
	upstream := func(string) (*model.Asset, bool) {
		return &model.Asset{Id: 555, Type: model.AssetTypeVideo}, true
	}
	fail, changed := settleLastFrameItem(8, it, upstream)
	if fail != "" || !changed || calls != 1 {
		t.Fatalf("fail=%q changed=%v calls=%d", fail, changed, calls)
	}
	if !strings.Contains(it.Depends, `"asset_id":900`) {
		t.Fatalf("依赖应记下末帧：%s", it.Depends)
	}
	if strings.Contains(it.Inputs, "reference_video") || !strings.Contains(it.Inputs, `"asset_id":8`) {
		t.Fatalf("不收参考视频时应去掉原片、留下替换图：%s", it.Inputs)
	}
	if !strings.Contains(it.Params, `"fl2v"`) {
		t.Fatalf("应改成首帧驱动：%s", it.Params)
	}
	fail, changed = settleLastFrameItem(8, it, upstream)
	if fail != "" || changed || calls != 1 {
		t.Fatalf("抽过的末帧不应再抽：fail=%q changed=%v calls=%d", fail, changed, calls)
	}
}

func TestSettleLastFrameDropsRolesExcludedByFirstFrame(t *testing.T) {
	oldExtract, oldRoles, oldExcludes := lastFrameExtractor, videoRoleReader, firstFrameExcludesReader
	lastFrameExtractor = func(int, *model.Asset) (*model.Asset, error) {
		return &model.Asset{Id: 900, Type: model.AssetTypeImage}, nil
	}
	videoRoleReader = func(string) (bool, bool, bool) { return true, true, true }
	firstFrameExcludesReader = func(string) ([]string, bool) {
		return []string{"reference_video", "reference_image"}, true
	}
	t.Cleanup(func() {
		lastFrameExtractor, videoRoleReader, firstFrameExcludesReader = oldExtract, oldRoles, oldExcludes
	})
	it := &model.GenerationBatchItem{
		Model:   "wan3.0-video",
		Params:  `{"mode":"reference","duration":3}`,
		Inputs:  `[{"asset_id":7,"role":"reference_video"},{"asset_id":8,"role":"reference"}]`,
		Depends: `[{"node_id":"video-1","role":"first_frame","from":"last_frame"}]`,
	}
	fail, changed := settleLastFrameItem(8, it, func(string) (*model.Asset, bool) {
		return &model.Asset{Id: 555, Type: model.AssetTypeVideo}, true
	})
	if fail != "" || !changed {
		t.Fatalf("fail=%q changed=%v", fail, changed)
	}
	if strings.Contains(it.Inputs, "reference_video") || strings.Contains(it.Inputs, `"asset_id":8`) {
		t.Fatalf("首帧互斥的参考视频和替换图都应去掉：%s", it.Inputs)
	}
	if !strings.Contains(it.Depends, `"asset_id":900`) || !strings.Contains(it.Params, `"fl2v"`) {
		t.Fatalf("应留下末帧并改成首帧驱动：depends=%s params=%s", it.Depends, it.Params)
	}
}

func TestSettleLastFrameKeepsReferenceWhenUnconstrained(t *testing.T) {
	oldExtract, oldRoles, oldExcludes := lastFrameExtractor, videoRoleReader, firstFrameExcludesReader
	lastFrameExtractor = func(int, *model.Asset) (*model.Asset, error) {
		return &model.Asset{Id: 900, Type: model.AssetTypeImage}, nil
	}
	videoRoleReader = func(string) (bool, bool, bool) { return true, true, true }
	firstFrameExcludesReader = func(string) ([]string, bool) { return nil, false }
	t.Cleanup(func() {
		lastFrameExtractor, videoRoleReader, firstFrameExcludesReader = oldExtract, oldRoles, oldExcludes
	})
	it := &model.GenerationBatchItem{
		Model:   "seedance-2.0",
		Params:  `{"mode":"reference","duration":5}`,
		Inputs:  `[{"asset_id":7,"role":"reference_video"},{"asset_id":8,"role":"reference"}]`,
		Depends: `[{"node_id":"video-1","role":"first_frame","from":"last_frame"}]`,
	}
	fail, changed := settleLastFrameItem(8, it, func(string) (*model.Asset, bool) {
		return &model.Asset{Id: 555, Type: model.AssetTypeVideo}, true
	})
	if fail != "" || !changed {
		t.Fatalf("fail=%q changed=%v", fail, changed)
	}
	if !strings.Contains(it.Inputs, "reference_video") || !strings.Contains(it.Inputs, `"asset_id":8`) {
		t.Fatalf("没写互斥时应留下参考视频和替换图：%s", it.Inputs)
	}
	if strings.Contains(it.Params, `"fl2v"`) {
		t.Fatalf("参考视频还在，不该改成首帧驱动：%s", it.Params)
	}
}

func TestSettleLastFrameRejectsModelWithoutFirstFrame(t *testing.T) {
	calls := 0
	oldExtract, oldRoles := lastFrameExtractor, videoRoleReader
	lastFrameExtractor = func(int, *model.Asset) (*model.Asset, error) {
		calls++
		return &model.Asset{Id: 900, Type: model.AssetTypeImage}, nil
	}
	videoRoleReader = func(string) (bool, bool, bool) { return false, true, true }
	t.Cleanup(func() {
		lastFrameExtractor, videoRoleReader = oldExtract, oldRoles
	})
	it := &model.GenerationBatchItem{
		Model:   "ref-only",
		Inputs:  `[{"asset_id":7,"role":"reference_video"}]`,
		Depends: `[{"node_id":"video-1","role":"first_frame","from":"last_frame"}]`,
	}
	fail, _ := settleLastFrameItem(8, it, func(string) (*model.Asset, bool) {
		return &model.Asset{Id: 555, Type: model.AssetTypeVideo}, true
	})
	if !strings.Contains(fail, "不收首帧") || calls != 0 {
		t.Fatalf("不收首帧应直接失败且不抽帧：fail=%q calls=%d", fail, calls)
	}
}

func TestSettleLastFrameWaitsForPreviousShot(t *testing.T) {
	it := &model.GenerationBatchItem{Depends: `[{"node_id":"video-1","role":"first_frame","from":"last_frame"}]`}
	fail, changed := settleLastFrameItem(8, it, func(string) (*model.Asset, bool) { return nil, false })
	if fail != "" || changed {
		t.Fatalf("上一镜未完成应继续等：fail=%q changed=%v", fail, changed)
	}
}

func TestAdvanceBatchWaitsToChainLastFrame(t *testing.T) {
	stubNoLiveTask(t)
	mock := mockDB(t)
	extracted := 0
	oldExtract := lastFrameExtractor
	lastFrameExtractor = func(int, *model.Asset) (*model.Asset, error) {
		extracted++
		return &model.Asset{Id: 900, Type: model.AssetTypeImage}, nil
	}
	t.Cleanup(func() { lastFrameExtractor = oldExtract })
	var submitted []string
	oldSubmit := batchSubmitter
	batchSubmitter = func(task *model.GenerationTask) (*model.GenerationTask, error) {
		submitted = append(submitted, task.NodeId)
		task.Id, task.PointsFrozen, task.Status = 100, 2, model.TaskStatusPending
		return task, nil
	}
	t.Cleanup(func() { batchSubmitter = oldSubmit })
	b := &model.GenerationBatch{Id: 7, UserId: 8, CanvasId: 29, Status: model.BatchRunning}
	mock.ExpectQuery("SELECT .* FROM `generation_batch_item`").WillReturnRows(batchItemRows().
		AddRow(1, 7, "video-1", "viral_shot", "video", "wan", "镜头1", `{"mode":"reference"}`, `[{"asset_id":7,"role":"reference_video"}]`, `[]`, "waiting", 2, 0, 0, 0, 0).
		AddRow(2, 7, "video-2", "viral_shot", "video", "wan", "镜头2", `{"mode":"reference"}`, `[{"asset_id":7,"role":"reference_video"}]`, `[{"node_id":"video-1","role":"first_frame","from":"last_frame"}]`, "waiting", 2, 0, 0, 0, 1))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch_item`.*batch_id IN .*SELECT .*generation_batch").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch_item`").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `generation_batch`").WillReturnResult(sqlmock.NewResult(7, 1))
	mock.ExpectCommit()
	advanceBatch(b)
	if extracted != 0 {
		t.Fatalf("上一镜还没成片不该抽帧，抽了 %d 次", extracted)
	}
	if len(submitted) != 1 || submitted[0] != "video-1" {
		t.Fatalf("应只提交第一镜: %v", submitted)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet: %v", err)
	}
}

func TestLastFrameSnapshotQuery(t *testing.T) {
	if got := lastFrameSnapshotQuery(0); got != "" {
		t.Fatalf("没有时长时不要用超长 t，OSS 会返回最后一个关键帧：%s", got)
	}
	got := lastFrameSnapshotQuery(5)
	if !strings.Contains(got, "t_4999") || strings.Contains(got, "m_fast") {
		t.Fatalf("5 秒片应贴着片尾精确截帧，不能用关键帧模式：%s", got)
	}
}

func TestCoerceVideoFrameInputsReplacesVideo(t *testing.T) {
	oldAsset, oldExtract := batchOwnedAsset, lastFrameExtractor
	batchOwnedAsset = func(userId, teamId, assetId int) (*model.Asset, error) {
		if assetId == 685 {
			return &model.Asset{Id: 685, Type: model.AssetTypeVideo}, nil
		}
		return &model.Asset{Id: assetId, Type: model.AssetTypeImage}, nil
	}
	lastFrameExtractor = func(userId int, video *model.Asset) (*model.Asset, error) {
		return &model.Asset{Id: 686, Type: model.AssetTypeImage}, nil
	}
	t.Cleanup(func() { batchOwnedAsset, lastFrameExtractor = oldAsset, oldExtract })
	got, err := coerceVideoFrameInputs(1, 0, `[{"asset_id":685,"role":"first_frame"}]`)
	if err != nil {
		t.Fatal(err)
	}
	if got != `[{"asset_id":686,"role":"first_frame"}]` {
		t.Fatalf("视频首帧应换成末帧图：%s", got)
	}
	same, err := coerceVideoFrameInputs(1, 0, `[{"asset_id":686,"role":"first_frame"}]`)
	if err != nil || same != `[{"asset_id":686,"role":"first_frame"}]` {
		t.Fatalf("已经是图片时不要改写：%s %v", same, err)
	}
}

func TestImageRolesUseFramesReplacesVideoFirstFrame(t *testing.T) {
	oldAsset, oldExtract := batchOwnedAsset, lastFrameExtractor
	batchOwnedAsset = func(userId, teamId, assetId int) (*model.Asset, error) {
		if assetId == 678 {
			return &model.Asset{Id: 678, Type: model.AssetTypeVideo, Url: "https://cdn.example.com/a.mp4"}, nil
		}
		return &model.Asset{Id: assetId, Type: model.AssetTypeImage}, nil
	}
	lastFrameExtractor = func(userId int, video *model.Asset) (*model.Asset, error) {
		if video.Id != 678 {
			t.Fatalf("应抽视频 678，得到 %d", video.Id)
		}
		return &model.Asset{Id: 900, Type: model.AssetTypeImage}, nil
	}
	t.Cleanup(func() {
		batchOwnedAsset, lastFrameExtractor = oldAsset, oldExtract
	})
	got, err := imageRolesUseFrames(1, 0, []BatchInput{
		{AssetId: 661, Role: "reference_video"},
		{AssetId: 678, Role: "first_frame"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].AssetId != 661 || got[0].Role != "reference_video" || got[1].AssetId != 900 || got[1].Role != "first_frame" {
		t.Fatalf("应把视频首帧换成末帧图：%+v", got)
	}
	kept, err := imageRolesUseFrames(1, 0, []BatchInput{{AssetId: 12, Role: "first_frame"}})
	if err != nil || len(kept) != 1 || kept[0].AssetId != 12 {
		t.Fatalf("图片首帧应原样留下：%v %+v", err, kept)
	}
}

func TestImageRolesUseFramesAcceptsMislabeledImage(t *testing.T) {
	oldAsset, oldExtract := batchOwnedAsset, lastFrameExtractor
	batchOwnedAsset = func(userId, teamId, assetId int) (*model.Asset, error) {
		switch assetId {
		case 693:
			return &model.Asset{Id: 693, Type: model.AssetTypeOther, Mime: "image/jpeg", Url: "https://cdn.example.com/lastframe-1.jpg"}, nil
		case 694:
			return &model.Asset{Id: 694, Type: model.AssetTypeOther, Url: "https://cdn.example.com/shot.mp4"}, nil
		default:
			return &model.Asset{Id: assetId, Type: model.AssetTypeImage}, nil
		}
	}
	lastFrameExtractor = func(userId int, video *model.Asset) (*model.Asset, error) {
		if video.Id != 694 {
			t.Fatalf("应抽视频 694，得到 %d", video.Id)
		}
		return &model.Asset{Id: 700, Type: model.AssetTypeImage}, nil
	}
	t.Cleanup(func() { batchOwnedAsset, lastFrameExtractor = oldAsset, oldExtract })
	kept, err := imageRolesUseFrames(1, 0, []BatchInput{{AssetId: 693, Role: "first_frame"}})
	if err != nil || len(kept) != 1 || kept[0].AssetId != 693 {
		t.Fatalf("类型写成 other 的末帧图应留下：%v %+v", err, kept)
	}
	got, err := imageRolesUseFrames(1, 0, []BatchInput{{AssetId: 694, Role: "first_frame"}})
	if err != nil || len(got) != 1 || got[0].AssetId != 700 {
		t.Fatalf("类型写成 other 的视频应抽成图片：%v %+v", err, got)
	}
}

func TestSettleLastFrameReplacesStoredVideo(t *testing.T) {
	oldAsset, oldExtract, oldRoles := batchOwnedAsset, lastFrameExtractor, videoRoleReader
	batchOwnedAsset = func(userId, teamId, assetId int) (*model.Asset, error) {
		if assetId == 693 {
			return &model.Asset{Id: 693, Type: model.AssetTypeVideo, Url: "https://cdn.example.com/shot.mp4"}, nil
		}
		return &model.Asset{Id: assetId, Type: model.AssetTypeImage}, nil
	}
	lastFrameExtractor = func(userId int, video *model.Asset) (*model.Asset, error) {
		return &model.Asset{Id: 700, Type: model.AssetTypeImage}, nil
	}
	videoRoleReader = func(string) (bool, bool, bool) { return true, true, true }
	t.Cleanup(func() {
		batchOwnedAsset, lastFrameExtractor, videoRoleReader = oldAsset, oldExtract, oldRoles
	})
	it := &model.GenerationBatchItem{
		Model:   "wan",
		Params:  `{"mode":"fl2v"}`,
		Inputs:  `[]`,
		Depends: `[{"node_id":"video-1","role":"first_frame","from":"last_frame","asset_id":693}]`,
	}
	fail, changed := settleLastFrameItem(8, it, func(string) (*model.Asset, bool) {
		return &model.Asset{Id: 693, Type: model.AssetTypeVideo}, true
	})
	if fail != "" || !changed || !strings.Contains(it.Depends, `"asset_id":700`) {
		t.Fatalf("记下的视频应换成末帧图 fail=%q changed=%v depends=%s", fail, changed, it.Depends)
	}
}

func TestSettledFrameAssetId(t *testing.T) {
	ready := &model.GenerationBatchItem{Depends: `[{"node_id":"video-1","role":"first_frame","from":"last_frame","asset_id":686}]`}
	if got := ready.SettledFrameAssetId(); got != 686 {
		t.Fatalf("抽好的末帧应交给下一镜，得到 %d", got)
	}
	waiting := &model.GenerationBatchItem{Depends: `[{"node_id":"video-1","role":"first_frame","from":"last_frame"}]`}
	if got := waiting.SettledFrameAssetId(); got != 0 {
		t.Fatalf("还没抽到时应是 0，得到 %d", got)
	}
}
