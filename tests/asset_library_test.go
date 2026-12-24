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
			where := "FROM `asset` LEFT JOIN .*src_team=asset.team_id.*src_owner=asset.user_id.*WHERE .*user_id = .*team_id = 0.*" + tc.where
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
	// 未关联含归档。当前项目名按空间限定，历史快照和任务提示词仅搜索本人记录。
	where := "FROM `asset` LEFT JOIN .*src_team=asset.team_id.*WHERE team_id = .*library_category <> ''.*CASE .*src_follow=1.*END=0.*name LIKE .*src_name LIKE .*project_id=0 AND user_id=.*origin_project_name LIKE .*FROM `generation_task` WHERE user_id = .*team_id = .*prompt LIKE "
	mock.ExpectQuery("SELECT count.*"+where).
		WithArgs(3, "%story%", "%story%", "%story%", "%story%", 1, "%story%", 1, 3, "%story%", "%story%", "%story%").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT .*" + where + " .*ORDER BY size desc, id desc").
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "team_id"}).AddRow(9, 2, 3))
	mock.ExpectQuery("SELECT id,EXISTS.*FROM .asset. LEFT JOIN .*src_team=asset.team_id.* WHERE id IN").WithArgs(9).WillReturnRows(sqlmock.NewRows([]string{"id", "used", "released"}).AddRow(9, false, 0))
	_, resp := do(t, initTestRouter(), "GET", "/user/asset?keyword=story&project_id=0&sort=largest", "", teamHeaders("3"))
	checkAssetResult(t, mock, resp, true)
	items := resp["data"].(map[string]any)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != float64(9) {
		t.Fatalf("团队搜索结果错误: %v", items)
	}
}

func TestAssetLibraryUploadOrder(t *testing.T) {
	mock := initMockDB(t)
	expectAuthUser(mock)
	mock.ExpectQuery("SELECT count.*FROM `asset` LEFT JOIN .*WHERE .*user_id = .*team_id = 0.*source IN").
		WithArgs(1, "upload", "import").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	mock.ExpectQuery("SELECT .*FROM `asset` .*ORDER BY created_at asc, id asc").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7).AddRow(8))
	mock.ExpectQuery("SELECT id,EXISTS.*FROM .asset. LEFT JOIN .*src_team=asset.team_id.* WHERE id IN").WithArgs(7, 8).WillReturnRows(sqlmock.NewRows([]string{"id", "used", "released"}).AddRow(7, true, 0).AddRow(8, false, 0))
	_, resp := do(t, initTestRouter(), "GET", "/user/asset?source=upload&sort=oldest", "", authHeaders())
	checkAssetResult(t, mock, resp, true)
	items := resp["data"].(map[string]any)["items"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["id"] != float64(7) || items[1].(map[string]any)["id"] != float64(8) {
		t.Fatalf("上传记录顺序错误: %v", items)
	}
	for _, item := range items {
		if _, ok := item.(map[string]any)["favorited"]; ok {
			t.Fatalf("资产不应返回收藏状态: %v", item)
		}
	}
}

func TestAssetCleanupInvalidScope(t *testing.T) {
	mock := initMockDB(t)
	r := initTestRouter()
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/user/asset/cleanup-preview?filters=library", ""},
		{"GET", "/user/asset/cleanup-preview?filters=unused&before_id=-1", ""},
		{"POST", "/user/asset/cleanup", `{"filters":["archived"],"ids":[1,1]}`},
		{"POST", "/user/asset/cleanup", `{"filters":["unassigned"],"ids":[]}`},
		{"POST", "/user/asset/cleanup", `{"filters":["unassigned"],"ids":[7],"purge_files":"true"}`},
		{"PUT", "/user/asset/7/library", `{"category":"scene","previous_category":"","purge_files":true}`},
		{"PUT", "/user/asset/7/library", `{"category":"","previous_category":"","purge_files":true}`},
	} {
		expectAuthUser(mock)
		_, resp := do(t, r, tc.method, tc.path, tc.body, authHeaders())
		checkAssetResult(t, mock, resp, false)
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
	mock.ExpectExec("UPDATE `asset` SET `original_name`=COALESCE.*`name_manual`=.*`name`=.* WHERE .*user_id = .*team_id = .*id = .*deleted_at.*IS NULL").
		WithArgs(true, "夜景", 1, 3, 7).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	_, resp := do(t, r, "PUT", "/user/asset/7", `{"name":" 夜景 ","url":"ignored"}`, teamHeaders("3"))
	checkAssetResult(t, mock, resp, true)
	if resp["data"].(map[string]any)["name"] != "夜景" {
		t.Fatalf("名称错误: %v", resp)
	}
}

func TestAssetNamesScope(t *testing.T) {
	mock := initMockDB(t)
	r := initTestRouter()
	authAssetTeam(mock)
	mock.ExpectQuery("SELECT .*node_version.* FROM .asset. WHERE team_id = .*id IN .*auxiliary.*expired.*deleted_at.*IS NULL").
		WithArgs(3, 9, 11).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "node_version"}).AddRow(9, "靠岸 · V02.mp4", 2))
	_, resp := do(t, r, "POST", "/user/asset/names", `{"ids":[9,9,11]}`, teamHeaders("3"))
	checkAssetResult(t, mock, resp, true)
	rows := resp["data"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["node_version"] != float64(2) {
		t.Fatalf("unexpected media names %v", rows)
	}
}

func TestAssetRemovalScope(t *testing.T) {
	for _, scope := range []string{"library", "generated", "upload", "viewer"} {
		t.Run(scope, func(t *testing.T) {
			mock := initMockDB(t)
			authAssetTeam(mock)
			mock.ExpectBegin()
			permission := model.TeamPermEditor
			if scope == "viewer" {
				permission = model.TeamPermViewer
				scope = "library"
			}
			mock.ExpectQuery("SELECT .* FROM .team_member. WHERE .*team_id = .*user_id = .*FOR UPDATE").
				WillReturnRows(sqlmock.NewRows([]string{"id", "permission"}).AddRow(1, permission))
			if permission == model.TeamPermViewer {
				mock.ExpectRollback()
			} else {
				where := " WHERE .*user_id = .*team_id = .*"
				set := ".last_unreferenced_at.=.*,.library_category.=.*,.recycle_after.=CASE.*source_expires_at"
				if scope == "library" {
					where += "library_category <> ''.*id IN "
					mock.ExpectQuery("SELECT .* FROM .asset."+where+".*FOR UPDATE").WithArgs(1, 3, 7, 8).
						WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
				} else {
					where += "source_removed_at IS NULL.*source IN .*id IN "
					set = ".recycle_after.=GREATEST.*,.source_removed_at.="
					secondary := "compose"
					if scope == "upload" {
						secondary = "import"
					}
					mock.ExpectQuery("SELECT .* FROM .asset."+where+".*FOR UPDATE").WithArgs(1, 3, scope, secondary, 7, 8).
						WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
				}
				mock.ExpectExec("UPDATE .asset. SET " + set + ".*" + where + ".*deleted_at.*IS NULL").
					WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
			}
			_, resp := do(t, initTestRouter(), "POST", "/user/asset/remove", `{"scope":"`+scope+`","ids":[7,8]}`, teamHeaders("3"))
			checkAssetResult(t, mock, resp, permission != model.TeamPermViewer)
			if permission == model.TeamPermViewer {
				return
			}
			data := resp["data"].(map[string]any)
			removed, missing := data["removed"].([]any), data["missing"].([]any)
			if len(removed) != 1 || removed[0] != float64(7) || len(missing) != 1 || missing[0] != float64(8) {
				t.Fatalf("批量移除应跳过不可管理记录: %v", resp)
			}
		})
	}
}

func TestAssetRemovalRequiresExplicitList(t *testing.T) {
	r := initTestRouter()
	mock := initMockDB(t)
	for _, body := range []string{
		`{"ids":[7]}`, `{"scope":"favorites","ids":[7]}`, `{"scope":"upload","ids":[]}`,
		`{"scope":"generated","ids":[0]}`, `{"scope":"library","ids":[7,7]}`,
		`{"scope":"generated","ids":[7],"purge_files":true}`,
		`{"scope":"generated","ids":[7],"purge_ids":[7]}`,
		`{"scope":"generated","ids":[7],"purge_files":true,"purge_ids":[8]}`,
		`{"scope":"generated","ids":[7,8],"purge_files":true,"purge_ids":[7,7]}`,
		`{"scope":"library","ids":[` + strings.Repeat("7,", 100) + `8]}`,
	} {
		expectAuthUser(mock)
		_, resp := do(t, r, "POST", "/user/asset/remove", body, authHeaders())
		checkAssetResult(t, mock, resp, false)
	}
	for _, route := range r.Routes() {
		if !strings.Contains(route.Path, "/asset/") {
			continue
		}
		if route.Method == "DELETE" || regexp.MustCompile(`/(favorite|trash|delete|delete-preview|restore|purge|batch-purge)$`).MatchString(route.Path) {
			t.Errorf("不应注册已移除的资产路由: %s %s", route.Method, route.Path)
		}
	}
	authAssetTeam(mock)
	mock.ExpectQuery("SELECT .* FROM .asset. WHERE .*user_id = .*team_id = .*id.? = ").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	_, resp := do(t, r, "GET", "/user/asset/8/refs", "", teamHeaders("3"))
	checkAssetResult(t, mock, resp, false)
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
