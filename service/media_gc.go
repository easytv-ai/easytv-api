package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"easytv-api/model"
)

// GraphAssetIds 从画布 JSON 里收集节点引用的资产 id（assetId / asset_id / *AssetId）。
func GraphAssetIds(graph string) map[int]struct{} {
	out := map[int]struct{}{}
	if graph == "" {
		return out
	}
	var root any
	if json.Unmarshal([]byte(graph), &root) != nil {
		return out
	}
	collectAssetIds(root, out)
	return out
}

// RemovedGraphAssetIds 旧图里有、新图里没有的资产 id。
func RemovedGraphAssetIds(oldGraph, newGraph string) []int {
	oldIds := GraphAssetIds(oldGraph)
	newIds := GraphAssetIds(newGraph)
	out := make([]int, 0)
	for id := range oldIds {
		if _, keep := newIds[id]; !keep {
			out = append(out, id)
		}
	}
	return out
}

func collectAssetIds(v any, out map[int]struct{}) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if k == "assetId" || k == "asset_id" || strings.HasSuffix(k, "AssetId") {
				if id := toInt(child); id > 0 {
					out[id] = struct{}{}
				}
				continue
			}
			collectAssetIds(child, out)
		}
	case []any:
		for _, child := range x {
			collectAssetIds(child, out)
		}
	}
}

// ReleaseDroppedMedia 画布保存后：从这张图上拿掉的加工文件，没有别处再用就进回收站。
func ReleaseDroppedMedia(ownerUserId int, oldGraph, newGraph string) {
	ReleaseMediaAssets(ownerUserId, RemovedGraphAssetIds(oldGraph, newGraph))
}

// ReleaseTaskInputMedia 生成成功后：这次用掉的蒙版、临时片段，没有摆在画布上就进回收站。
// 失败或已取消的任务不在这里清，重试还要读原文件。
func ReleaseTaskInputMedia(taskUserId, canvasId int, inputsJSON string) {
	ReleaseMediaAssets(canvasOwnerId(canvasId, taskUserId), taskInputAssetIds(inputsJSON))
}

func canvasOwnerId(canvasId, fallback int) int {
	if canvasId <= 0 {
		return fallback
	}
	var owner int
	model.DB.Model(&model.Canvas{}).Select("user_id").Where("id = ?", canvasId).Scan(&owner)
	if owner <= 0 {
		return fallback
	}
	return owner
}

func taskInputAssetIds(inputsJSON string) []int {
	var inputs []struct {
		AssetId int `json:"asset_id"`
	}
	if json.Unmarshal([]byte(inputsJSON), &inputs) != nil {
		return nil
	}
	out := make([]int, 0, len(inputs))
	for _, in := range inputs {
		if in.AssetId > 0 {
			out = append(out, in.AssetId)
		}
	}
	return out
}

// ReleaseMediaAssets 只处理 source=media。还在画布 / 主体 / 作品上，或还有未成功的任务要用，就留下。
func ReleaseMediaAssets(ownerUserId int, ids []int) {
	if len(ids) == 0 {
		return
	}
	var list []*model.Asset
	if err := model.DB.Where("id IN ? AND source = ?", ids, model.AssetSourceMedia).Find(&list).Error; err != nil {
		return
	}
	for _, a := range list {
		if mediaStillUsed(ownerUserId, a) {
			continue
		}
		_ = model.DeleteUserAsset(a.UserId, a.Id)
	}
}

func mediaStillUsed(ownerUserId int, a *model.Asset) bool {
	if len(FindAssetRefs(a.UserId, a.Id)) > 0 {
		return true
	}
	if ownerUserId > 0 && ownerUserId != a.UserId && len(FindAssetRefs(ownerUserId, a.Id)) > 0 {
		return true
	}
	if mediaTaskBlocks(a.UserId, a.Id) {
		return true
	}
	if ownerUserId > 0 && ownerUserId != a.UserId && mediaTaskBlocks(ownerUserId, a.Id) {
		return true
	}
	return false
}

// mediaTaskBlocks 进行中、失败、已取消的任务还指着这个文件（失败的可以重试）。
func mediaTaskBlocks(userId, assetId int) bool {
	if userId <= 0 || assetId <= 0 {
		return false
	}
	var n int64
	// 结尾必须是逗号或右括号，避免 12 匹配到 120
	model.DB.Model(&model.GenerationTask{}).
		Where("user_id = ? AND status IN ? AND (inputs LIKE ? OR inputs LIKE ? OR inputs LIKE ? OR inputs LIKE ?)",
			userId,
			[]string{model.TaskStatusPending, model.TaskStatusRunning, model.TaskStatusFailed, model.TaskStatusCancelled},
			fmt.Sprintf("%%asset_id\":%d,%%", assetId),
			fmt.Sprintf("%%asset_id\":%d}%%", assetId),
			fmt.Sprintf("%%asset_id\": %d,%%", assetId),
			fmt.Sprintf("%%asset_id\": %d}%%", assetId)).
		Count(&n)
	return n > 0
}
