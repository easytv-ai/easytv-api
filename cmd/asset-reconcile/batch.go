package main

import (
	"easytv-api/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Asset rows and existing refs are checked while locked. A run may add evidence,
// never reassign a source, move an owner, revive a grant or curate the library.
func (inv inventory) batch(tx *gorm.DB, ids []int, apply bool, stats *totals) error {
	var rows []model.Asset
	if err := locked(tx.Unscoped(), apply).Where("id IN ?", ids).Order("id").Find(&rows).Error; err != nil {
		return err
	}
	var owners, users []int
	for _, a := range rows {
		users = append(users, a.UserId)
	}
	if err := locked(tx, apply).Model(&model.User{}).Where("id IN ? AND status=1", users).Pluck("id", &owners).Error; err != nil {
		return err
	}
	validUsers := map[int]bool{}
	for _, u := range owners {
		validUsers[u] = true
	}
	var prior []model.StorageFileRef
	if err := locked(tx, apply).Where("owner_type='asset' AND owner_id IN ?", ids).Find(&prior).Error; err != nil {
		return err
	}
	before := map[int]map[string]model.StorageFileRef{}
	for _, r := range prior {
		if before[r.OwnerId] == nil {
			before[r.OwnerId] = map[string]model.StorageFileRef{}
		}
		before[r.OwnerId][r.Slot] = r
	}
	type plan struct {
		asset           model.Asset
		original, cover model.StorageFile
	}
	var plans []plan
	var files []model.StorageFile
	for _, a := range rows {
		if !validUsers[a.UserId] {
			stats.MissingOwner++
			continue
		}
		if a.FileId > 0 && (a.CoverUrl == "" || a.CoverFileId > 0) {
			stats.AlreadyBound++
			continue
		}
		key := a.StorageKey
		if a.Source == model.AssetSourceImport {
			if a.ImportFrom <= 0 || a.TeamId <= 0 || a.DeletedAt.Valid {
				stats.Unverified++
				continue
			}
			var origin model.Asset
			if err := locked(tx, apply).Where("id=? AND user_id=? AND team_id=0", a.ImportFrom, a.UserId).Limit(1).Find(&origin).Error; err != nil {
				return err
			}
			var grants []model.AssetGrant
			if err := locked(tx, apply).Where("asset_id=?", a.Id).Find(&grants).Error; err != nil {
				return err
			}
			if len(grants) > 0 || origin.Id == 0 || origin.Url != a.Url || origin.CoverUrl != a.CoverUrl || origin.Source == model.AssetSourceImport || origin.IsAuxiliary() || origin.IsProjectMedia() {
				stats.Unverified++
				continue
			}
			key = origin.StorageKey
		} else if a.ImportFrom != 0 {
			stats.Unverified++
			continue
		}
		if a.TeamId != 0 {
			var team model.Team
			if err := locked(tx, apply).Where("id=? AND owner_id=?", a.TeamId, a.UserId).Limit(1).Find(&team).Error; err != nil {
				return err
			}
			var member model.TeamMember
			if err := locked(tx, apply).Where("team_id=? AND user_id=?", a.TeamId, a.UserId).Limit(1).Find(&member).Error; err != nil {
				return err
			}
			if team.Id == 0 || member.UserId == 0 {
				stats.Unverified++
				continue
			}
		}
		main, ok := inv.match(a.Url, key)
		if !ok || key == "" || a.Size < 0 || a.Size > 0 && a.Size != main.Size {
			stats.Unverified++
			continue
		}
		var cover model.StorageFile
		if a.CoverUrl != "" {
			cover, ok = inv.match(a.CoverUrl, "")
			if !ok {
				stats.Unverified++
				continue
			}
			files = append(files, cover)
		}
		if a.CoverFileId > 0 && a.CoverUrl == "" {
			return conflict
		}
		files = append(files, main)
		plans = append(plans, plan{a, main, cover})
		stats.Eligible++
		if a.Source == model.AssetSourceImport {
			stats.Imports++
		} else if a.Size == 0 {
			stats.SizeFilled++
		}
	}
	registered, err := register(tx, files, apply)
	if err != nil || !apply {
		return err
	}
	var refs []model.StorageFileRef
	var changes []model.StorageChange
	for _, p := range plans {
		a := p.asset
		main, cover := registered[p.original.ObjectIdentity], registered[p.cover.ObjectIdentity]
		if main.Id <= 0 || a.FileId != 0 && a.FileId != main.Id || a.CoverFileId != 0 && a.CoverFileId != cover.Id {
			return conflict
		}
		for slot, f := range map[string]model.StorageFile{"original": main, "cover": cover} {
			if f.Id == 0 {
				continue
			}
			if r, ok := before[a.Id][slot]; ok && (!r.Active || r.AssetId > 0 || r.URLHash != f.URLHash || r.FileId != 0 && r.FileId != f.Id) {
				return conflict
			}
			refs = append(refs, model.StorageFileRef{OwnerType: "asset", OwnerId: a.Id, Slot: slot, FileId: f.Id, URLHash: f.URLHash, Active: true})
		}
		fields := map[string]any{"file_id": main.Id}
		if cover.Id > 0 {
			fields["cover_file_id"] = cover.Id
		}
		if a.Source == model.AssetSourceImport {
			grant := model.AssetGrant{AssetId: a.Id, FromAssetId: a.ImportFrom, UserId: a.UserId, TeamId: a.TeamId, Purpose: "import", Active: true}
			if err := tx.Create(&grant).Error; err != nil {
				return err
			}
		} else if a.Size == 0 {
			fields["size"] = main.Size
		}
		// Explicitly write the verified edges below, without a second URL-based inference.
		result := tx.Session(&gorm.Session{SkipHooks: true}).Table("asset").Where("id=?", a.Id).Updates(fields)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return conflict
		}
		changes = append(changes, model.StorageChange{OwnerType: "asset", OwnerId: a.Id, TeamId: &a.TeamId, Action: "reconcile"})
	}
	if len(refs) == 0 {
		return nil
	}
	if err := tx.Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"file_id", "updated_at"})}).Create(&refs).Error; err != nil {
		return err
	}
	return tx.Create(&changes).Error
}
