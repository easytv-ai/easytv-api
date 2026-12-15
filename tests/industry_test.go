package tests

import (
	"github.com/DATA-DOG/go-sqlmock"
	"testing"
)

func TestIndustryHomepage(t *testing.T) {
	mock := initMockDB(t)
	r := initTestRouter()
	mock.ExpectQuery("SELECT .* FROM .industry. WHERE status = .* ORDER BY sort_order asc, id asc").WithArgs(1).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "tools"}).AddRow(5, "音乐 MV", `["edit","canvas"]`))
	_, resp := do(t, r, "GET", "/industry", "", nil)
	if resp["success"] != true {
		t.Fatalf("list: %v", resp)
	}
	item := resp["data"].([]any)[0].(map[string]any)
	if item["guide"] != nil || item["tools"].([]any)[0] != "edit" {
		t.Fatal(item)
	}
	mock.ExpectQuery("SELECT .* FROM .industry. WHERE status = .*").WithArgs(1, 5).WillReturnRows(sqlmock.NewRows([]string{"id", "skill_ids", "skill_category"}).AddRow(5, "[8,7,6]", "音乐MV"))
	mock.ExpectQuery("SELECT .* FROM .skill. WHERE .*status = .*user_id = 0 OR review_status = .*id IN").WithArgs(1, 2, 8, 7, 6).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(6).AddRow(8))
	mock.ExpectQuery("SELECT .* FROM .skill. WHERE .*category = .*id NOT IN").WithArgs(1, 2, "音乐MV", 8, 7, 6).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(4))
	_, resp = do(t, r, "GET", "/industry/5/skills", "", nil)
	if resp["success"] != true {
		t.Fatalf("skills: %v", resp)
	}
	items := resp["data"].([]any)
	if len(items) != 3 {
		t.Fatal(items)
	}
	for i, id := range []float64{8, 6, 4} {
		if items[i].(map[string]any)["id"] != id {
			t.Fatal(items)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestIndustryAdminSave(t *testing.T) {
	mock := initMockDB(t)
	r := initTestRouter()
	body := `{"name":"音乐","input_kind":"audio","icon":"music","tools":["edit","canvas"],"skill_ids":[9,4],"status":1}`
	_, resp := do(t, r, "POST", "/admin/industry", body, nil)
	if resp["success"] == true {
		t.Fatal("anonymous write succeeded")
	}
	expectAuthAdmin(mock)
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO .industry.").WillReturnResult(sqlmock.NewResult(5, 1))
	mock.ExpectCommit()
	_, resp = do(t, r, "POST", "/admin/industry", body, adminHeaders())
	if resp["success"] != true {
		t.Fatal(resp)
	}
	expectAuthAdmin(mock)
	mock.ExpectQuery("SELECT .* FROM .industry. WHERE .*id.*").WithArgs(5).WillReturnRows(sqlmock.NewRows([]string{"id", "name", "status", "skill_ids", "tools"}).AddRow(5, "音乐", 1, "[9,4]", `["edit","canvas"]`))
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE .industry. SET .* WHERE .*id.*").WithArgs("音乐", "", "music", "", "audio", "", "", "", "", "", "[]", "", "[]", 0, 2, 5).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	_, resp = do(t, r, "PUT", "/admin/industry/5", `{"name":"音乐","input_kind":"audio","icon":"music","tools":[],"skill_ids":[],"status":2}`, adminHeaders())
	if resp["success"] != true {
		t.Fatal(resp)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
