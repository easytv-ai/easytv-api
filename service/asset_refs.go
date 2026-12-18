package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"easytv-api/model"
)

// 资产引用（API.md 14.1）：删除素材前告诉用户它在哪些画布节点、主体、作品、成片时间线里被用着。
// 按可读范围先粗筛，再解析 JSON 精确确认。此处只展示位置，不决定能否回收。

const assetRefsLimit = 20

// AssetRef 一处引用。
type AssetRef struct {
	Type    string   `json:"type"` // canvas / subject / work / timeline
	Id      int      `json:"id"`
	Name    string   `json:"name"`
	NodeIds []string `json:"node_ids,omitempty"`
}

// FindAssetRefs 列出引用该资产的地方（最多 20 处）。teamId 由 TeamSpace 校验，调用方先检查资产归属。
func FindAssetRefs(userId, teamId, assetId int) ([]AssetRef, error) {
	refs := []AssetRef{}
	if userId <= 0 || assetId <= 0 {
		return refs, nil
	}
	needle := fmt.Sprintf("%%:%d%%", assetId)

	var canvases []*model.Canvas
	// 与 CanvasAccess 一致，按项目当前归属判断队友画布，不能按画布作者是否在团队里判断。
	canvasesQuery := model.DB.Select("id, name, graph")
	if teamId > 0 {
		projects := model.DB.Model(&model.Project{}).Select("id").Where("team_id = ?", teamId)
		canvasesQuery = canvasesQuery.Where("(user_id = ? OR project_id IN (?))", userId, projects)
	} else {
		canvasesQuery = canvasesQuery.Where("user_id = ?", userId)
	}
	if err := canvasesQuery.Where("graph LIKE ?", needle).Limit(200).Find(&canvases).Error; err != nil {
		return nil, err
	}
	for _, cv := range canvases {
		var g struct {
			Nodes []struct {
				Id   string         `json:"id"`
				Data map[string]any `json:"data"`
			} `json:"nodes"`
		}
		if json.Unmarshal([]byte(cv.Graph), &g) != nil {
			continue
		}
		var nodeIds []string
		for _, n := range g.Nodes {
			if jsonReferencesAsset(n.Data, assetId) {
				nodeIds = append(nodeIds, n.Id)
			}
		}
		if len(nodeIds) > 0 {
			refs = append(refs, AssetRef{Type: "canvas", Id: cv.Id, Name: cv.Name, NodeIds: nodeIds})
		}
	}

	var subjects []*model.Subject
	subjectsQuery := model.DB.Select("id, name, refs, cover_asset_id, looks, voice_asset_id").Where("team_id = ?", teamId)
	if teamId == 0 {
		subjectsQuery = subjectsQuery.Where("user_id = ?", userId)
	}
	if err := subjectsQuery.Where("(cover_asset_id = ? OR voice_asset_id = ? OR refs LIKE ? OR looks LIKE ?)", assetId, assetId, needle, needle).
		Limit(100).Find(&subjects).Error; err != nil {
		return nil, err
	}
	for _, s := range subjects {
		used := s.CoverAssetId == assetId || s.VoiceAssetId == assetId
		images := s.ParseRefs()
		for _, look := range s.Variants() {
			images = append(images, look.Refs...)
		}
		for _, r := range images {
			if r.AssetId == assetId {
				used = true
			}
		}
		if used {
			refs = append(refs, AssetRef{Type: "subject", Id: s.Id, Name: s.Name})
		}
	}

	var works []*model.Work
	if err := model.DB.Select("id, title").Where("user_id = ? AND asset_id = ?", userId, assetId).Limit(20).Find(&works).Error; err != nil {
		return nil, err
	}
	for _, w := range works {
		refs = append(refs, AssetRef{Type: "work", Id: w.Id, Name: w.Title})
	}

	var timelines []*model.CanvasTimeline
	if err := model.DB.Select("canvas_id, data").Where("user_id = ? AND data LIKE ?", userId, needle).Limit(50).Find(&timelines).Error; err != nil {
		return nil, err
	}
	for _, row := range timelines {
		var tl model.Timeline
		if json.Unmarshal([]byte(row.Data), &tl) != nil {
			continue
		}
		if tl.BgmAssetId == assetId {
			refs = append(refs, AssetRef{Type: "timeline", Id: row.CanvasId})
			continue
		}
		for _, c := range tl.Clips {
			if c.AssetId == assetId {
				refs = append(refs, AssetRef{Type: "timeline", Id: row.CanvasId, NodeIds: []string{c.NodeId}})
				break
			}
		}
	}
	if len(refs) > assetRefsLimit {
		refs = refs[:assetRefsLimit]
	}
	return refs, nil
}

// jsonReferencesAsset 递归判断节点数据里是否有键（assetId / asset_id / *AssetId）等于该资产 id。
func jsonReferencesAsset(v any, assetId int) bool {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if k == "assetId" || k == "asset_id" || strings.HasSuffix(k, "AssetId") {
				if toInt(child) == assetId {
					return true
				}
				continue
			}
			if jsonReferencesAsset(child, assetId) {
				return true
			}
		}
	case []any:
		for _, child := range x {
			if jsonReferencesAsset(child, assetId) {
				return true
			}
		}
	}
	return false
}

// AssetRefsSummary 一句话概括引用（删除确认用）。
func AssetRefsSummary(refs []AssetRef) string {
	counts := map[string]int{}
	for _, r := range refs {
		counts[r.Type]++
	}
	parts := []string{}
	for _, k := range []struct{ key, label string }{{"canvas", "张画布"}, {"subject", "个主体"}, {"work", "个作品"}, {"timeline", "条成片时间线"}} {
		if counts[k.key] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[k.key], k.label))
		}
	}
	return "该素材正在被 " + strings.Join(parts, "、") + " 使用"
}
