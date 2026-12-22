package model

import (
	"errors"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type projectCopyAccess struct {
	TeamId          int
	AssetCopyPolicy string
	AllowAssetCopy  bool
	Role            string
}

func (a *projectCopyAccess) load(read *gorm.DB, author int) error {
	err := read.Model(&TeamMember{}).
		Select("team_member.team_id, team.asset_copy_policy, team_member.allow_asset_copy, team_member.role").
		Joins("JOIN team ON team.id = team_member.team_id").Where("team_member.user_id = ?", author).Take(a).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	return err
}

func (a projectCopyAccess) allowed(source int) bool {
	return source > 0 && a.TeamId == source && canCopyTeamAssets(a.AssetCopyPolicy, a.Role, a.AllowAssetCopy)
}

// 仅引入当前画布、时间线和封面实际使用的作者项目资产。目标空间已有的
// 有效副本直接复用。与常规引入相同，不重新计费，不复制任务和存储密钥。
func (s *projectMoveScan) importCurrent(tx *gorm.DB, projectID int) (map[int]int, error) {
	ids := moveIDs(s.copySources)
	if len(ids) == 0 {
		return map[int]int{}, nil
	}
	p := s.project
	assets, err := LockImportSources(tx, p.UserId, p.TeamId, ids)
	if err != nil {
		return nil, err
	}
	existing, err := ImportedAssetIds(tx, p.UserId, s.target, ids)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		a := assets[id]
		if a == nil || a.UserId != p.UserId || a.TeamId != p.TeamId || a.ImportFrom != 0 || a.SourceRemoveReason == "expired" ||
			!s.ownsSource(*a) || a.Url == "" {
			return nil, ErrProjectMoveChanged
		}
		if existing[id] > 0 {
			continue
		}
		row := a.NewImportCopy(p.UserId, s.target, a.Id)
		// 仅本次新建的副本归于新项目；目标空间已有的同源副本保留初始来源和收录状态。
		row.ProjectId = projectID
		if err := row.InsertTx(tx); err != nil {
			return nil, err
		}
		existing[id] = row.Id
	}
	return existing, nil
}

func (s *projectMoveScan) copyCurrent(tx *gorm.DB) (int, error) {
	now := common.GetTimestamp()
	p := Project{UserId: s.project.UserId, TeamId: s.target, Name: s.project.Name,
		Status: ProjectStatusNormal, CreatedAt: now, UpdatedAt: now}
	if err := tx.Create(&p).Error; err != nil {
		return 0, err
	}
	remap, err := s.importCurrent(tx, p.Id)
	if err != nil {
		return 0, err
	}
	if s.project.CoverUrl != "" {
		if err := tx.Model(&p).Update("cover_url", s.project.CoverUrl).Error; err != nil {
			return 0, err
		}
	}
	// 只重读核验并锁定过的当前行，不将整批历史 JSON 留在内存。新行按白名单
	// 构造，旧分享、工作流历史、回收站和时间线锁均不随副本传播。
	var rows []Canvas
	err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("project_id = ? AND user_id = ?", s.project.Id, p.UserId).
		FindInBatches(&rows, 32, func(_ *gorm.DB, _ int) error {
			for _, row := range rows {
				if s.copyCanvasHashes[row.Id] != digest(row.Graph) {
					return ErrProjectMoveChanged
				}
				delete(s.copyCanvasHashes, row.Id)
				graph, err := copyProjectDocument(row.Graph, remap)
				if err != nil {
					return err
				}
				cv := Canvas{UserId: p.UserId, ProjectId: p.Id, Name: row.Name, Graph: graph, Version: 1,
					ThumbnailUrl: row.ThumbnailUrl, CreatedAt: now, UpdatedAt: now}
				if err := tx.Create(&cv).Error; err != nil {
					return err
				}
				if t, ok := s.copyTimelines[row.Id]; ok {
					data, err := copyProjectDocument(t.Data, remap)
					if err != nil {
						return err
					}
					line := CanvasTimeline{CanvasId: cv.Id, UserId: p.UserId, Data: data, Version: 1, UpdatedAt: now}
					if err := tx.Create(&line).Error; err != nil {
						return err
					}
				}
			}
			return nil
		}).Error
	if err != nil {
		return 0, err
	}
	if len(s.copyCanvasHashes) != 0 {
		return 0, ErrProjectMoveChanged
	}
	return p.Id, nil
}
