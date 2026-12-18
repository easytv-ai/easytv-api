package service

import (
	"errors"
	"testing"
	"time"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
)

// 用 sqlmock 核对每次拿到同一团队行锁后的读写顺序。
func expectJoinTeamLock(m sqlmock.Sqlmock, userID int, expires int64) {
	m.ExpectQuery("SELECT .* FROM .team_invite. WHERE code = ").WithArgs("TESTJOIN", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id", "team_id", "code"}).AddRow(13, 3, "TESTJOIN"))
	m.ExpectBegin()
	// 等待团队锁后才允许建立一致性读快照，防止后来的请求读取旧人数。
	m.ExpectQuery("SELECT .* FROM .team. WHERE id = .*FOR UPDATE").WithArgs(3).
		WillReturnRows(sqlmock.NewRows([]string{"id", "owner_id", "name", "seats"}).AddRow(3, 7, "测试团队", 2))
	m.ExpectQuery("SELECT .* FROM .membership. WHERE user_id = ").WithArgs(7).
		WillReturnRows(sqlmock.NewRows([]string{"edition", "status", "expires_at"}).AddRow(model.EditionTeam, model.MembershipStatusActive, expires))
	if expires > 0 {
		m.ExpectQuery("SELECT count.* FROM .team_member. WHERE user_id = ").WithArgs(userID).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	}
}

func TestJoinTeamLastSeat(t *testing.T) {
	old := model.DB
	m := mockDB(t)
	t.Cleanup(func() { model.SwapDBForTest(old) })
	expires := time.Now().Add(time.Hour).Unix()
	expectJoinTeamLock(m, 8, expires)
	m.ExpectQuery("SELECT count.* FROM .team_member. WHERE team_id = ").WithArgs(3).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	m.ExpectExec("INSERT INTO .team_member.").WillReturnResult(sqlmock.NewResult(22, 1))
	m.ExpectExec("UPDATE .team_invite. SET .uses.=uses . 1 WHERE id = .*expires_at > .*uses < max_uses").
		WithArgs(13, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	team, err := JoinTeam(8, " testjoin ")
	if err != nil || team == nil || team.Id != 3 || team.Name != "测试团队" {
		t.Fatalf("最后一席应可加入，team=%+v err=%v", team, err)
	}

	expectJoinTeamLock(m, 9, expires)
	m.ExpectQuery("SELECT count.* FROM .team_member. WHERE team_id = ").WithArgs(3).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))
	m.ExpectRollback()
	if team, err := JoinTeam(9, "TESTJOIN"); team != nil || !errors.Is(err, model.ErrTeamFull) {
		t.Fatalf("席位用完后不得再加入，team=%+v err=%v", team, err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestJoinTeamRollback(t *testing.T) {
	countErr := errors.New("count failed")
	expires := time.Now().Add(time.Hour).Unix()
	expectCount := func(m sqlmock.Sqlmock) *sqlmock.ExpectedQuery {
		expectJoinTeamLock(m, 8, expires)
		return m.ExpectQuery("SELECT count.* FROM .team_member. WHERE team_id = ").WithArgs(3)
	}
	expectInsert := func(m sqlmock.Sqlmock) *sqlmock.ExpectedExec {
		expectCount(m).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		return m.ExpectExec("INSERT INTO .team_member.")
	}
	for _, tc := range []struct {
		name   string
		want   error
		expect func(sqlmock.Sqlmock)
	}{
		{"expired-membership", nil, func(m sqlmock.Sqlmock) {
			expectJoinTeamLock(m, 8, 0)
		}},
		{"count-error", countErr, func(m sqlmock.Sqlmock) {
			expectCount(m).WillReturnError(countErr)
		}},
		{"concurrent-other-team", model.ErrAlreadyInTeam, func(m sqlmock.Sqlmock) {
			expectInsert(m).WillReturnError(&mysql.MySQLError{Number: 1062})
		}},
		{"expired-or-used-invite", model.ErrInviteInvalid, func(m sqlmock.Sqlmock) {
			expectInsert(m).WillReturnResult(sqlmock.NewResult(22, 1))
			m.ExpectExec("UPDATE .team_invite. SET .uses.=uses . 1 WHERE id = .*expires_at > .*uses < max_uses").
				WithArgs(13, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 0))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := model.DB
			m := mockDB(t)
			t.Cleanup(func() { model.SwapDBForTest(old) })
			tc.expect(m)
			m.ExpectRollback()
			team, err := JoinTeam(8, "TESTJOIN")
			if team != nil || err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("入团应回滚，team=%+v err=%v", team, err)
			}
			if err := m.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
