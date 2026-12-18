package tests

import (
	"regexp"
	"strings"
	"testing"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
)

func authAssetTeam(mock sqlmock.Sqlmock) {
	expectAuthUser(mock)
	mock.ExpectQuery("SELECT .* FROM `team_member`").WillReturnRows(
		sqlmock.NewRows([]string{"id", "team_id", "user_id", "role"}).AddRow(1, 3, 1, model.TeamRoleMember))
}

func checkAssetResult(t *testing.T, mock sqlmock.Sqlmock, resp map[string]any, want bool) {
	t.Helper()
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if resp["success"] != want {
		t.Fatalf("success 应为 %t，收到 %v", want, resp)
	}
}

func TestAssetLibraryDefaultAndHistory(t *testing.T) {
	for _, tc := range []struct {
		query string
		where string
	}{
		{"", "library_category <> '' AND COALESCE.*purpose.*<> 'auxiliary'"},
		{"?source=library", "library_category <> '' AND COALESCE.*purpose.*<> 'auxiliary'"},
		{"?category=scene", "library_category <> ''.*library_category = "},
		{"?source=generated", "source IN "},
	} {
		t.Run("list"+tc.query, func(t *testing.T) {
			mock := initMockDB(t)
			expectAuthUser(mock)
			where := "FROM `asset` WHERE .*user_id = .*team_id = 0.*" + tc.where
			count := mock.ExpectQuery("SELECT count.*" + where)
			if tc.query == "?source=generated" {
				count.WithArgs(1, "generated", "compose")
			}
			count.WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
			mock.ExpectQuery("SELECT .*" + where).WillReturnRows(sqlmock.NewRows([]string{"id"}))
			_, resp := do(t, initTestRouter(), "GET", "/user/asset"+tc.query, "", authHeaders())
			checkAssetResult(t, mock, resp, true)
		})
	}
}

func TestAssetLibrarySearchScope(t *testing.T) {
	mock := initMockDB(t)
	authAssetTeam(mock)
	// 项目按团队，提示词仅限当前空间的本人任务。明确传 0 时只取未归属素材。
	where := "FROM `asset` WHERE team_id = .*project_id = .*id IN .*FROM `asset_favorite` WHERE user_id = .*source <> .*name LIKE .*FROM `project` WHERE team_id = .*name LIKE .*FROM `generation_task` WHERE user_id = .*team_id = .*prompt LIKE "
	mock.ExpectQuery("SELECT count.*"+where).
		WithArgs(3, 0, 1, "media", "%story%", 3, "%story%", 1, 3, "%story%").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT .*" + where + " .*ORDER BY size desc, id desc").
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id"}).AddRow(9, 2, 3))
	_, resp := do(t, initTestRouter(), "GET", "/user/asset?keyword=story&project_id=0&favorite=1&sort=largest", "", teamHeaders("3"))
	checkAssetResult(t, mock, resp, true)
	items := resp["data"].(map[string]any)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["favorited"] != true {
		t.Fatalf("本人收藏状态错误: %v", items)
	}
}

func TestAssetLibraryFavoriteFlags(t *testing.T) {
	mock := initMockDB(t)
	expectAuthUser(mock)
	mock.ExpectQuery("SELECT count.*FROM `asset` WHERE .*user_id = .*team_id = 0.*source IN").
		WithArgs(1, "upload", "import").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	mock.ExpectQuery("SELECT .*FROM `asset` .*ORDER BY created_at asc, id asc").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7).AddRow(8))
	mock.ExpectQuery("SELECT .* FROM `asset_favorite` WHERE user_id = .*asset_id IN").
		WithArgs(1, 7, 8).WillReturnRows(sqlmock.NewRows([]string{"asset_id"}).AddRow(8))
	_, resp := do(t, initTestRouter(), "GET", "/user/asset?source=upload&sort=oldest", "", authHeaders())
	checkAssetResult(t, mock, resp, true)
	items := resp["data"].(map[string]any)["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["favorited"] != false || items[1].(map[string]any)["favorited"] != true {
		t.Fatalf("应只标记 id=8 的素材: %v", items)
	}
}

func TestAssetLibraryToggleFavorite(t *testing.T) {
	for _, action := range []string{"add", "remove", "outside"} {
		t.Run(action, func(t *testing.T) {
			mock := initMockDB(t)
			authAssetTeam(mock)
			mock.ExpectBegin()
			rows := sqlmock.NewRows([]string{"id"})
			if action != "outside" {
				rows.AddRow(7)
			}
			mock.ExpectQuery("SELECT .* FROM `asset` WHERE team_id = .*id = .*source <> .*FOR UPDATE").
				WithArgs(3, 7, "media").WillReturnRows(rows)
			if action == "outside" {
				mock.ExpectRollback()
			} else {
				var removed int64
				if action == "remove" {
					removed = 1
				}
				mock.ExpectExec("DELETE FROM `asset_favorite` WHERE user_id = .*asset_id = ").
					WithArgs(1, 7).WillReturnResult(sqlmock.NewResult(0, removed))
				if action == "add" {
					mock.ExpectExec("INSERT INTO `asset_favorite`").
						WithArgs(1, 7, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
				}
				mock.ExpectCommit()
			}
			_, resp := do(t, initTestRouter(), "POST", "/user/asset/7/favorite", "", teamHeaders("3"))
			checkAssetResult(t, mock, resp, action != "outside")
			if action != "outside" && resp["data"].(map[string]any)["favorited"] != (action == "add") {
				t.Fatalf("收藏切换状态错误: %v", resp)
			}
		})
	}
}

func TestAssetLibraryRename(t *testing.T) {
	mock := initMockDB(t)
	r := initTestRouter()
	for _, name := range []string{"  ", "a\\nb", strings.Repeat("图", 201)} {
		expectAuthUser(mock)
		_, resp := do(t, r, "PUT", "/user/asset/7", `{"name":"`+name+`"}`, authHeaders())
		checkAssetResult(t, mock, resp, false)
	}
	authAssetTeam(mock)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `asset` SET `name`=.* WHERE .*user_id = .*team_id = .*id = .*deleted_at.*IS NULL").
		WithArgs("夜景", 1, 3, 7).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	_, resp := do(t, r, "PUT", "/user/asset/7", `{"name":" 夜景 ","url":"ignored"}`, teamHeaders("3"))
	checkAssetResult(t, mock, resp, true)
	if resp["data"].(map[string]any)["name"] != "夜景" {
		t.Fatalf("名称错误: %v", resp)
	}
}

func TestAssetLibraryTrashScope(t *testing.T) {
	r := initTestRouter()
	mock := initMockDB(t)
	authAssetTeam(mock)
	expectScopedQuery(mock, "user_id = ? AND team_id = ?")
	_, resp := do(t, r, "GET", "/user/asset/trash", "", teamHeaders("3"))
	checkAssetResult(t, mock, resp, true)
	for _, action := range []struct{ method, suffix string }{
		{"GET", "/refs"}, {"DELETE", "?force=1"}, {"DELETE", "/purge"},
	} {
		authAssetTeam(mock)
		mock.ExpectQuery("SELECT .* FROM `asset` WHERE .*user_id = .*team_id = .*id`? = ").
			WillReturnRows(sqlmock.NewRows([]string{"id"}))
		_, resp = do(t, r, action.method, "/user/asset/8"+action.suffix, "", teamHeaders("3"))
		checkAssetResult(t, mock, resp, false)
	}
	authAssetTeam(mock)
	// 无权恢复时，按用户与团队限定的预查询即返回空，不能进入额度检查和恢复事务。
	mock.ExpectQuery(regexp.QuoteMeta("FROM `asset` WHERE (id=? AND deleted_at IS NOT NULL) AND (user_id=? AND team_id=?)")).
		WithArgs(8, 1, 3).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id"}))
	_, resp = do(t, r, "POST", "/user/asset/8/restore", "", teamHeaders("3"))
	checkAssetResult(t, mock, resp, false)

	authAssetTeam(mock)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT .* FROM `asset` WHERE .*user_id = .*team_id = .*id IN .*FOR UPDATE").
		WithArgs(1, 3, 7, 8).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
	for _, table := range []string{"work", "skill", "subject", "subject_version", "canvas", "canvas_version", "canvas_workflow", "canvas_timeline", "generation_task", "generation_batch_item", "compose_job", "media_job"} {
		mock.ExpectQuery("SELECT .* FROM `" + table + "` WHERE ").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	}
	mock.ExpectExec("UPDATE `asset` SET `deleted_at`=.* WHERE .*user_id = .*team_id = .*id IN ").
		WithArgs(sqlmock.AnyArg(), 1, 3, 7).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	_, resp = do(t, r, "POST", "/user/asset/delete", `{"ids":[7,8],"force":true}`, teamHeaders("3"))
	checkAssetResult(t, mock, resp, true)
	if missing := resp["data"].(map[string]any)["missing"].([]any); len(missing) != 1 || missing[0] != float64(8) {
		t.Fatalf("批量删除应跳过不可管理素材: %v", resp)
	}
}

func TestAssetLibraryForceCannotBypassProtection(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		mock := initMockDB(t)
		authAssetTeam(mock)
		if !bulk {
			mock.ExpectQuery("SELECT .* FROM `asset` WHERE .*user_id = .*team_id = .*id`? = ").
				WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id"}).AddRow(7, 1, 3))
		}
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT .* FROM `asset` WHERE .*user_id = .*team_id = .*id IN .*FOR UPDATE").
			WithArgs(1, 3, 7).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
		mock.ExpectQuery("SELECT .* FROM `work` WHERE deleted_at IS NULL AND .*asset_id IN ").
			WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"asset_id"}).AddRow(7))
		mock.ExpectCommit()
		if bulk {
			_, resp := do(t, initTestRouter(), "POST", "/user/asset/delete", `{"ids":[7],"force":true}`, teamHeaders("3"))
			checkAssetResult(t, mock, resp, true)
			data := resp["data"].(map[string]any)
			ids := data["protected"].([]any)
			if len(ids) != 1 || ids[0] != float64(7) || len(data["trashed"].([]any)) != 0 || len(data["in_use"].([]any)) != 0 {
				t.Fatalf("应仅返回受保护素材 ID: %v", resp)
			}
		} else {
			_, resp := do(t, initTestRouter(), "DELETE", "/user/asset/7?force=1", "", teamHeaders("3"))
			checkAssetResult(t, mock, resp, false)
			if resp["data"].(map[string]any)["reason"] != "asset_protected" {
				t.Fatalf("强制删除不应绕过保护: %v", resp)
			}
		}
	}
}

func TestAssetLibraryPurgePaused(t *testing.T) {
	mock := initMockDB(t)
	authAssetTeam(mock)
	cond := "FROM `asset` WHERE (user_id = ? AND team_id = ?) AND (id = ? AND deleted_at IS NOT NULL) " +
		"AND (((source <> ? AND COALESCE(purpose,'') <> 'project') OR library_category <> '') AND COALESCE(purpose,'') <> 'auxiliary')"
	mock.ExpectQuery(regexp.QuoteMeta(cond)).WithArgs(1, 3, 8, "media").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(8))
	_, resp := do(t, initTestRouter(), "DELETE", "/user/asset/8/purge", "", teamHeaders("3"))
	checkAssetResult(t, mock, resp, false)
	if data, ok := resp["data"].(map[string]any); !ok || data["reason"] != "purge_paused" {
		t.Fatalf("保护期间禁止彻底删除，应明确返回原因: %v", resp)
	}
}

func TestPublicPromptSourcesRequirePublishedPrompt(t *testing.T) {
	mock := initMockDB(t)
	mock.ExpectQuery(regexp.QuoteMeta("FROM `prompt_source` WHERE id IN (SELECT `source_id` FROM `prompt` WHERE status = ? AND `prompt`.`deleted_at` IS NULL)")).
		WithArgs(model.PromptStatusOn).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "tag"}).AddRow(4, "已上架来源", ""))
	_, resp := do(t, initTestRouter(), "GET", "/prompt/sources", "", nil)
	checkAssetResult(t, mock, resp, true)
	if list := resp["data"].([]any); len(list) != 1 || list[0].(map[string]any)["name"] != "已上架来源" {
		t.Fatalf("来源筛选项不正确: %v", resp)
	}
}
