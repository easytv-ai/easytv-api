package service

import (
	"errors"
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
)

func TestRemoveTeamMemberRevokesTemporarySharesAtomically(t *testing.T) {
	for _, mode := range []string{"member", "owner", "error"} {
		t.Run(mode, func(t *testing.T) {
			old := model.DB
			m := mockDB(t)
			t.Cleanup(func() { model.SwapDBForTest(old) })
			m.ExpectBegin()
			role := model.TeamRoleMember
			if mode == "owner" {
				role = model.TeamRoleOwner
			}
			m.ExpectQuery("SELECT .* FROM .team_member. WHERE team_id = .*user_id = .*FOR UPDATE").WithArgs(3, 8).
				WillReturnRows(sqlmock.NewRows([]string{"id", "team_id", "user_id", "role"}).AddRow(22, 3, 8, role))
			if mode != "owner" {
				m.ExpectExec("UPDATE .skill. SET .shared.=.*,.team_id.=.* WHERE .*team_id = .*user_id = .*shared = 1").WithArgs(0, 0, 3, 8).
					WillReturnResult(sqlmock.NewResult(0, 1))
				// 保留团队主体归属，不更新历史导入副本及技能审核版本。
				subject := m.ExpectExec("UPDATE .subject. SET .shared.=.* WHERE .*team_id = .*user_id = .*shared = 1").WithArgs(0, 3, 8)
				if mode == "error" {
					subject.WillReturnError(errors.New("revocation failed"))
				} else {
					subject.WillReturnResult(sqlmock.NewResult(0, 1))
				}
			}
			if mode == "member" {
				m.ExpectExec("DELETE FROM .team_member. WHERE team_id = .*user_id = .*role = ").WithArgs(3, 8, model.TeamRoleMember).
					WillReturnResult(sqlmock.NewResult(0, 1))
				m.ExpectCommit()
			} else {
				m.ExpectRollback()
			}
			err := model.RemoveTeamMember(3, 8)
			if err := m.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
			if (err == nil) != (mode == "member") {
				t.Fatalf("账户退出结果错误: %v", err)
			}
		})
	}
}
