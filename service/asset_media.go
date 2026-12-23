package service

import (
	"encoding/json"
	"errors"
	"strings"

	"easytv-api/model"
)

// ResolveAssetMedia resolves new links from the current space. For old clients
// we accept an exact, unambiguous owned URL. Existing, unchanged links need
// not be reselected just to edit a title.
func ResolveAssetMedia(userId, teamId int, selectedID *int, kind string, url *string) (*string, error) {
	assetId := *selectedID
	invalid := errors.New("素材不可用或不属于当前空间，请重新选择")
	if assetId < 0 || userId <= 0 {
		return nil, invalid
	}
	raw := ""
	if url != nil {
		raw = strings.TrimSpace(*url)
	}
	if assetId == 0 && raw == "" {
		return url, nil
	}
	var rows []model.Asset
	q := model.DB.Where("team_id = ? AND type = ?", teamId, kind)
	if teamId == 0 {
		q = q.Where("user_id = ?", userId)
	}
	if assetId > 0 {
		q = q.Where("id = ?", assetId)
	} else {
		q = q.Where("BINARY url = ?", raw)
	}
	if err := q.Limit(2).Find(&rows).Error; err != nil {
		return nil, errors.New("素材校验失败，请稍后重试")
	}
	if len(rows) != 1 || rows[0].Url == "" || raw != "" && raw != rows[0].Url {
		return nil, invalid
	}
	*selectedID = rows[0].Id
	return &rows[0].Url, nil
}

// Historical records may predate file IDs. Validate new submissions against
// the original author's library, not the reviewing admin's space.
func ValidateSkillMedia(s *model.Skill) error {
	return ValidateSkillSubmission(s, nil)
}

// 送审时只允许复用同一技能当前线上版的原绑定，不能借旧版本引入新的回收站素材。
func ValidateSkillSubmission(s, live *model.Skill) error {
	if s == nil || (strings.TrimSpace(s.CoverUrl) == "" && strings.TrimSpace(s.VideoUrl) == "") {
		return errors.New("上架前请上传封面")
	}
	type media struct {
		url, kind string
		id        int
	}
	items := []media{{s.CoverUrl, model.AssetTypeImage, s.CoverAssetId}, {s.VideoUrl, model.AssetTypeVideo, s.VideoAssetId}}
	var examples, published []model.SkillExampleAsset
	sameLive := live != nil && live.Id == s.Id && live.UserId == s.UserId && live.PublicVisible()
	if s.ExampleAssets != "" {
		if json.Unmarshal([]byte(s.ExampleAssets), &examples) != nil || len(examples) > SkillExampleAssetMax {
			return errors.New("示例图格式无效")
		}
		if sameLive && live.ExampleAssets != "" && json.Unmarshal([]byte(live.ExampleAssets), &published) != nil {
			return errors.New("无法核对已发布的示例图")
		}
		for _, example := range examples {
			if example.Id < 0 || strings.TrimSpace(example.URL) == "" {
				return errors.New("示例图无效，请重新选择")
			}
			items = append(items, media{example.URL, model.AssetTypeImage, example.Id})
		}
	}
	for idx, item := range items {
		if item.url == "" {
			continue
		}
		var rows []model.Asset
		q := model.DB.Where("type = ? AND BINARY url = ?", item.kind, item.url)
		if item.id > 0 {
			q = q.Where("id = ?", item.id)
		} else {
			q = q.Where("user_id = ?", s.UserId)
		}
		// A pending submission retains its exact original binding during
		// trash, including legacy URL-only submissions by this author.
		reuse := sameLive &&
			((idx == 0 && live.CoverUrl == item.url && live.CoverAssetId == item.id) ||
				(idx == 1 && live.VideoUrl == item.url && live.VideoAssetId == item.id))
		if idx >= 2 {
			for _, old := range published {
				if old.Id == item.id && old.URL == item.url {
					reuse = true
					break
				}
			}
		}
		if s.ReviewStatus == model.SkillReviewPending || reuse {
			q = q.Unscoped()
		}
		if err := q.Limit(2).Find(&rows).Error; err != nil {
			return errors.New("技能媒体校验失败，请稍后重试")
		}
		if len(rows) == 0 || (rows[0].TeamId == 0 && rows[0].UserId != s.UserId) ||
			(rows[0].TeamId > 0 && rows[0].TeamId != TeamIdOf(s.UserId)) {
			return errors.New("技能素材已失效或无法确认来源，请重新选择")
		}
		if len(rows) > 1 {
			return errors.New("技能素材来源不明确，请重新选择")
		}
		items[idx].id = rows[0].Id
	}
	// 只补到本次送审或旧待审的临时对象。校验全部通过后，由审核事务固化版本。
	if s.PendingVersionId == 0 {
		s.CoverAssetId, s.VideoAssetId = items[0].id, items[1].id
	}
	return nil
}
