package service

import (
	"errors"
	"testing"

	"easytv-api/model"
	"github.com/DATA-DOG/go-sqlmock"
	"gorm.io/gorm"
)

func TestSkillTeamAgentAndTaskPermissions(t *testing.T) {
	m := mediaMockDB(t)
	shared := &model.Skill{Id: 9, UserId: 7, Shared: 1, TeamId: 8, Status: 1, Title: "team", Guide: "instruction"}
	membership := func(n int) {
		m.ExpectQuery("SELECT count.* FROM .team_member. WHERE").WithArgs(8, 7).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(n))
	}
	membership(1)
	if shared.CanUse(model.DB, 2, 0) || shared.CanUse(model.DB, 2, 4) || !shared.CanUse(model.DB, 2, 8) || !shared.CanUse(model.DB, 7, 0) {
		t.Fatal("unexpected team access")
	}
	membership(0)
	if shared.CanUse(model.DB, 2, 8) {
		t.Fatal("former member's stale shared flag must not grant access")
	}
	read := func() {
		m.ExpectQuery("SELECT .* FROM .skill. WHERE").WillReturnRows(sqlmock.NewRows(
			[]string{"id", "user_id", "shared", "team_id", "status", "title", "guide"}).AddRow(9, 7, 1, 8, 1, "team", "instruction"))
	}
	read()
	membership(1)
	title, guide, pins, err := loadAgentSkills(2, 8, []int{9, 9})
	if err != nil || title != "team" || guide == "" || pins != model.TaskSkillPins(shared) {
		t.Fatal(title, guide, pins, err)
	}
	read()
	if _, _, _, err := loadAgentSkills(2, 4, []int{9}); err == nil {
		t.Fatal("used another team's skill")
	}
	task := model.GenerationTask{UserId: 2, TeamId: 8, SkillPins: pins}
	m.ExpectQuery("SELECT .* FROM .skill. WHERE").WillReturnRows(sqlmock.NewRows([]string{"id", "user_id", "shared", "team_id", "status", "title", "guide"}).AddRow(9, 7, 0, 0, 1, "team", "instruction"))
	if _, err := task.CheckSkills(model.DB, false); !errors.Is(err, model.ErrTaskSkillChanged) {
		t.Fatal("retry after unshare must fail", err)
	}
}

func TestSkillFreezeChecksExecutionVersion(t *testing.T) {
	m := mediaMockDB(t)
	live := &model.Skill{Id: 9, UserId: 7, Status: 1, PublishedVersionId: 3, Guide: "instruction", RevenueShare: 0.25}
	task := &model.GenerationTask{Id: 30, UserId: 2, SkillId: 9, SkillPins: model.TaskSkillPins(live)}
	for _, scenario := range []struct {
		version int
		guide   string
		rate    float64
		ok      bool
	}{
		{4, "instruction", 0.25, false}, {3, "edited", 0.25, false}, {3, "instruction", 0.5, false}, {3, "instruction", 0.25, true},
	} {
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .generation_task. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows(
			[]string{"id", "user_id", "skill_id", "skill_pins", "status"}).AddRow(30, 2, 9, task.SkillPins, model.TaskStatusPending))
		m.ExpectQuery("SELECT .* FROM .skill. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows(
			[]string{"id", "user_id", "status", "review_status", "published_version_id", "guide", "revenue_share"}).AddRow(9, 7, 1, 1, scenario.version, scenario.guide, scenario.rate))
		if scenario.ok {
			m.ExpectExec("INSERT INTO .task_usage.").WillReturnResult(sqlmock.NewResult(0, 1))
			m.ExpectCommit()
		} else {
			m.ExpectRollback()
		}
		err := model.DB.Transaction(func(tx *gorm.DB) error {
			u, err := model.FreezeUsage(tx, task, 2, 100, 0.1)
			if err == nil && (u.AuthorId != 7 || u.SkillVersionId != 3 || u.Rate != 0.25) {
				t.Fatalf("invalid frozen attribution: %+v", u)
			}
			return err
		})
		if (scenario.ok && err != nil) || (!scenario.ok && !errors.Is(err, model.ErrTaskSkillChanged)) {
			t.Fatalf("%+v: %v", scenario, err)
		}
	}
}

func TestSkillLegacyInFlightRevenue(t *testing.T) {
	m := mediaMockDB(t)
	task := &model.GenerationTask{Id: 30, UserId: 2, PayerId: 2, TaskNo: "legacy", SkillId: 9, PointsFrozen: 91}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .task_usage. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"task_id"}))
	m.ExpectQuery("SELECT .* FROM .skill. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows(
		[]string{"id", "user_id", "status", "review_status", "revenue_share"}).AddRow(9, 7, 1, 2, 0))
	m.ExpectExec("INSERT INTO .promoter_bill.").WillReturnResult(sqlmock.NewResult(1, 1))
	m.ExpectExec("UPDATE .skill. SET .*calls_total.*revenue_total").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		u, err := model.SettleUsage(tx, task)
		if err != nil || u != nil {
			t.Fatalf("expected legacy reservation: %+v %v", u, err)
		}
		u, err = model.SettleLegacySkill(tx, task, 0.25)
		if err != nil || u == nil || u.AuthorId != 7 || u.Share != 22 || u.Settled != 91 {
			t.Fatalf("unexpected legacy share: %+v %v", u, err)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	task.SkillPins = "[]"
	if _, err := model.SettleLegacySkill(model.DB, task, 0.25); !errors.Is(err, model.ErrTaskStatus) {
		t.Fatal("modern tasks cannot silently fall back to legacy revenue", err)
	}
}
