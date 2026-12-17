package tests

import (
	"net/http"
	"testing"
	"time"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestAdminUserPromptList(t *testing.T) {
	mock := initMockDB(t)
	r := initTestRouter()
	expectAuthAdmin(mock)
	where := " FROM `user_prompt` WHERE user_id = \\? AND .*title LIKE .* AND FIND_IN_SET.* AND .*deleted_at.* IS NULL"
	mock.ExpectQuery("SELECT count.*"+where).WithArgs(8, "%rain%", "night").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(11))
	mock.ExpectQuery("SELECT id, user_id, title, tags, created_at, updated_at"+where+" ORDER BY updated_at DESC, id DESC LIMIT 10 OFFSET 10").
		WithArgs(8, "%rain%", "night").
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "title", "tags"}).AddRow(7, 8, "rain", "night"))
	mock.ExpectQuery("SELECT id, nickname, username FROM `user` WHERE id IN").WithArgs(8).
		WillReturnRows(sqlmock.NewRows([]string{"id", "nickname", "username"}).AddRow(8, "作者", "u8"))
	headers := map[string]string{"Authorization": "Bearer admintoken", "EasyTV-User": "2"}
	_, resp := do(t, r, "GET", "/admin/user-prompt?page=2&page_size=10&keyword=rain&tag=night&user_id=8", "", headers)
	if resp["success"] != true {
		t.Fatal(resp)
	}
	data := resp["data"].(map[string]any)
	item := data["items"].([]any)[0].(map[string]any)
	if data["total"] != float64(11) || item["user_id"] != float64(8) || item["author_nickname"] != "作者" || item["content"] != nil || item["preview"] != nil || item["thumbnail_url"] != nil || item["cover_url"] != nil || item["result_url"] != nil {
		t.Fatal(data)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAdminUserPromptDetailAudited(t *testing.T) {
	mock := initMockDB(t)
	r := initTestRouter()
	var events []*model.AuditLog
	t.Cleanup(model.ReplaceAuditLogWriter(func(rows []*model.AuditLog) error {
		events = append(events, rows...)
		return nil
	}))
	expectAuthAdmin(mock)
	mock.ExpectQuery("SELECT .* FROM `user_prompt` WHERE id = \\? AND .*deleted_at.* IS NULL").WithArgs(7).
		WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "content", "category", "cover_image", "result_image"}).AddRow(7, 8, "private", "photo", []byte("a"), []byte("b")))
	headers := map[string]string{"Authorization": "Bearer admintoken", "EasyTV-User": "2"}
	_, resp := do(t, r, "GET", "/admin/user-prompt/7", "", headers)
	data := resp["data"].(map[string]any)
	if resp["success"] != true || data["content"] != "private" || data["category"] != "photo" || data["cover_url"] != "data:image/jpeg;base64,YQ==" || data["result_url"] != "data:image/jpeg;base64,Yg==" {
		t.Fatal(resp)
	}
	if !model.FlushAuditLogs(3*time.Second) || len(events) != 1 || events[0].Action != "user_prompt.view" || events[0].UserId != 2 {
		t.Fatal("missing detail access audit")
	}
	params := events[0].Other.Op.Params
	if len(params) != 2 || params["id"] != 7 || params["user_id"] != 8 {
		t.Fatal(params)
	}
}

func TestAdminUserPromptReadOnly(t *testing.T) {
	mock := initMockDB(t)
	r := initTestRouter()
	for _, path := range []string{"/admin/user-prompt", "/admin/user-prompt/7"} {
		expectAuthUser(mock)
		_, resp := do(t, r, "GET", path, "", authHeaders())
		if resp["success"] != false || resp["message"] != "权限不足" {
			t.Fatal(resp)
		}
		for _, method := range []string{"POST", "PUT", "DELETE"} {
			if code, _ := do(t, r, method, path, "{}", nil); code != http.StatusNotFound {
				t.Fatalf("unexpected write route %s %s", method, path)
			}
		}
	}
}
