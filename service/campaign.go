package service

import (
	"errors"
	"fmt"
	"strings"

	"easytv-api/common"
	"easytv-api/model"
	"easytv-api/setting"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 活动：投稿、审核、结算发奖。

// EnterCampaign 用已发布的作品投稿。
func EnterCampaign(userId, workId, campaignId int, resubmitToken string) (*model.CampaignEntry, error) {
	c, err := model.GetCampaignById(campaignId)
	if err != nil {
		return nil, errors.New("活动不存在")
	}
	now := common.GetTimestamp()
	if c.EffectiveStatus(now) != model.CampaignStatusActive || (c.StartsAt > 0 && now < c.StartsAt) {
		return nil, errors.New("活动不在投稿期")
	}
	w, err := model.GetUserWork(userId, workId)
	if err != nil {
		return nil, errors.New("作品不存在")
	}
	if w.Status != model.WorkStatusPublished {
		return nil, errors.New("只有已发布的作品可以投稿")
	}
	e := &model.CampaignEntry{WorkPublication: model.PublicationOf(w), CampaignId: campaignId, WorkId: workId, UserId: userId, Status: model.CampaignEntryPending, LikesSnapshot: w.LikeCount}
	if err := e.Submit(resubmitToken); err != nil {
		var stale *model.CampaignResubmitRequired
		if errors.As(err, &stale) || errors.Is(err, model.ErrCampaignAlreadyEntered) {
			return nil, err
		}
		if errors.Is(err, model.ErrPublicationChanged) || errors.Is(err, model.ErrNotFound) {
			return nil, model.ErrPublicationChanged
		}
		if strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return nil, errors.New("这个作品已经投过这个活动")
		}
		return nil, errors.New("投稿保存失败，请重试")
	}
	Track(userId, "campaign_enter", map[string]any{"campaign_id": campaignId, "work_id": workId})
	return e, nil
}

// SettleCampaign 在一次事务里锁定活动和仍有效的作品，排名与奖励同成同败。
// 成功提交后才通知获奖者，重复请求不会发放第二次。
func SettleCampaign(id int) (int, error) {
	var campaign model.Campaign
	var winners []model.CampaignEntry
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id=?", id).First(&campaign).Error; err != nil {
			return err
		}
		now := common.GetTimestamp()
		if campaign.Status == model.CampaignStatusSettled {
			return errors.New("活动已发过奖")
		}
		if campaign.EffectiveStatus(now) != model.CampaignStatusEnded {
			return errors.New("活动还没结束")
		}
		entries, err := model.CampaignSettlementEntries(tx, id)
		if err != nil {
			return err
		}
		prizes := campaign.ParsePrizes()
		for i := range entries {
			entry := &entries[i]
			if entry.Rank > 0 {
				return errors.New("发现已有名次的投稿，请核对历史结算")
			}
			entry.Rank = i + 1
			for _, p := range prizes {
				if entry.Rank >= p.RankFrom && entry.Rank <= p.RankTo {
					entry.PrizePoints, entry.PrizeDays = p.Points, p.MemberDays
					break
				}
			}
			result := tx.Model(&model.CampaignEntry{}).Where("id=? AND status=? AND COALESCE(revision,0)=? AND COALESCE(`rank`,0)=0", entry.Id, model.CampaignEntryApproved, entry.Revision).Updates(map[string]any{
				"rank": entry.Rank, "prize_points": entry.PrizePoints, "prize_days": entry.PrizeDays, "likes_snapshot": entry.LikesSnapshot,
			})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return model.ErrPublicationChanged
			}
			if entry.PrizePoints > 0 {
				reason := fmt.Sprintf("活动「%s」第 %d 名奖励", truncate(campaign.Title, 30), entry.Rank)
				if _, err := model.GrantPoints(tx, entry.UserId, model.LotSourceGift, entry.PrizePoints, now+90*86400, 0, 0, model.PointLogGrant, model.PointsBizSystem, setting.GrowthReasonCampaign, reason, 0); err != nil {
					return err
				}
			}
			if entry.PrizeDays > 0 {
				if err := grantMemberDays(tx, entry.UserId, entry.PrizeDays, ""); err != nil {
					return err
				}
			}
			if entry.PrizePoints > 0 || entry.PrizeDays > 0 {
				winners = append(winners, *entry)
			}
		}
		result := tx.Model(&model.Campaign{}).Where("id=? AND status=?", id, campaign.Status).Updates(map[string]any{"status": model.CampaignStatusSettled, "updated_at": now})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return model.ErrPublicationChanged
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	model.ResetCampaignPromoCache()
	for _, e := range winners {
		model.PushNotification(e.UserId, model.NotificationTypeSystem, "活动获奖", fmt.Sprintf("你在「%s」中获得第 %d 名，奖励已发放", campaign.Title, e.Rank), "/watch/"+itoa(e.WorkId))
	}
	return len(winners), nil
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }
