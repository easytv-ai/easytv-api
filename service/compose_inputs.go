package service

import (
	"encoding/json"
	"errors"
	"fmt"

	"easytv-api/model"
)

// queuedComposeInputs 已有 ID 的素材按领取作业时的授权重新核验。旧版仅保存
// 片段 URL 时沿用原快照，不靠相同 URL 猜测资产归属。静音 BGM 不需要读取。
func queuedComposeInputs(j *model.ComposeJob) ([]model.ComposeClip, string, error) {
	var clips []model.ComposeClip
	if err := json.Unmarshal([]byte(j.Clips), &clips); err != nil || len(clips) == 0 {
		return nil, "", errors.New("合成镜头数据不完整，请重新提交")
	}
	if !queueScopeAvailable(j.UserId, j.TeamId) {
		return nil, "", errors.New("原任务空间已不可用")
	}
	ids := make([]int, 0, len(clips)*2+1)
	for _, clip := range clips {
		if clip.AssetId > 0 {
			ids = append(ids, clip.AssetId)
		}
		if clip.VoiceAssetId > 0 {
			ids = append(ids, clip.VoiceAssetId)
		}
	}
	useBGM := j.BgmAssetId > 0 && j.BgmVolume != 0
	if useBGM {
		ids = append(ids, j.BgmAssetId)
	}
	assets := map[int]*model.Asset{}
	if len(ids) > 0 {
		var rows []*model.Asset
		if err := model.DB.Select("id", "user_id", "team_id", "type", "url").Where("id IN ?", ids).Find(&rows).Error; err != nil {
			return nil, "", errors.New("核验合成素材失败，请稍后重试")
		}
		for _, a := range rows {
			if inputAssetInScope(a, j.UserId, j.TeamId) {
				assets[a.Id] = a
			}
		}
	}
	resolve := func(id int, kind, raw string) string {
		if id == 0 && isFetchableUrl(raw) {
			return raw
		}
		a := assets[id]
		if a == nil || a.Type != kind || !isFetchableUrl(a.Url) {
			return ""
		}
		return a.Url
	}
	for i := range clips {
		c := &clips[i]
		c.Url = resolve(c.AssetId, model.AssetTypeVideo, c.Url)
		if c.Url == "" {
			return nil, "", fmt.Errorf("镜头 %d 的视频已不可用，请恢复或重新选择素材", i+1)
		}
		if c.VoiceAssetId != 0 || c.VoiceUrl != "" {
			c.VoiceUrl = resolve(c.VoiceAssetId, model.AssetTypeAudio, c.VoiceUrl)
			if c.VoiceUrl == "" {
				return nil, "", fmt.Errorf("镜头 %d 的配音已不可用，请恢复素材或关闭配音", i+1)
			}
		}
	}
	bgm := ""
	if useBGM {
		bgm = resolve(j.BgmAssetId, model.AssetTypeAudio, "")
		if bgm == "" {
			return nil, "", errors.New("背景音乐已不可用，请恢复素材或重新选择配乐")
		}
	}
	return clips, bgm, nil
}
