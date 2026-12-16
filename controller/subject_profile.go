package controller

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"easytv-api/common"
	"easytv-api/model"
	"github.com/gin-gonic/gin"
)

type subjectProfileInput struct {
	Folder       *string              `json:"folder"`
	Tags         *[]string            `json:"tags"`
	Looks        *[]model.SubjectLook `json:"looks"`
	VoiceAssetId *int                 `json:"voice_asset_id"`
}

// 更新时只返回指定字段，保留修改前的主体供版本快照使用。
func (p subjectProfileInput) applyProfile(s *model.Subject, kind string) (map[string]any, error) {
	profile := s.SubjectProfile
	fields := map[string]any{}
	if p.Folder != nil {
		profile.Folder = trimLimit(*p.Folder, 50)
		fields["folder"] = profile.Folder
	}
	if p.Tags != nil {
		tags := []string{}
		seen := map[string]bool{}
		for _, tag := range *p.Tags {
			tag = strings.TrimSpace(tag)
			if tag == "" || seen[tag] {
				continue
			}
			if len(tags) >= 10 || utf8.RuneCountInString(tag) > 20 {
				return nil, errors.New("最多 10 个标签，每个不超过 20 个字")
			}
			tags = append(tags, tag)
			seen[tag] = true
		}
		profile.Tags, _ = json.Marshal(tags)
		fields["tags"] = string(profile.Tags)
	}
	if p.Looks != nil {
		if len(*p.Looks) > 12 {
			return nil, errors.New("最多添加 12 个造型")
		}
		looks := []model.SubjectLook{}
		seen := map[string]bool{}
		for _, variant := range *p.Looks {
			variant.Name = trimLimit(variant.Name, 30)
			if variant.Name == "" || seen[variant.Name] {
				return nil, errors.New("造型名称不可为空或重复")
			}
			seen[variant.Name] = true
			variant.Look = trimLimit(variant.Look, 1000)
			refs, err := subjectImages(s, subjectPayload{Refs: &variant.Refs})
			if err != nil {
				return nil, err
			}
			variant.Refs = refs
			looks = append(looks, variant)
		}
		profile.Looks, _ = json.Marshal(looks)
		fields["looks"] = string(profile.Looks)
	}
	if p.VoiceAssetId != nil || kind != model.SubjectKindCharacter && s.VoiceAssetId != 0 {
		profile.VoiceAssetId, profile.VoiceUrl = 0, ""
		if kind == model.SubjectKindCharacter && p.VoiceAssetId != nil && *p.VoiceAssetId != 0 {
			asset, err := model.GetUserAsset(s.UserId, *p.VoiceAssetId)
			if err != nil || asset.TeamId != s.TeamId || asset.Type != model.AssetTypeAudio {
				return nil, errors.New("请选择当前空间内自己拥有的可用音频")
			}
			profile.VoiceAssetId, profile.VoiceUrl = asset.Id, asset.Url
		}
		fields["voice_asset_id"], fields["voice_url"] = profile.VoiceAssetId, profile.VoiceUrl
	}
	if s.Id == 0 {
		s.SubjectProfile = profile
	}
	return fields, nil
}

func SubjectFilters(c *gin.Context) {
	folders, tags, err := model.SubjectFilters(c.GetInt("id"), teamIdOf(c))
	if err != nil {
		respondModelError(c, err, "查询失败")
		return
	}
	common.ApiSuccess(c, gin.H{"folders": folders, "tags": tags})
}

func SetSubjectFavorite(c *gin.Context) {
	var req struct {
		Favorited *bool `json:"favorited"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil || req.Favorited == nil {
		common.ApiErrorMsg(c, "无效的参数")
		return
	}
	if err := model.SetSubjectFavorite(c.GetInt("id"), teamIdOf(c), paramInt(c, "id"), *req.Favorited); err != nil {
		respondModelError(c, err, "收藏失败")
		return
	}
	common.ApiSuccess(c, gin.H{"favorited": *req.Favorited})
}
