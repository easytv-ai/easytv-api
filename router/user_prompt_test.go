package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"easytv-api/model"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestPersonalPromptCreate(t *testing.T) {
	r, mock := newAuthedEngine(t)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `user_prompt`").
		WithArgs(8, "镜头", "雨夜", "外景,夜景", sqlmock.AnyArg(), sqlmock.AnyArg(), nil).
		WillReturnResult(sqlmock.NewResult(42, 1))
	mock.ExpectCommit()
	body := doAuthedPost(t, r, "/user/prompt", `{"user_id":9,"title":" 镜头 ","content":" 雨夜 ","tags":[" 外景 ","夜景","外景",""]}`)
	if !strings.Contains(body, `"success":true`) || !strings.Contains(body, `"tags":["外景","夜景"]`) {
		t.Fatal(body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPersonalPromptValidation(t *testing.T) {
	for _, body := range []string{
		`{"title":" ","content":"内容"}`, `{"title":"标题","content":" "}`,
		`{"title":"标题","content":"` + strings.Repeat("字", 8001) + `"}`,
		`{"title":"标题","content":"内容","tags":["a,b"]}`,
	} {
		r, _ := newAuthedEngine(t)
		if result := doAuthedPost(t, r, "/user/prompt", body); !strings.Contains(result, `"success":false`) || strings.Contains(result, "创建失败") {
			t.Fatal(result)
		}
	}
}

func TestPersonalPromptOwnerOnly(t *testing.T) {
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			r, mock := newAuthedEngine(t)
			if method == "DELETE" {
				mock.ExpectBegin()
				mock.ExpectExec("UPDATE `user_prompt` SET .* WHERE user_id = \\? AND id = \\? AND .*deleted_at.* IS NULL").
					WithArgs(sqlmock.AnyArg(), 8, 42).WillReturnResult(sqlmock.NewResult(0, 0))
				mock.ExpectCommit()
			} else {
				mock.ExpectQuery("SELECT .* FROM `user_prompt` WHERE user_id = \\? AND id = \\? AND .*deleted_at.* IS NULL").
					WithArgs(8, 42).WillReturnRows(sqlmock.NewRows([]string{"id"}))
			}
			req := httptest.NewRequest(method, "/user/prompt/42?user_id=9", strings.NewReader(`{"title":"标题","content":"内容","user_id":9}`))
			req.Header.Set("Authorization", "Bearer tok")
			req.Header.Set("EasyTV-User", "8")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), model.ErrNotFound.Error()) {
				t.Fatal(w.Body.String())
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPersonalPromptUpdateClearsTags(t *testing.T) {
	r, mock := newAuthedEngine(t)
	mock.ExpectQuery("SELECT .* FROM `user_prompt` WHERE user_id = \\? AND id = \\?").
		WithArgs(8, 42).WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "title", "content", "tags"}).
		AddRow(42, 8, "旧标题", "旧正文", "旧标签"))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE `user_prompt` SET .* WHERE user_id = \\? AND id = \\? AND .*deleted_at.* IS NULL").
		WithArgs("新标题", "新正文", "", sqlmock.AnyArg(), 8, 42).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	req := httptest.NewRequest("PUT", "/user/prompt/42", strings.NewReader(`{"title":"新标题","content":"新正文","tags":[],"user_id":9}`))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("EasyTV-User", "8")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"tags":[]`) || !strings.Contains(w.Body.String(), `"content":"新正文"`) {
		t.Fatal(w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPersonalPromptTags(t *testing.T) {
	r, mock := newAuthedEngine(t)
	mock.ExpectQuery("SELECT .*tags.* FROM `user_prompt` WHERE user_id = \\? AND .*deleted_at.* IS NULL").
		WithArgs(8).WillReturnRows(sqlmock.NewRows([]string{"tags"}).AddRow("a,b").AddRow("a,c"))
	req := httptest.NewRequest("GET", "/user/prompt/tags", nil)
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("EasyTV-User", "8")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"data":["a","b","c"]`) {
		t.Fatal(w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPersonalPromptSearch(t *testing.T) {
	r, mock := newAuthedEngine(t)
	filter := " FROM `user_prompt` WHERE user_id = \\? AND .*title LIKE .* OR content LIKE .* AND FIND_IN_SET.* AND .*deleted_at.* IS NULL"
	mock.ExpectQuery("SELECT count.*"+filter).WithArgs(8, "%rain%", "%rain%", "night").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT .*LEFT.*"+filter+" ORDER BY updated_at DESC, id DESC LIMIT").
		WithArgs(8, "%rain%", "%rain%", "night").
		WillReturnRows(sqlmock.NewRows([]string{"id", "content"}).AddRow(42, "rain at night"))
	req := httptest.NewRequest("GET", "/user/prompt?keyword=rain&tag=night&user_id=9", nil)
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("EasyTV-User", "8")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"preview":"rain at night"`) || strings.Contains(w.Body.String(), `"content":`) {
		t.Fatal(w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
