package model

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrTaskSkillChanged = errors.New("技能版本或使用权限已变化，请重新选择技能后生成")

// 旧数据中作者退出后可能仍有 shared=1，不能仅凭过期的共享标记授权。
func (s *Skill) SharedInTeam(tx *gorm.DB, teamId int) bool {
	if s == nil || s.Shared != 1 || s.UserId <= 0 || teamId <= 0 || s.TeamId != teamId {
		return false
	}
	var members int64
	return tx.Model(&TeamMember{}).Where("team_id = ? AND user_id = ?", teamId, s.UserId).Count(&members).Error == nil && members == 1
}

// 团队权限取任务的实际空间，调用方已校验请求人的成员身份。
func (s *Skill) CanUse(tx *gorm.DB, userId, teamId int) bool {
	return s != nil && userId > 0 && (s.PublicVisible() || s.UserId == userId || s.SharedInTeam(tx, teamId))
}

// 旧版、官方及团队私有技能可能没有版本号，仍要比对实际注入的内容。
// 审核中的新草稿、收藏数等变化不影响当前线上版本。
type taskSkillPin struct {
	Id      int
	Version int
	Digest  string
}

func skillPin(s *Skill) taskSkillPin {
	data, _ := json.Marshal([]any{s.UserId, s.PublicVisible(), s.RevenueShare, s.Title, s.Prompt, s.Guide, s.OutputFormat})
	return taskSkillPin{s.Id, s.PublishedVersionId, fmt.Sprintf("%x", sha256.Sum256(data))}
}

func TaskSkillPins(skills ...*Skill) string {
	if len(skills) == 0 {
		return ""
	}
	pins := make([]taskSkillPin, 0, len(skills))
	for _, s := range skills {
		pins = append(pins, skillPin(s))
	}
	sort.Slice(pins, func(i, j int) bool { return pins[i].Id < pins[j].Id })
	raw, _ := json.Marshal(pins)
	return string(raw)
}

// 扣费前检查所有已注入的指令，并返回参与分成的主技能。重试沿用原始指纹。
func (t *GenerationTask) CheckSkills(tx *gorm.DB, lock bool) (*Skill, error) {
	var pins []taskSkillPin
	if t.SkillPins != "" {
		if json.Unmarshal([]byte(t.SkillPins), &pins) != nil || len(pins) == 0 || len(pins) > 8 {
			return nil, ErrTaskSkillChanged
		}
	} else if t.SkillId > 0 {
		// 升级前任务没有指纹，不能把旧任务的提示词匹配到后来批准的新版本。
		pins = []taskSkillPin{{Id: t.SkillId}}
	}
	var primary *Skill
	for _, pin := range pins {
		var s Skill
		q := tx.Where("id = ?", pin.Id)
		if lock {
			q = q.Clauses(clause.Locking{Strength: "UPDATE"})
		}
		if err := q.Take(&s).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, ErrTaskSkillChanged
			}
			return nil, err
		}
		if !s.CanUse(tx, t.UserId, t.TeamId) || (t.SkillPins != "" && skillPin(&s) != pin) ||
			(t.SkillPins == "" && s.PublishedVersionId > 0) {
			return nil, ErrTaskSkillChanged
		}
		if s.Id == t.SkillId {
			primary = &s
		}
	}
	if t.SkillId > 0 && primary == nil {
		return nil, ErrTaskSkillChanged
	}
	return primary, nil
}
