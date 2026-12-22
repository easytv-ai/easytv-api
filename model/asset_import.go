package model

import (
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// NewImportCopy 仅用于已通过来源、成员和目标空间检查的资产。收录分类属于
// 当前空间，不随文件复制。source 固定为 import，另用 purpose 保留隐藏属性。
// 目标已有副本时直接复用该行，不重写其分类、用途或旧记录。
func (a *Asset) NewImportCopy(userID, teamID, origin int) *Asset {
	copy := &Asset{
		UserId: userID, TeamId: teamID, Type: a.Type, Name: a.Name, Url: a.Url, CoverUrl: a.CoverUrl,
		Mime: a.Mime, Width: a.Width, Height: a.Height, Duration: a.Duration,
		Source: AssetSourceImport, ImportFrom: origin, FileId: a.FileId, CoverFileId: a.CoverFileId,
	}
	switch {
	case a.IsAuxiliary():
		copy.Purpose = AssetPurposeAuxiliary
	case a.IsProjectMedia():
		copy.Purpose = AssetPurposeProject
	}
	return copy
}

// LockAssetImportScope 导入目标以整个团队或个人为单位。团队目标先锁团队，
// 保证两个成员同时从同源副本引入时也只生成一行。个人目标只有当前成员
// 才能从团队复制，锁住成员记录同时防止退出和导入交错。
func LockAssetImportScope(tx *gorm.DB, userId, teamId int) (int, error) {
	if userId <= 0 || teamId < 0 {
		return 0, ErrNotTeamMember
	}
	lock := clause.Locking{Strength: "UPDATE"}
	if teamId > 0 {
		var team Team
		if err := tx.Clauses(lock).Select("id").Where("id = ?", teamId).Take(&team).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return 0, ErrNotTeamMember
			}
			return 0, err
		}
		member, err := LockTeamMembership(tx, teamId, userId)
		if err != nil {
			return 0, err
		}
		return member.TeamId, nil
	}
	var access struct {
		TeamId          int
		AssetCopyPolicy string
		AllowAssetCopy  bool
		Role            string
	}
	err := tx.Model(&TeamMember{}).Clauses(lock).
		Select("team_member.team_id, team.asset_copy_policy, team_member.allow_asset_copy, team_member.role").
		Joins("JOIN team ON team.id=team_member.team_id").Where("team_member.user_id = ?", userId).Take(&access).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !canCopyTeamAssets(access.AssetCopyPolicy, access.Role, access.AllowAssetCopy) {
		return 0, nil
	}
	return access.TeamId, nil
}

func canCopyTeamAssets(policy, role string, allowed bool) bool {
	switch policy {
	case "", "allow":
		return true // 老团队仍采用原有引入策略
	case "approved":
		return allowed || role == TeamRoleOwner
	default:
		return false
	}
}

// SetAssetCopyPolicy 成员授权绑定本次加入记录，退出再加入不继承旧授权。
func SetAssetCopyPolicy(owner, teamID int, revision int64, policy string, members []int) error {
	if owner <= 0 || teamID <= 0 || revision < 0 || (policy != "internal" && policy != "allow" && policy != "approved") {
		return ErrNotFound
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		updated := tx.Model(&Team{}).Where("id=? AND owner_id=? AND COALESCE(copy_revision,0)=?", teamID, owner, revision).
			Updates(map[string]any{"asset_copy_policy": policy, "copy_revision": revision + 1})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrNotFound
		}
		target := tx.Model(&TeamMember{}).Where("team_id=? AND role=?", teamID, TeamRoleMember).Session(&gorm.Session{})
		if err := target.Update("allow_asset_copy", false).Error; err != nil {
			return err
		}
		if policy == "approved" && len(members) > 0 {
			result := target.Where("id IN ?", members).Update("allow_asset_copy", true)
			if result.Error != nil {
				return result.Error
			}
			if int(result.RowsAffected) != len(members) {
				return ErrNotFound
			}
		}
		return nil
	})
}

func LockImportSources(tx *gorm.DB, userId, memberTeamId int, ids []int) (map[int]*Asset, error) {
	q := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id IN ?", ids)
	if memberTeamId > 0 {
		q = q.Where("((user_id = ? AND team_id = 0) OR team_id = ?)", userId, memberTeamId)
	} else {
		q = q.Where("user_id = ? AND team_id = 0", userId)
	}
	var rows []*Asset
	if err := q.Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	byID := make(map[int]*Asset, len(rows))
	for _, a := range rows {
		byID[a.Id] = a
	}
	return byID, nil
}

// ImportedAssetIds 在目标锁内回查历史副本，包括未登记文件 ID 的历史数据。
// 旧库若已有多份，沿用最早一份可用副本，既不重写也不撤销其它记录。
func ImportedAssetIds(tx *gorm.DB, userId, teamId int, origins []int) (map[int]int, error) {
	existing := make(map[int]int, len(origins))
	if len(origins) == 0 {
		return existing, nil
	}
	query := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id", "import_from", "source_removed_at").
		Where("source = ? AND import_from IN ? AND team_id = ? AND COALESCE(source_remove_reason, '') <> 'expired'", AssetSourceImport, origins, teamId)
	if teamId == 0 {
		query = query.Where("user_id = ?", userId)
	}
	var rows []Asset
	if err := query.Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	var reused []int
	for _, row := range rows {
		if existing[row.ImportFrom] == 0 {
			existing[row.ImportFrom] = row.Id
			if row.SourceRemovedAt > 0 {
				reused = append(reused, row.Id)
			}
		}
	}
	return existing, HoldRemovedSources(tx, reused)
}
