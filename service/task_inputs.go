package service

import (
	"encoding/json"
	"errors"
	"strings"

	"easytv-api/model"
)

// DecodeTaskInputs 旧任务允许空串、null 和空数组。错误的 JSON 不可只取
// 已解析的前几项，重试也不能在丢失参考图时退化成无图生成。
func DecodeTaskInputs(raw string) ([]BatchInput, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var inputs []BatchInput
	if err := json.Unmarshal([]byte(raw), &inputs); err != nil {
		return nil, errors.New("任务输入素材格式异常，请重新选择素材")
	}
	for _, in := range inputs {
		if in.AssetId <= 0 {
			return nil, errors.New("任务缺少输入素材，请重新选择素材")
		}
	}
	return inputs, nil
}

func prepareTaskInputs(task *model.GenerationTask) error {
	inputs, err := DecodeTaskInputs(task.Inputs)
	if err != nil || len(inputs) == 0 {
		return err
	}
	// 旧的自动回收机制可能清走首帧适配图或蒙版。仅按既有权限恢复加工文件，
	// 普通素材不自动恢复。恢复失败或不可读取时不入队，不产生扣费。
	unavailable := errors.New("任务输入素材已不可用，请恢复或重新选择素材")
	if !queueScopeAvailable(task.UserId, task.TeamId) {
		return unavailable
	}
	ids := make([]int, 0, len(inputs))
	for _, in := range inputs {
		ids = append(ids, in.AssetId)
	}
	var rows []*model.Asset
	if err := model.DB.Unscoped().Select("id", "user_id", "team_id", "type", "url", "storage_key", "source", "purpose", "library_category", "deleted_at").Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return unavailable
	}
	found := map[int]bool{}
	var recoverable []*model.Asset
	for _, a := range rows {
		if strings.TrimSpace(a.Url) == "" && strings.TrimSpace(a.StorageKey) == "" {
			return unavailable
		}
		if a.DeletedAt.Valid {
			if !a.IsTemporaryMedia() || !inputAssetOwnerInScope(a, task.UserId, task.TeamId) {
				return unavailable
			}
			recoverable = append(recoverable, a)
		} else if !inputAssetInScope(a, task.UserId, task.TeamId) && !sharedSubjectInput(task, a) {
			return unavailable
		}
		found[a.Id] = true
	}
	for _, id := range ids {
		if !found[id] {
			return unavailable
		}
	}
	for _, a := range recoverable {
		if err := restoreTemporaryMedia(a); err != nil {
			return unavailable
		}
	}
	return nil
}

// 队列中保存的 team_id 不是永久授权。领取、重试和实际提交时重新核实，
// 不根据上传者现在加入的团队推断资产归属。
func queueScopeAvailable(userId, teamId int) bool {
	return userId > 0 && (teamId == 0 || teamId > 0 && TeamIdOf(userId) == teamId)
}

func inputAssetInScope(a *model.Asset, userId, teamId int) bool {
	return a != nil && !a.DeletedAt.Valid && inputAssetOwnerInScope(a, userId, teamId)
}

func inputAssetOwnerInScope(a *model.Asset, userId, teamId int) bool {
	return a.TeamId == 0 && a.UserId == userId || teamId > 0 && a.TeamId == teamId
}

func queuedMediaAsset(j *model.MediaJob, id int) (*model.Asset, error) {
	if !queueScopeAvailable(j.UserId, j.TeamId) {
		return nil, model.ErrNotFound
	}
	return ResolveOwnedAsset(j.UserId, j.TeamId, id)
}

// 老版共享主体可能引用作者的个人素材，仅认可仍在当前团队共享的真实关联。
// 不把用户可改的画布 JSON、同队身份或历史快照作为个人素材的授权依据。
func sharedSubjectInput(task *model.GenerationTask, a *model.Asset) bool {
	if task.TeamId <= 0 || a.TeamId != 0 || a.UserId <= 0 || (a.Type != model.AssetTypeImage && a.Type != model.AssetTypeAudio) {
		return false
	}
	var subjects []model.Subject
	// 按作者和当前共享范围限定候选，最终按解析后的精确 ID 核验。
	if err := model.DB.Select("id", "refs", "looks", "cover_asset_id", "cover_url", "voice_asset_id", "voice_url").
		Where("team_id = ? AND user_id = ? AND shared = 1", task.TeamId, a.UserId).
		Find(&subjects).Error; err != nil {
		return false
	}
	for _, s := range subjects {
		if subjectReferencesInput(&s, a) {
			return true
		}
	}
	return false
}

func subjectReferencesInput(s *model.Subject, a *model.Asset) bool {
	match := func(id int, url string) bool { return a.Id > 0 && id == a.Id && (url == "" || url == a.Url) }
	if a.Type == model.AssetTypeAudio {
		return match(s.VoiceAssetId, s.VoiceUrl)
	}
	if a.Type != model.AssetTypeImage {
		return false
	}
	if match(s.CoverAssetId, s.CoverUrl) {
		return true
	}
	var refs []model.SubjectRef
	if s.Refs != "" && json.Unmarshal([]byte(s.Refs), &refs) != nil {
		return false
	}
	var looks []model.SubjectLook
	if len(s.Looks) > 0 && json.Unmarshal(s.Looks, &looks) != nil {
		return false
	}
	for _, look := range looks {
		refs = append(refs, look.Refs...)
	}
	for _, r := range refs {
		if match(r.AssetId, r.Url) {
			return true
		}
	}
	return false
}
