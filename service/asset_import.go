package service

import (
	"context"
	"errors"
	"time"

	"easytv-api/model"
	"gorm.io/gorm"
)

// 跨空间素材引入（API.md 36.1）：粘贴的节点带着别的空间的资产 id，把它们复制一行到当前空间。
// 团队空间可以直接引用个人素材：复制一行记录（同一文件地址）而不是放宽归属校验，
// 这样队友也能拿它生成，列表 / 额度 / 删除的口径都不用改。

const assetImportMax = 200

const (
	AssetImportSame    = "same"
	AssetImportCopied  = "copied"
	AssetImportMissing = "missing"
)

type AssetImportItem struct {
	From   int    `json:"from"`
	To     int    `json:"to"`
	Status string `json:"status"`
}

type AssetImportResult struct {
	Items   []AssetImportItem `json:"items"`
	Copied  int               `json:"copied"`
	Missing int               `json:"missing"`
}

// assetImportDecision 纯函数：一个资产对（userId, teamId 当前空间；memberTeamId 用户所在团队）该怎么处理。
//   - same：已在当前空间可用（个人空间：自己的 team_id=0 资产；团队空间：该团队的资产）
//   - copy：自己的个人素材进入当前团队，或当前团队素材进入个人空间
//   - missing：已删除 / 无权
func assetImportDecision(a *model.Asset, userId, teamId, memberTeamId int) string {
	if a != nil && a.SourceRemoveReason == "expired" {
		return AssetImportMissing
	}
	if a == nil || a.DeletedAt.Valid || userId <= 0 || teamId < 0 ||
		(teamId > 0 && teamId != memberTeamId) || (a.TeamId > 0 && a.TeamId != memberTeamId) {
		return AssetImportMissing
	}
	if teamId > 0 {
		if a.TeamId == teamId {
			return AssetImportSame
		}
	} else if a.UserId == userId && a.TeamId == 0 {
		return AssetImportSame
	}
	if a.UserId == userId || (a.TeamId > 0 && a.TeamId == memberTeamId) {
		return "copy"
	}
	return AssetImportMissing
}

// ImportAssets 把一批资产引入当前空间；同一资产在同一空间只复制一次（按 import_from 回查）。
func ImportAssets(userId, teamId int, ids []int) (*AssetImportResult, error) {
	return ImportCanvasAssets(context.Background(), userId, teamId, ids, false, 0)
}

func ImportCanvasAssets(ctx context.Context, userId, teamId int, ids []int, atomic bool, canvas int) (*AssetImportResult, error) {
	if canvas < 0 {
		return nil, model.ErrNotFound
	}
	if len(ids) > assetImportMax {
		return nil, errors.New("一次最多引入 200 个素材")
	}
	res := &AssetImportResult{Items: make([]AssetImportItem, 0, len(ids))}
	unique := make([]int, 0, len(ids))
	seen := map[int]bool{}
	for _, id := range ids {
		if atomic && id <= 0 {
			return nil, model.ErrNotFound
		}
		if id > 0 && !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return res, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := model.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		memberTeamId, err := model.LockAssetImportScope(tx, userId, teamId)
		if err != nil {
			return err
		}
		if canvas > 0 {
			if err := model.LockDraftCanvas(tx, userId, teamId, canvas); err != nil {
				return err
			}
		}
		sources, err := model.LockImportSources(tx, userId, memberTeamId, unique)
		if err != nil {
			return err
		}
		origins := make([]int, 0, len(unique))
		for _, id := range unique {
			a := sources[id]
			decision := assetImportDecision(a, userId, teamId, memberTeamId)
			if atomic && (decision == AssetImportMissing || a.IsAuxiliary() || a.Url == "") {
				res.Items = append(res.Items, AssetImportItem{From: id, Status: AssetImportMissing})
				res.Missing++
			} else if decision == "copy" {
				origins = append(origins, importOrigin(a))
			}
		}
		if res.Missing > 0 {
			return nil
		}
		existing, err := model.ImportedAssetIds(tx, userId, teamId, origins)
		if err != nil {
			return err
		}
		var reused []int
		for _, id := range unique {
			a := sources[id]
			item := AssetImportItem{From: id, Status: assetImportDecision(a, userId, teamId, memberTeamId)}
			switch item.Status {
			case AssetImportSame:
				item.To = id
				if a.SourceRemovedAt > 0 {
					reused = append(reused, id)
				}
			case "copy":
				from := importOrigin(a)
				if copyId := existing[from]; copyId != 0 {
					item.To, item.Status = copyId, AssetImportSame
					break
				}
				copyRow := a.NewImportCopy(userId, teamId, from)
				copyRow.TaskId = a.TaskId // 沿用粘贴引入的来源记录，项目复制不带任务。
				if err := copyRow.InsertTx(tx); err != nil {
					return err
				}
				existing[from] = copyRow.Id
				res.Copied++
				item.To, item.Status = copyRow.Id, AssetImportCopied
			default:
				res.Missing++
			}
			res.Items = append(res.Items, item)
		}
		if err := model.HoldRemovedSources(tx, reused); err != nil || canvas == 0 {
			return err
		}
		targets := make([]int, 0, len(res.Items))
		for _, item := range res.Items {
			if item.To > 0 {
				targets = append(targets, item.To)
			}
		}
		return model.HoldLockedDraftAssets(tx, canvas, targets)
	})
	if errors.Is(err, model.ErrNotTeamMember) {
		return nil, model.ErrNotTeamMember
	}
	if err != nil {
		return nil, errors.New("引入素材失败，请稍后重试")
	}
	return res, nil
}

func importOrigin(a *model.Asset) int {
	if a.ImportFrom > 0 {
		return a.ImportFrom
	}
	return a.Id
}
