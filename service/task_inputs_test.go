package service

import (
	"strings"
	"testing"
	"time"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestQueueInputsRejectPartialAndLostDependencies(t *testing.T) {
	for _, raw := range []string{"", "null", "[]"} {
		if inputs, err := DecodeTaskInputs(raw); err != nil || len(inputs) != 0 {
			t.Fatalf("旧空值兼容失败: %q", raw)
		}
	}
	for _, raw := range []string{`[{"asset_id":2},{"asset_id":"x"}]`, `[{}]`, `[{"asset_id":0}]`, `{}`} {
		if _, err := DecodeTaskInputs(raw); err == nil {
			t.Fatalf("不能忽略错误素材: %s", raw)
		}
	}
	graph := map[string]composeGraphNode{}
	for _, depends := range []string{`[{"node_id":"deleted","role":"image"}]`, `[{"node_id":"v","role":1}]`} {
		it := &model.GenerationBatchItem{Inputs: `[{"asset_id":7}]`, Depends: depends}
		if inputs, ready, err := batchInputs(nil, it, nil, &graph); err == nil || ready || inputs != nil {
			t.Fatalf("依赖缺失不应提交: %+v", it)
		}
	}
}

func TestQueueInputsTaskRequiresActualSharedSubject(t *testing.T) {
	old := model.DB
	m := mockDB(t)
	t.Cleanup(func() { model.SwapDBForTest(old) })
	task := &model.GenerationTask{UserId: 8, TeamId: 3, Inputs: `[{"asset_id":7,"role":"character"}]`}
	for _, c := range []struct {
		refs string
		want bool
	}{
		{`[{"asset_id":70}]`, false},
		{`[{"asset_id":7,"url":"another"}]`, false},
		{`[{"asset_id":7,"url":"/upload/image"}]`, true},
		{"[]", false},
	} {
		m.ExpectQuery("SELECT .* FROM .team_member. WHERE user_id = ").WithArgs(8).
			WillReturnRows(sqlmock.NewRows([]string{"team_id"}).AddRow(3))
		m.ExpectQuery("SELECT .* FROM .asset. WHERE id = ").WithArgs(7).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "type", "url"}).AddRow(7, 19, 0, "image", "/upload/image"))
		m.ExpectQuery("SELECT .* FROM .subject. WHERE .*team_id = .*user_id = .*shared = 1.*deleted_at.*IS NULL").WithArgs(3, 19).
			WillReturnRows(sqlmock.NewRows([]string{"id", "refs"}).AddRow(12, c.refs))
		if _, err := ResolveTaskInputAsset(task, 7); (err == nil) != c.want {
			t.Fatalf("refs=%s err=%v", c.refs, err)
		}
	}
	m.ExpectQuery("SELECT .* FROM .team_member. WHERE user_id = ").WithArgs(8).
		WillReturnRows(sqlmock.NewRows([]string{"team_id"}).AddRow(4))
	if _, err := ResolveTaskInputAsset(task, 7); err == nil {
		t.Fatal("离开原团队后不应继续使用其素材")
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestQueueInputsRetryRejectsTrashedAndOtherSpace(t *testing.T) {
	old := model.DB
	m := mockDB(t)
	t.Cleanup(func() { model.SwapDBForTest(old) })
	task := &model.GenerationTask{UserId: 8, Inputs: `[{"asset_id":7}]`}
	for _, c := range []struct {
		owner, team int
		source      string
		trashed     any
		ok          bool
	}{
		{8, 0, "upload", nil, true}, {8, 3, "upload", nil, false}, {8, 0, "upload", time.Now(), false}, {19, 0, "media", time.Now(), false},
	} {
		m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN ").WithArgs(7).
			WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "url", "source", "deleted_at"}).AddRow(7, c.owner, c.team, "/upload/image", c.source, c.trashed))
		if err := prepareTaskInputs(task); (err == nil) != c.ok {
			t.Fatalf("owner=%d team=%d err=%v", c.owner, c.team, err)
		}
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestQueueInputsRemovedSourcesRespectOwnership(t *testing.T) {
	old := model.DB
	m := mockDB(t)
	t.Cleanup(func() { model.SwapDBForTest(old) })
	task := &model.GenerationTask{UserId: 8, Inputs: `[{"asset_id":7,"role":"reference"}]`}
	const removedAt = int64(1712345678)
	for _, c := range []struct {
		source      string
		owner, team int
		allowed     bool
	}{
		{"upload", 8, 0, true},
		{"generated", 8, 0, true},
		{"upload", 19, 0, false},
		{"generated", 8, 3, false},
	} {
		row := func() *sqlmock.Rows {
			return sqlmock.NewRows([]string{"id", "user_id", "team_id", "type", "url", "source", "source_removed_at", "library_category", "deleted_at"}).
				AddRow(7, c.owner, c.team, "image", "/upload/image", c.source, removedAt, "", nil)
		}
		// 入队和实际提交均按 ID 取原资产，不应追加来源列表的可见性条件。
		m.ExpectQuery(`SELECT .* FROM .asset. WHERE id IN \(\?\)$`).WithArgs(7).WillReturnRows(row())
		if err := prepareTaskInputs(task); (err == nil) != c.allowed {
			t.Fatalf("prepareTaskInputs(%+v): %v", c, err)
		}
		m.ExpectQuery(`SELECT .* FROM .asset. WHERE id = \? ORDER BY`).WithArgs(7).WillReturnRows(row())
		asset, err := ResolveTaskInputAsset(task, 7)
		if !c.allowed {
			if err == nil || asset != nil {
				t.Fatalf("越权读取已移除的素材: %+v", c)
			}
			continue
		}
		if err != nil || asset == nil || asset.Id != 7 || asset.Url != "/upload/image" || asset.SourceRemovedAt != removedAt {
			t.Fatalf("ResolveTaskInputAsset(%+v): asset=%+v err=%v", c, asset, err)
		}
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestQueueInputsComposePreservesLegacyURLAndChecksMusic(t *testing.T) {
	old := model.DB
	m := mockDB(t)
	t.Cleanup(func() { model.SwapDBForTest(old) })
	j := &model.ComposeJob{UserId: 8, Clips: `[{"url":"/upload/video"}]`, BgmAssetId: 7}
	clips, bgm, err := queuedComposeInputs(j)
	if err != nil || len(clips) != 1 || clips[0].Url != "/upload/video" || bgm != "" {
		t.Fatalf("静音配乐应允许兼容原 URL: %v", err)
	}
	j.BgmVolume = 0.2
	m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN .*deleted_at.*IS NULL").WithArgs(7).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id", "url", "type"}).AddRow(7, 8, 9, "/upload/music", "audio"))
	if _, _, err := queuedComposeInputs(j); err == nil || !strings.Contains(err.Error(), "背景音乐") {
		t.Fatalf("配乐不可用时需明确报错: %v", err)
	}
	j.BgmAssetId = 0
	j.Clips = `[{"asset_id":7,"url":"/upload/old"}]`
	m.ExpectQuery("SELECT .* FROM .asset. WHERE id IN .*deleted_at.*IS NULL").WithArgs(7).
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if _, _, err := queuedComposeInputs(j); err == nil {
		t.Fatal("旧快照 URL 不得绕过已撤销的资产权限")
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	voice := []model.ComposeClip{{VoiceAssetId: 9}}
	if err := applyVoiceChoice(voice, true, ""); err == nil {
		t.Fatal("明确选择的配音不可静默丢失")
	}
	if err := applyVoiceChoice(voice, false, ""); err != nil || voice[0].VoiceAssetId != 0 {
		t.Fatal("应允许关闭失效的配音")
	}
}
