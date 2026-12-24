package tests

import (
	"database/sql/driver"
	"testing"

	"easytv-api/common"

	"github.com/DATA-DOG/go-sqlmock"
)

type passwordHash string

func (p passwordHash) Match(value driver.Value) bool {
	hash, ok := value.(string)
	return ok && common.ValidatePasswordAndHash(string(p), hash)
}

func TestChangeEmailPassword(t *testing.T) {
	mock := initMockDB(t)
	r := initTestRouter()
	const path = "/user/self/password"
	const valid = `{"current_password":"original1","new_password":"updated2","id":99}`
	headers := map[string]string{"Authorization": "Bearer test-session", "EasyTV-User": "8"}
	hash, err := common.Password2Hash("original1")
	if err != nil {
		t.Fatal(err)
	}
	rows := func(username string) *sqlmock.Rows {
		return sqlmock.NewRows([]string{"id", "username", "role", "status", "password"}).
			AddRow(8, username, 1, 1, hash)
	}
	_, resp := do(t, r, "POST", path, valid, nil)
	if resp["code"] != "not_logged_in" {
		t.Fatal("expected authentication requirement")
	}
	const email = "account@example.test"
	for _, tc := range []struct {
		name, body, username, code string
		changed                    int64
	}{
		{"short", `{"current_password":"original1","new_password":"short"}`, "", "", -1},
		{"mobile", valid, "13800000000", "", -1},
		{"incorrect", `{"current_password":"incorrect","new_password":"updated2"}`, email, "incorrect_password", -1},
		{"same", `{"current_password":"original1","new_password":"original1"}`, email, "same_password", -1},
		{"concurrent_change", valid, email, "", 0},
		{"success", valid, email, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock.ExpectQuery("SELECT .* FROM `user`").WillReturnRows(rows(email))
			if tc.username != "" {
				mock.ExpectQuery("SELECT .* FROM `user`").WillReturnRows(rows(tc.username))
			}
			if tc.changed >= 0 {
				mock.ExpectBegin()
				mock.ExpectExec("UPDATE .* SET .*access_token.*password.*WHERE .*id = .*username = .*password = ").
					WithArgs(nil, passwordHash("updated2"), 8, email, hash).
					WillReturnResult(sqlmock.NewResult(0, tc.changed))
				mock.ExpectCommit()
			}
			_, resp := do(t, r, "POST", path, tc.body, headers)
			if resp["success"] != (tc.changed == 1) || (tc.code != "" && resp["code"] != tc.code) {
				t.Fatalf("unexpected response: %v", resp)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
