package router

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/jpeg"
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
		WithArgs(8, "镜头", "雨夜", "外景,夜景", "", "", "", []byte(nil), []byte(nil), []byte(nil), 0, sqlmock.AnyArg(), sqlmock.AnyArg(), nil).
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
		`{"title":"t","content":"c","category":"` + strings.Repeat("字", 51) + `"}`,
		`{"title":"t","content":"c","cover_url":"https://external.invalid/trace.jpg"}`,
		`{"title":"t","content":"c","result_url":"/upload/not-mine.png"}`,
		`{"title":"t","content":"c","cover_url":"data:image/svg+xml;base64,PHN2Zz4="}`,
		`{"title":"t","content":"c","result_url":"data:image/jpeg;base64,ZmFrZQ=="}`,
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
		WithArgs("新标题", "新正文", "", "", "", "", []byte(nil), []byte(nil), []byte(nil), 0, sqlmock.AnyArg(), 8, 42).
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

func TestPersonalPromptImages(t *testing.T) {
	r, mock := newAuthedEngine(t)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 480, 240)), nil); err != nil {
		t.Fatal(err)
	}
	src := "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
	mock.ExpectQuery("SELECT .* FROM `membership`").WithArgs(8).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery("SELECT .*SUM.* FROM `asset`").WithArgs(8).WillReturnRows(sqlmock.NewRows([]string{"size"}).AddRow(0))
	mock.ExpectQuery("SELECT .*SUM.*image_bytes.* FROM `user_prompt` WHERE user_id").WithArgs(8).
		WillReturnRows(sqlmock.NewRows([]string{"bytes"}).AddRow(0))
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `user_prompt`").WithArgs(8, "t", "c", "", "摄影", "", "", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), nil).
		WillReturnResult(sqlmock.NewResult(42, 1))
	mock.ExpectCommit()
	req := httptest.NewRequest("POST", "/user/prompt", strings.NewReader(`{"user_id":9,"team_id":10,"title":"t","content":"c","category":" 摄影 ","cover_url":"`+src+`","result_url":"`+src+`"}`))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("EasyTV-User", "8")
	req.Header.Set("EasyTV-Team", "10")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	body := w.Body.String()
	var res struct {
		Success bool
		Data    map[string]any
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil || !res.Success || res.Data["category"] != "摄影" || !strings.HasPrefix(res.Data["cover_url"].(string), "data:image/jpeg;base64,") || res.Data["result_url"] != res.Data["cover_url"] {
		t.Fatal("private image save failed", body[:min(180, len(body))])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPersonalPromptCopyPublic(t *testing.T) {
	r, mock := newAuthedEngine(t)
	mock.ExpectQuery("SELECT .* FROM `prompt` WHERE id").WithArgs(7).WillReturnRows(sqlmock.NewRows([]string{"id", "status", "cover_url", "result_url"}).AddRow(7, 1, "/upload/a.jpg", "https://cdn.example/b.jpg"))
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO `user_prompt`").WithArgs(8, "t", "c", "", "cat", "/upload/a.jpg", "https://cdn.example/b.jpg", []byte(nil), []byte(nil), []byte(nil), 0, sqlmock.AnyArg(), sqlmock.AnyArg(), nil).WillReturnResult(sqlmock.NewResult(42, 1))
	mock.ExpectCommit()
	body := doAuthedPost(t, r, "/user/prompt", `{"title":"t","content":"c","category":"cat","from_prompt_id":7,"cover_url":"/upload/a.jpg","result_url":"https://cdn.example/b.jpg"}`)
	if !strings.Contains(body, `"success":true`) {
		t.Fatal(body)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPersonalPromptCopyRequiresPublishedMatchingImage(t *testing.T) {
	for _, tc := range []struct {
		status int
		cover  string
	}{
		{0, "/upload/cover.jpg"},
		{1, "/upload/other.jpg"},
	} {
		r, mock := newAuthedEngine(t)
		mock.ExpectQuery("SELECT .* FROM `prompt` WHERE id").WithArgs(7).
			WillReturnRows(sqlmock.NewRows([]string{"id", "status", "cover_url"}).AddRow(7, tc.status, tc.cover))
		body := doAuthedPost(t, r, "/user/prompt", `{"title":"t","content":"c","from_prompt_id":7,"cover_url":"/upload/cover.jpg"}`)
		if !strings.Contains(body, `"success":false`) || strings.Contains(body, "创建失败") {
			t.Fatal(body)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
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
	filter := " FROM `user_prompt` WHERE user_id = \\? AND category = \\? AND .*title LIKE .* OR content LIKE .* AND FIND_IN_SET.* AND .*deleted_at.* IS NULL"
	mock.ExpectQuery("SELECT count.*"+filter).WithArgs(8, "photo", "%rain%", "%rain%", "night").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery("SELECT .*LEFT.*"+filter+" ORDER BY updated_at DESC, id DESC LIMIT").
		WithArgs(8, "photo", "%rain%", "%rain%", "night").
		WillReturnRows(sqlmock.NewRows([]string{"id", "content", "thumbnail", "category"}).AddRow(42, "rain at night", []byte("preview"), "photo"))
	req := httptest.NewRequest("GET", "/user/prompt?keyword=rain&tag=night&category=photo&user_id=9", nil)
	req.Header.Set("EasyTV-Team", "123")
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("EasyTV-User", "8")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") || !strings.Contains(w.Body.String(), `"thumbnail_url":"data:image/jpeg;base64,`) || strings.Contains(w.Body.String(), `"result_url"`) || !strings.Contains(w.Body.String(), `"preview":"rain at night"`) || strings.Contains(w.Body.String(), `"content":`) {
		t.Fatal(w.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
