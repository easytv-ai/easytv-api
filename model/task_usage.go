package model

import (
	"easytv-api/common"
	"errors"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// One billing attempt per task. A user retry creates a different task.
// MemberId distinguishes leaving and rejoining the same team.
type TaskUsage struct {
	TaskId         int `gorm:"primaryKey;autoIncrement:false"`
	UserId         int
	PayerId        int
	TeamId         int
	MemberId       int   `gorm:"index:idx_usage_period"`
	Period         int64 `gorm:"index:idx_usage_period"`
	SkillId        int
	SkillVersionId int
	AuthorId       int
	Rate           float64
	Frozen         int
	Settled        int
	Share          int
	CreatedAt      int64
	SettledAt      int64
}

func (TaskUsage) TableName() string { return "task_usage" }

func (u *TaskUsage) CanChargeMember(t *GenerationTask, member *TeamMember, period int64) bool {
	return u != nil && member != nil && t != nil && u.MemberId > 0 && u.TeamId > 0 && u.PayerId != u.UserId &&
		u.TaskId == t.Id && u.UserId == t.UserId && u.TeamId == t.TeamId && u.PayerId == t.PayerId && u.Period == period &&
		member.Id == u.MemberId && member.UserId == u.UserId && member.TeamId == u.TeamId && member.Role == TeamRoleMember
}

// Pin membership and policy in the same transaction as the debit. Requiring
// an existing task lock prevents a late freeze from reopening cancelled work.
func FreezeUsage(tx *gorm.DB, t *GenerationTask, payer, points int, defaultRate float64) (*TaskUsage, error) {
	var locked GenerationTask
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "user_id", "team_id", "skill_id", "skill_pins", "status").Where("id = ?", t.Id).Take(&locked).Error; err != nil {
		return nil, err
	}
	if locked.UserId != t.UserId || locked.TeamId != t.TeamId || locked.SkillId != t.SkillId || locked.SkillPins != t.SkillPins || locked.Status != TaskStatusPending {
		return nil, ErrTaskStatus
	}
	u := &TaskUsage{TaskId: t.Id, UserId: t.UserId, PayerId: payer, TeamId: t.TeamId, SkillId: t.SkillId, Frozen: points, Period: MonthStartUnix()}
	if t.TeamId != 0 {
		var member TeamMember
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("team_id = ? AND user_id = ?", t.TeamId, t.UserId).Take(&member).Error; err != nil {
			return nil, err
		}
		if member.EffectivePermission() == TeamPermViewer {
			return nil, ErrNotTeamMember
		}
		var team Team
		if err := tx.Select("id", "owner_id").Where("id = ?", t.TeamId).Take(&team).Error; err != nil {
			return nil, err
		}
		if team.OwnerId != payer {
			return nil, ErrNotTeamMember
		}
		u.MemberId = member.Id
	} else if payer != t.UserId {
		return nil, ErrNotTeamMember
	}
	s, err := t.CheckSkills(tx, true)
	if err != nil {
		return nil, err
	}
	if s != nil {
		u.SkillVersionId = s.PublishedVersionId
		if s.PublicVisible() && s.UserId > 0 && s.UserId != payer && s.UserId != t.UserId {
			u.AuthorId = s.UserId
			u.Rate = s.RevenueShare
			if u.Rate <= 0 {
				u.Rate = defaultRate
			}
			if u.Rate < 0 || u.Rate > 1 {
				return nil, errors.New("技能分成比例无效")
			}
		}
	}
	if err := tx.Create(u).Error; err != nil {
		return nil, err
	}
	return u, nil
}

func ReservedInPeriod(tx *gorm.DB, u *TaskUsage) (int, error) {
	var n int64
	// Include pre-upgrade reservations only when user, payer, team and
	// current membership dates agree. Never charge a new team for an old task.
	err := tx.Table("generation_task t").Joins("LEFT JOIN task_usage u ON u.task_id=t.id").
		Joins("JOIN team_member m ON m.id=? AND m.user_id=t.user_id AND m.team_id=t.team_id", u.MemberId).
		Where("t.team_id=? AND t.user_id=? AND t.payer_id=? AND (t.status IN ? OR t.delivery_state = ? OR t.meter_next > 0)", u.TeamId, u.UserId, u.PayerId, []string{TaskStatusPending, TaskStatusRunning}, DeliveryAccounting).
		Where("(u.member_id=? AND u.period=?) OR (u.task_id IS NULL AND t.created_at>=? AND t.created_at>=m.joined_at)", u.MemberId, u.Period, u.Period).
		Select("COALESCE(SUM(t.points_frozen),0)").Scan(&n).Error
	return int(n), err
}

// Only the matching membership in the original period has a live monthly
// counter. Older periods and departed members are retained in task_usage.
func SettleUsage(tx *gorm.DB, t *GenerationTask) (*TaskUsage, error) {
	var u TaskUsage
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("task_id=?", t.Id).Take(&u).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// 原有在途任务的团队额度仍按当月及原成员判断，分成由调用方按旧规则单独处理。
		if t.PayerId > 0 && t.PayerId != t.UserId && t.TeamId > 0 && t.CreatedAt >= MonthStartUnix() {
			var m TeamMember
			if err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id=? AND team_id=? AND joined_at<=?", t.UserId, t.TeamId, t.CreatedAt).Take(&m).Error; err == nil {
				return nil, AddMemberPointsUsedTx(tx, t.UserId, t.PointsFrozen)
			}
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, err
			}
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if u.SettledAt != 0 || u.TeamId != t.TeamId || u.PayerId != t.PayerId || u.UserId != t.UserId || u.SkillId != t.SkillId || t.PointsFrozen > u.Frozen || t.PointsFrozen < 0 {
		return nil, ErrTaskStatus
	}
	u.SettledAt = common.GetTimestamp()
	u.Settled = t.PointsFrozen
	if u.MemberId > 0 && u.PayerId != u.UserId && u.Period == MonthStartUnix() {
		var member TeamMember
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", u.MemberId).Take(&member).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
		if u.CanChargeMember(t, &member, MonthStartUnix()) {
			if err = AddMemberPointsUsedTx(tx, u.UserId, u.Settled); err != nil {
				return nil, err
			}
		}
	}
	if err := settleSkillShare(tx, t, &u); err != nil {
		return nil, err
	}
	return &u, tx.Model(&u).Updates(map[string]any{"settled": u.Settled, "share": u.Share, "settled_at": u.SettledAt}).Error
}

// 仅处理升级前已预扣、此次才成功且没有 task_usage 的旧任务。调用方已锁定并成功推进任务状态。
// 沿用旧版完成时的公开状态和比例，不补历史快照，也不对已完成任务追账。
func SettleLegacySkill(tx *gorm.DB, t *GenerationTask, defaultRate float64) (*TaskUsage, error) {
	if t.SkillId <= 0 || t.PointsFrozen <= 0 {
		return nil, nil
	}
	if t.SkillPins != "" {
		return nil, ErrTaskStatus
	}
	var s Skill
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", t.SkillId).Take(&s).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !s.PublicVisible() || s.UserId <= 0 || s.UserId == t.UserId || s.UserId == t.PayerId {
		return nil, nil
	}
	rate := s.RevenueShare
	if rate <= 0 {
		rate = defaultRate
	}
	if rate <= 0 || rate > 1 {
		return nil, nil
	}
	u := &TaskUsage{TaskId: t.Id, UserId: t.UserId, SkillId: t.SkillId, AuthorId: s.UserId, Rate: rate, Settled: t.PointsFrozen, SettledAt: common.GetTimestamp()}
	return u, settleSkillShare(tx, t, u)
}

func settleSkillShare(tx *gorm.DB, t *GenerationTask, u *TaskUsage) error {
	if u.AuthorId > 0 && u.SkillId > 0 {
		u.Share = int(float64(u.Settled) * u.Rate)
	}
	if u.Share > 0 {
		b := &PromoterBill{UserId: u.AuthorId, BizType: PromoterBillTypeSkillRevenue, Amount: float64(u.Share), FromUserId: u.UserId, SourceNo: t.TaskNo, SourceAmount: float64(u.Settled), Rate: u.Rate, RefType: PromoterBillRefTypeTask, RefId: t.Id, Status: PromoterBillStatusValid, CreatedAt: u.SettledAt, Remark: "技能调用分成"}
		if err := tx.Create(b).Error; err != nil {
			return err
		}
		if err := tx.Unscoped().Model(&Skill{}).Where("id=? AND user_id=?", u.SkillId, u.AuthorId).Updates(map[string]any{"calls_total": gorm.Expr("calls_total + 1"), "revenue_total": gorm.Expr("revenue_total + ?", u.Share)}).Error; err != nil {
			return err
		}
	}
	return nil
}
