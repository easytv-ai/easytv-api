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

// ReleaseCanvasGraphs 这些画布已经删掉：图上的抽帧、裁切、蒙版没有别处再用就进回收站。
// 必须在画布行已经软删或物理删掉之后调用，否则引用检查还会看见这张图。
func ReleaseCanvasGraphs(rows []model.CanvasGraph) {
	byOwner := map[int][]int{}
	for _, row := range rows {
		if row.UserId <= 0 || row.Graph == "" {
			continue
		}
		seen := map[int]struct{}{}
		for _, id := range byOwner[row.UserId] {
			seen[id] = struct{}{}
		}
		for id := range GraphAssetIds(row.Graph) {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			byOwner[row.UserId] = append(byOwner[row.UserId], id)
		}
	}
	for owner, ids := range byOwner {
		ReleaseMediaAssets(owner, ids)
	}
}

// RestoreCanvasGraphs 项目或画布从回收站回来：把当时清掉、还在回收站里的加工文件一并恢复。
func RestoreCanvasGraphs(rows []model.CanvasGraph) {
	ids := map[int]struct{}{}
	owners := make([]int, 0, len(rows))
	for _, row := range rows {
		owners = append(owners, row.UserId)
		for id := range GraphAssetIds(row.Graph) {
			ids[id] = struct{}{}
		}
	}
	reviveMedia(owners, ids)
}

// ReviveGraphMedia 画布保存或从版本历史恢复之后：图上又出现、但已经在回收站里的加工文件恢复回来。
// 删节点后撤销、另一个标签页用旧图保存、恢复旧版本，都会让节点回来而文件还躺在回收站
// （加工文件在回收站列表里不显示，30 天后就被清掉，用户发现不了）。
func ReviveGraphMedia(ownerUserId int, graph string) {
	reviveMedia([]int{ownerUserId}, GraphAssetIds(graph))
}

// ReviveTaskInputMedia 任务要用的输入里有已进回收站的加工文件（上一条成功任务用完被清掉的首帧适配图、蒙版）：
// 重拍沿用旧输入，先恢复回来再提交。
func ReviveTaskInputMedia(taskUserId, canvasId int, inputsJSON string) {
	ids := map[int]struct{}{}
	for _, id := range taskInputAssetIds(inputsJSON) {
		ids[id] = struct{}{}
	}
	owners := []int{taskUserId}
	if owner := canvasOwnerId(canvasId, taskUserId); owner != taskUserId {
		owners = append(owners, owner)
	}
	reviveMedia(owners, ids)
}

// reviveMedia 把 ids 里已进回收站的加工文件恢复。ids 来自画布 JSON 或任务输入，不可信：
// 只恢复属于 owners（画布作者 / 任务提交人）或其团队空间的。
func reviveMedia(owners []int, ids map[int]struct{}) {
	if len(ids) == 0 || model.DB == nil {
		return
	}
	list := make([]int, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	if len(list) > mediaGCBatchMax {
		list = list[:mediaGCBatchMax]
	}
	var assets []*model.Asset
	if err := model.DB.Unscoped().Where("id IN ? AND source = ? AND deleted_at IS NOT NULL", list, model.AssetSourceMedia).Find(&assets).Error; err != nil || len(assets) == 0 {
		return
	}
	scopes := map[int]mediaScope{}
	for _, owner := range owners {
		if _, ok := scopes[owner]; !ok && owner > 0 {
			scopes[owner] = mediaScopeOf(owner)
		}
	}
	for _, a := range assets {
		for _, scope := range scopes {
			if scope.owns(a) {
				_ = model.RestoreAsset(a.UserId, a.TeamId, a.Id)
				break
			}
		}
	}
}

// mediaGCBatchMax 一次清理 / 恢复最多看多少个资产 id。正常画布到不了这个数，超出的留给下次保存。
const mediaGCBatchMax = 500

// mediaScope 一张画布有权处置哪些加工文件：画布作者自己的，以及作者所在团队空间里的（协作者在这张图上传的蒙版、裁切）。
type mediaScope struct {
	userId int
	teamId int
}

func mediaScopeOf(ownerUserId int) mediaScope {
	return mediaScope{userId: ownerUserId, teamId: TeamIdOf(ownerUserId)}
}

func (s mediaScope) owns(a *model.Asset) bool {
	if a == nil || s.userId <= 0 {
		return false
	}
	if a.UserId == s.userId {
		return true
	}
	return s.teamId > 0 && a.TeamId == s.teamId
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

// ReleaseMediaAssets 只处理 source=media，且只处理 ownerUserId（画布作者）自己或其团队空间里的。还在画布 / 主体 / 作品上，或还有未成功的任务要用，就留下。
func ReleaseMediaAssets(ownerUserId int, ids []int) {
	if len(ids) == 0 {
		return
	}
	if ownerUserId <= 0 {
		return
	}
	if len(ids) > mediaGCBatchMax {
		ids = ids[:mediaGCBatchMax]
	}
	var list []*model.Asset
	if err := model.DB.Where("id IN ? AND source = ?", ids, model.AssetSourceMedia).Find(&list).Error; err != nil {
		return
	}
	// ids 来自画布 JSON 或任务输入，都是用户可写的：别人的加工文件写进来也不动
	scope := mediaScopeOf(ownerUserId)
	for _, a := range list {
		if !scope.owns(a) {
			continue
		}
		if mediaStillUsed(ownerUserId, a) {
			continue
		}
		_ = model.DeleteUserAsset(a.UserId, a.TeamId, a.Id)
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
