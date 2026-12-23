package model

import (
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

func trackingDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	conn, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := m.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		conn.Close()
	})
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: conn, SkipInitializeWithVersion: true}), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err = RegisterStorageTracking(db); err != nil {
		t.Fatal(err)
	}
	if !StorageTrackingEnabled(db) {
		t.Fatal("missing writer")
	}
	return db, m
}

func TestTrackedProjectionMatchesSchema(t *testing.T) {
	db, _ := trackingDB(t)
	models := []any{&User{}, &Asset{}, &Skill{}, &SkillVersion{}, &Work{}, &WorkVersion{}, &Canvas{}, &CanvasVersion{}, &CanvasWorkflow{}, &Project{}, &Subject{}, &SubjectVersion{}, &GenerationTask{}, &GenerationBatchItem{}, &ComposeJob{}, &MediaJob{}, &Style{}, &Banner{}, &Campaign{}, &Prompt{}, &CanvasTimeline{}}
	for _, m := range models {
		stmt := gorm.Statement{DB: db}
		if err := stmt.Parse(m); err != nil {
			t.Fatal(err)
		}
		fields, ok := storageFields[stmt.Schema.Table]
		if !ok {
			t.Errorf("no binding rules for %T", m)
		}
		for _, key := range strings.Fields(fields) {
			if stmt.Schema.FieldsByDBName[key] == nil {
				t.Errorf("%s.%s missing", stmt.Schema.Table, key)
			}
		}
	}
}

func TestPublishedSourceBlocksCanvasTrash(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .canvas. .*project_id = .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	m.ExpectQuery("SELECT .* FROM .work. .*canvas_id IN .*source_canvas_id IN .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(3))
	m.ExpectRollback()
	if err := db.Where("project_id = ?", 4).Delete(&Canvas{}).Error; !errors.Is(err, ErrPublishedCanvas) {
		t.Fatal(err)
	}
}

func TestRepeatedOutputAndLateCompletionRejected(t *testing.T) {
	db, m := trackingDB(t)
	old := DB
	DB = db
	t.Cleanup(func() { DB = old })
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .media_job. .*task_id = .*status = .*FOR UPDATE").WithArgs(5, 6, 7, MediaStatusRunning).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(6))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE output_key = ").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(8))
	m.ExpectRollback()
	slot := OutputSlot{MediaId: 6, TaskId: 7, Name: "0"}
	if err := slot.Insert(&Asset{UserId: 5}); !errors.Is(err, ErrJobClosed) {
		t.Fatal(err)
	}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .compose_job. WHERE .*status = .*FOR UPDATE").WithArgs(5, 6, ComposeStatusRunning).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectRollback()
	if err := CompleteComposeOutput(6, &Asset{UserId: 5}, map[string]any{}); !errors.Is(err, ErrJobClosed) {
		t.Fatal(err)
	}
}

func TestSkillExampleAssetBindings(t *testing.T) {
	for _, table := range []string{"skill", "skill_version"} {
		p := storageProjection{Graph: `{"id":999}`, ExampleAssets: `[{"id":7,"url":"/upload/a.png"},{"asset_id":8,"url":"/upload/b.png"},{"url":"/upload/c.png"}]`}
		refs, partial := p.bindings(table)
		if partial || len(refs) != 3 || refs["example.0"].AssetId != 7 || !refs["example.0"].RequiresAsset ||
			refs["example.1"].AssetId != 8 || refs["example.2"].RequiresAsset || refs["example.2"].URLHash != digest("/upload/c.png") {
			t.Fatalf("%s: %+v", table, refs)
		}
		fp := coverageFingerprint(table, &p, false)
		p.ExampleAssets = "[]"
		if next, partial := p.bindings(table); partial || len(next) != 0 || coverageFingerprint(table, &p, false) == fp {
			t.Fatalf("%s: 清空示例图应释放对应绑定并改变覆盖标记", table)
		}
		p.ExampleAssets = "["
		if _, partial := p.bindings(table); !partial || coverageFingerprint(table, &p, partial) != "" {
			t.Fatalf("%s: 解析失败不能覆盖原绑定", table)
		}
	}
}

func TestMultipleOutputBindingsOutliveJob(t *testing.T) {
	p := storageProjection{Status: "2", Outputs: `[{"asset_id":2},{"asset_id":3}]`, SourceAssetId: 4}
	refs, partial := p.bindings("media_job")
	if partial || len(refs) != 2 || refs["output.asset.3"].AssetId != 3 || refs["output.asset.3"].RequiresAsset {
		t.Fatalf("%+v", refs)
	}
}

func TestStorageTransferNeedsConfirmation(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectExec("INSERT INTO .storage_file. ").WillReturnResult(sqlmock.NewResult(41, 1))
	m.ExpectCommit()
	f, err := BeginStorageFile(db, "local", "/tmp/media", "", "k")
	if err != nil || f.Id != 41 || f.State != FileUploading {
		t.Fatal(err)
	}
	m.ExpectBegin()
	m.ExpectExec("UPDATE .storage_file. SET .* WHERE id = .* AND state = ").WithArgs("", 0, FileUnverified, sqlmock.AnyArg(), 41, FileUploading).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	if err = FinishStorageFile(db, 41, "", "", 0, false); err != nil {
		t.Fatal(err)
	}
	m.ExpectBegin()
	m.ExpectExec("UPDATE .storage_file. SET .* WHERE id = .* AND state = ").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectCommit()
	if err = FinishStorageFile(db, 41, "a", "hash", 2, true); err == nil {
		t.Fatal("stale completion accepted")
	}
}

func TestCanvasMovementPreservesRefs(t *testing.T) {
	db, m := trackingDB(t)
	p := storageProjection{Id: 6, Graph: `{"nodes":[{"position":{"x":42},"data":{"assetId":1000001}}]}`}
	refs, partial := p.bindings("canvas")
	if !refs["asset.1000001"].RequiresAsset {
		t.Fatal("lost numeric id")
	}
	m.ExpectQuery("SELECT .* FROM .storage_file_ref.").WillReturnRows(sqlmock.NewRows([]string{"slot", "asset_id", "file_id", "requires_asset", "active"}).AddRow("asset.1000001", 1000001, 5, true, true))
	if err := p.syncRefs(db, "canvas", refs, partial, false); err != nil {
		t.Fatal(err)
	}
}

func TestAssetRecordAndBindingCommitTogether(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectExec("INSERT INTO .asset. ").WillReturnResult(sqlmock.NewResult(83, 1))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN").WillReturnRows(sqlmock.NewRows([]string{"id", "url"}).AddRow(83, "/upload/a"))
	m.ExpectQuery("SELECT .* FROM .storage_file_ref.").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectQuery("SELECT .* FROM .storage_file. WHERE url_hash IN").WithArgs(digest("/upload/a"), FileReady).WillReturnRows(sqlmock.NewRows([]string{"id", "url_hash"}).AddRow(100, digest("/upload/a")))
	m.ExpectExec("INSERT INTO .storage_file_ref. ").WillReturnResult(sqlmock.NewResult(1, 1))
	m.ExpectExec("UPDATE .asset. SET").WithArgs(0, 100, 83).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec("INSERT INTO .storage_change. ").WillReturnResult(sqlmock.NewResult(1, 1))
	m.ExpectCommit()
	a := Asset{UserId: 1, Url: "/upload/a"}
	if err := a.InsertTx(db); err != nil {
		t.Fatal(err)
	}
}

func TestBindingWriteFailureRollsBackOwner(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .canvas. .*version = .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	m.ExpectExec("UPDATE .canvas. SET").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectQuery("SELECT .* FROM .canvas. WHERE id IN").WillReturnRows(sqlmock.NewRows([]string{"id", "graph"}).AddRow(7, `{"nodes":[{"data":{"assetId":6}}]}`))
	m.ExpectQuery("SELECT .* FROM .storage_file_ref.").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id", "file_id"}).AddRow(6, 23))
	expected := errors.New("simulated binding failure")
	m.ExpectExec("INSERT INTO .storage_file_ref. ").WillReturnError(expected)
	m.ExpectRollback()
	err := db.Model(&Canvas{}).Where("id = ? AND version = ?", 7, 3).Updates(map[string]any{"graph": "{}", "version": 4}).Error
	if !errors.Is(err, expected) {
		t.Fatal(err)
	}
}

func TestCommittedCanvasVersionDoesNotRewriteUnchangedMedia(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .canvas. .*version = .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	m.ExpectExec("UPDATE .canvas. SET").WillReturnResult(sqlmock.NewResult(0, 1))
	graph := `{"nodes":[{"position":{"x":23},"data":{"assetId":6}}]}`
	m.ExpectQuery("SELECT .* FROM .canvas. WHERE id IN").WillReturnRows(sqlmock.NewRows([]string{"id", "graph", "version"}).AddRow(7, graph, 4))
	m.ExpectQuery("SELECT .* FROM .storage_file_ref.").WillReturnRows(sqlmock.NewRows([]string{"id", "slot", "file_id", "asset_id", "requires_asset", "active"}).AddRow(81, "asset.6", 21, 6, true, true))
	m.ExpectExec("INSERT INTO .storage_coverage. .*ON DUPLICATE KEY UPDATE").WillReturnResult(sqlmock.NewResult(1, 1))
	m.ExpectExec("INSERT INTO .storage_change. ").WithArgs("canvas", 7, 4, nil, "update", sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(1, 1))
	m.ExpectCommit()
	if err := db.Model(&Canvas{}).Where("id = ? AND version = ?", 7, 3).Updates(map[string]any{"graph": graph, "version": 4}).Error; err != nil {
		t.Fatal(err)
	}
}

func TestTrackedAssetTrashPreservesFileAndRevokesGrant(t *testing.T) {
	db, m := trackingDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .asset. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(5))
	m.ExpectExec("UPDATE .asset. SET .deleted_at.").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN").WillReturnRows(sqlmock.NewRows([]string{"id", "source", "url", "file_id", "deleted_at"}).AddRow(5, "import", "a", 45, db.NowFunc()))
	m.ExpectQuery("SELECT .* FROM .storage_file_ref.").WillReturnRows(sqlmock.NewRows([]string{"id", "slot", "file_id", "url_hash", "active"}).AddRow(4, "original", 45, digest("a"), true))
	m.ExpectExec("INSERT INTO .asset_grant. ").WillReturnResult(sqlmock.NewResult(1, 1))
	m.ExpectExec("INSERT INTO .storage_change. ").WillReturnResult(sqlmock.NewResult(1, 1))
	m.ExpectCommit()
	if err := db.Where("id = ?", 5).Delete(&Asset{}).Error; err != nil {
		t.Fatal(err)
	}
}

func TestStorageBindingsIncludeNestedAndLockedInputs(t *testing.T) {
	p := storageProjection{Graph: `{"nodes":[{"data":{"assetId":21,"ref_items":[{"asset_id":21}],"clipAssetIds":[22,"23"],"url":"/upload/old"}}]}`, Data: `{"bgm_asset_id":24}`, Looks: `[{"voiceAssetId":25}]`}
	b, partial := p.bindings("canvas")
	if partial || len(b) != 6 || !b["asset.23"].RequiresAsset || !b["asset.24"].RequiresAsset || !b["asset.25"].RequiresAsset {
		t.Fatalf("%+v", b)
	}
	p.Graph = "bad"
	if _, partial := p.bindings("canvas"); !partial {
		t.Error("bad legacy data silently discarded")
	}
	p = storageProjection{Inputs: `[{"asset_id":22}]`, Status: TaskStatusSucceeded}
	if b, _ := p.bindings("generation_task"); len(b) != 0 {
		t.Error("finished task retains input")
	}
}
