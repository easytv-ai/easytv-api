package model

import (
	"database/sql/driver"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

type legacyDoc string

var legacyProtectionTables = []string{"work", "skill", "skill_version", "subject", "subject_version", "canvas", "canvas_version", "canvas_workflow", "canvas_timeline", "generation_task", "generation_batch_item", "compose_job", "media_job"}

func TestAssetProtectionPreviewReadOnlyAndRechecked(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	SwapDBForTest(db)
	t.Cleanup(func() { SwapDBForTest(old) })
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*user_id = .*team_id = .*id IN .*ORDER BY id$").
		WithArgs(1, 3, 8, 7, 9).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7).AddRow(8))
	m.ExpectQuery("SELECT DISTINCT .* FROM .storage_file_ref. WHERE .*asset_id IN .*ORDER BY asset_id$").
		WithArgs(7, 8, true, true).WillReturnRows(sqlmock.NewRows([]string{"asset_id"}).AddRow(8))
	for _, table := range legacyProtectionTables {
		m.ExpectQuery("SELECT .* FROM ." + table + ". WHERE .*LIMIT ").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	m.ExpectCommit()
	result, err := PreviewUserAssets(1, 3, []int{8, 7, 9})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Protected) != 1 || result.Protected[0] != 8 || len(result.Trashed) != 1 || result.Trashed[0] != 7 || len(result.Missing) != 1 || result.Missing[0] != 9 {
		t.Fatalf("预览结果错误: %+v", result)
	}
	// 预览后、确认前，其他事务新增了对素材 7 的引用。
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*FOR UPDATE").WithArgs(1, 3, 7).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	m.ExpectQuery("SELECT DISTINCT .* FROM .storage_file_ref. WHERE ").WithArgs(7, true, true).
		WillReturnRows(sqlmock.NewRows([]string{"asset_id"}).AddRow(7))
	m.ExpectCommit()
	if err := DeleteUserAsset(1, 3, 7); !errors.Is(err, ErrAssetProtected) {
		t.Fatalf("删除应重新核验: %v", err)
	}
}

func TestAssetProtectionCoverageRequiresExactDocument(t *testing.T) {
	db, m := trackingDB(t)
	p := &storageProjection{Id: 12, Graph: `{"asset_id":17}`}
	want := digest("v1:" + digest(p.Graph))
	for _, partial := range []bool{false, true} {
		fp := want
		if partial {
			fp = ""
		}
		m.ExpectBegin()
		m.ExpectExec("INSERT INTO .storage_coverage. .*ON DUPLICATE KEY UPDATE").
			WithArgs("canvas", 12, fp).WillReturnResult(sqlmock.NewResult(1, 1))
		m.ExpectCommit()
		if err := syncStorageCoverage(db, "canvas", p, partial); err != nil {
			t.Fatal(err)
		}
	}
	p.Graph = `{"asset_id":18}`
	if coverageFingerprint("canvas", p, false) == want {
		t.Fatal("旧程序修改文档后不得复用覆盖标志")
	}
	p.Status = BatchItemSucceeded
	if coverageFingerprint("generation_batch_item", p, false) != "" {
		t.Fatal("未收集输入的任务不能跳过历史核验")
	}
}

func TestAssetProtectionScanLimitFailsClosed(t *testing.T) {
	db, m := trackingDB(t)
	rows := sqlmock.NewRows([]string{"asset_id"})
	for i := 0; i <= legacyRowLimit; i++ {
		rows.AddRow(7)
	}
	m.ExpectQuery("SELECT .* FROM .work. WHERE .*LIMIT 513").WithArgs(7, 8).WillReturnRows(rows)
	protected := map[int]bool{7: false, 8: false}
	if err := legacyAssetProtection(db, []int{7, 8}, protected); !errors.Is(err, ErrAssetCheckIncomplete) || errors.Is(err, ErrAssetProtected) {
		t.Fatalf("检查超限不能放行剩余素材: %v", err)
	}
}

func (d legacyDoc) Match(v driver.Value) bool {
	pattern, ok := v.(string)
	match, err := regexp.MatchString(pattern, string(d))
	return ok && err == nil && match
}

func TestAssetProtectionLegacyAcrossSpacesAndVersions(t *testing.T) {
	db, m := trackingDB(t)
	// 只按候选 ID 过滤，不能按当前作者、当前团队或前 20 条提示过滤。
	m.ExpectQuery("SELECT .* FROM .work. WHERE deleted_at IS NULL AND .*asset_id IN ").
		WillReturnRows(sqlmock.NewRows([]string{"asset_id"}))
	examples := `[{"id":13,"url":"/upload/a.png","name":"14"}]`
	history := `[{"asset_id":14,"url":"/upload/b.png"}]`
	m.ExpectQuery("SELECT .* FROM .skill. WHERE deleted_at IS NULL AND .*graph REGEXP .*example_assets REGEXP ").
		WithArgs(sqlmock.AnyArg(), legacyDoc(examples), "skill").
		WillReturnRows(sqlmock.NewRows([]string{"graph", "example_assets"}).AddRow("", examples))
	m.ExpectQuery("SELECT .* FROM .skill_version. WHERE .*example_assets REGEXP ").
		WithArgs(sqlmock.AnyArg(), legacyDoc(history), "skill_version").
		WillReturnRows(sqlmock.NewRows([]string{"graph", "example_assets"}).AddRow("", history))
	m.ExpectQuery("SELECT .* FROM .subject. WHERE deleted_at IS NULL AND .*cover_asset_id IN ").
		WillReturnRows(sqlmock.NewRows([]string{"cover_asset_id", "voice_asset_id", "refs", "looks"}))
	looks := `[{"refs":[{"asset_id": "007"}]}]`
	m.ExpectQuery("SELECT .* FROM .subject_version. WHERE .cover_asset_id IN ").
		WillReturnRows(sqlmock.NewRows([]string{"cover_asset_id", "voice_asset_id", "refs", "looks"}).AddRow(0, 8, "", looks))
	m.ExpectQuery("SELECT .* FROM .canvas. WHERE .*graph REGEXP .*NOT EXISTS .*storage_coverage.*LIMIT ").WithArgs(legacyDoc(looks), "canvas").
		WillReturnRows(sqlmock.NewRows([]string{"graph"}))
	graph := `{"nodes":[{"data":{"assetIds": [9, "10"],"height": 11}}]}`
	m.ExpectQuery("SELECT .* FROM .canvas_version. WHERE .*graph REGEXP .*NOT EXISTS .*storage_coverage.*LIMIT ").WithArgs(legacyDoc(graph), "canvas_version").
		WillReturnRows(sqlmock.NewRows([]string{"graph"}).AddRow(graph))
	m.ExpectQuery("SELECT .* FROM .canvas_workflow. WHERE deleted_at IS NULL AND .*graph REGEXP ").
		WillReturnRows(sqlmock.NewRows([]string{"graph"}))
	timeline := `{"bgmAssetId" : 1000001}`
	m.ExpectQuery("SELECT .* FROM .canvas_timeline. WHERE .*data REGEXP ").WithArgs(legacyDoc(timeline), "canvas_timeline").
		WillReturnRows(sqlmock.NewRows([]string{"data"}).AddRow(timeline))
	task := `[{"asset_id":12}]`
	m.ExpectQuery("SELECT .* FROM .generation_task. WHERE status IN .*inputs REGEXP ").WithArgs(legacyDoc(task), sqlmock.AnyArg(), "generation_task").
		WillReturnRows(sqlmock.NewRows([]string{"inputs", "params"}).AddRow(task, "{}"))
	protected := map[int]bool{7: false, 8: false, 9: false, 10: false, 1000001: false, 12: false, 13: false, 14: false}
	if err := legacyAssetProtection(db, []int{7, 8, 9, 10, 1000001, 12, 13, 14}, protected); err != nil {
		t.Fatal(err)
	}
	for id, blocked := range protected {
		if !blocked {
			t.Errorf("未保护仍在使用的素材 %d", id)
		}
	}
}

func TestAssetProtectionRollsBackOnUnknownReference(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	SwapDBForTest(db)
	t.Cleanup(func() { SwapDBForTest(old) })
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. WHERE .*user_id = .*team_id = .*id IN .*FOR UPDATE").
		WithArgs(1, 3, 7).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	m.ExpectQuery("SELECT DISTINCT .* FROM .storage_file_ref. WHERE .*asset_id IN ").
		WillReturnRows(sqlmock.NewRows([]string{"asset_id"}))
	m.ExpectQuery("SELECT .* FROM .work. WHERE ").
		WillReturnRows(sqlmock.NewRows([]string{"asset_id"}))
	m.ExpectQuery("SELECT .* FROM .skill. WHERE ").
		WillReturnRows(sqlmock.NewRows([]string{"graph", "example_assets"}).AddRow(`{"asset_id":7,`, ""))
	m.ExpectRollback()
	if err := DeleteUserAsset(1, 3, 7); !errors.Is(err, ErrAssetCheckIncomplete) || errors.Is(err, ErrAssetProtected) {
		t.Fatal("引用无法解析时不可继续删除")
	}
}

func TestAssetProtectionOnlyMatchingArraysConsumeBudget(t *testing.T) {
	re := regexp.MustCompile(legacyIDPattern([]string{"34"}))
	for _, doc := range []string{
		`{"asset_ids":[1,2,3],"refAssetID":134}`,
		`{"assetIds": [],"count":34}`,
		`{"asset_ids":[734,340,1234]}`,
		`{"asset_ids":"12, 345"}`,
	} {
		if re.MatchString(doc) {
			t.Fatalf("unrelated document: %s", doc)
		}
	}
	for _, doc := range []string{
		`{"asset_ids":["12", " 034 ", 56]}`,
		`{"assetIds": [34, 45]}`,
		`{"asset_ids":"12, 034,56"}`,
		`{"asset_id":" 34 "}`,
		`{"clipAssetId":34}`,
	} {
		if !re.MatchString(doc) {
			t.Fatalf("missed reference: %s", doc)
		}
	}
	sql := legacyDocCondition("canvas", []string{"graph"}, []string{"34"}, true)
	if !strings.HasPrefix(sql, "IF(LOCATE('34', graph) > 0, ") || !strings.Contains(sql, "storage_coverage") {
		t.Fatal(sql)
	}
}

func TestAssetProtectionMontageLegacyAndTracked(t *testing.T) {
	for _, doc := range []string{`{"asset_ids":"12, 34"}`, `{"asset_ids":[12," 34 "]}`} {
		p := storageProjection{Status: "0", SourceAssetId: 12, Params: doc}
		b, partial := p.bindings("media_job")
		if partial || !b["asset.34"].RequiresAsset {
			t.Fatalf("missing tracked secondary montage input: %+v", b)
		}
		if coverageFingerprint("media_job", &p, false) == digest("v1:"+digest(doc)) {
			t.Fatal("must recheck pre-fix media coverage")
		}
		db, m := trackingDB(t)
		m.ExpectQuery("SELECT params").WithArgs(legacyDoc(doc)).
			WillReturnRows(sqlmock.NewRows([]string{"params"}).AddRow(doc))
		rows, err := db.Raw("SELECT params FROM media_job WHERE params REGEXP ?", legacyIDPattern([]string{"34"})).Rows()
		if err != nil {
			t.Fatal(err)
		}
		protected := map[int]bool{34: false}
		err = scanLegacyAssetRefs(rows, 0, []string{"graph"}, protected, &legacyScanBudget{rows: 1, bytes: len(doc)})
		rows.Close()
		if err != nil || !protected[34] {
			t.Fatalf("missing legacy secondary montage input: %v", err)
		}
	}
}

func TestAssetProtectionAdminCannotBypassBinding(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	SwapDBForTest(db)
	t.Cleanup(func() { SwapDBForTest(old) })
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN .*FOR UPDATE").
		WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	m.ExpectQuery("SELECT DISTINCT .* FROM .storage_file_ref. WHERE .*asset_id IN ").
		WillReturnRows(sqlmock.NewRows([]string{"asset_id"}).AddRow(7))
	m.ExpectCommit()
	if err := AdminTrashAsset(7); !errors.Is(err, ErrAssetProtected) {
		t.Fatalf("管理端不应绕过绑定保护: %v", err)
	}
}
