package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"easytv-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Campaign 活动：投稿墙 + 榜单 + 按名次发奖。
type Campaign struct {
	Id           int            `json:"id"`
	Title        string         `json:"title" gorm:"type:varchar(100)"`
	Slug         string         `json:"slug" gorm:"type:varchar(60);uniqueIndex"`
	BannerUrl    string         `json:"banner_url" gorm:"type:varchar(1000);default:''"`
	Rules        string         `json:"rules" gorm:"type:text"`
	Tag          string         `json:"tag" gorm:"type:varchar(50);default:''"`
	StartsAt     int64          `json:"starts_at" gorm:"bigint;default:0"`
	EndsAt       int64          `json:"ends_at" gorm:"bigint;default:0"`
	Status       int            `json:"status" gorm:"index;default:0;comment:0 草稿 1 进行中 2 已结束 3 已发奖"`
	Prizes       string         `json:"-" gorm:"type:text;comment:[{rank_from,rank_to,points,member_days}]"`
	ModelPromo   string         `json:"model_promo" gorm:"type:text"`
	EntriesCount int            `json:"entries_count" gorm:"default:0"`
	CreatedAt    int64          `json:"created_at" gorm:"bigint"`
	UpdatedAt    int64          `json:"updated_at" gorm:"bigint"`
	DeletedAt    gorm.DeletedAt `json:"-" gorm:"index"`

	PrizesView      json.RawMessage     `json:"prizes" gorm:"-"`
	ModelPromoItems []CampaignPromoItem `json:"model_promo_items,omitempty" gorm:"-"`
	MyEntry         *CampaignEntry      `json:"my_entry,omitempty" gorm:"-"`
}

func (Campaign) TableName() string { return "campaign" }

const (
	CampaignStatusDraft   = 0
	CampaignStatusActive  = 1
	CampaignStatusEnded   = 2
	CampaignStatusSettled = 3

	CampaignEntryPending  = 0
	CampaignEntryApproved = 1
	CampaignEntryRejected = 2
)

type CampaignPrize struct {
	RankFrom   int `json:"rank_from"`
	RankTo     int `json:"rank_to"`
	Points     int `json:"points"`
	MemberDays int `json:"member_days"`
}

// CampaignEntry 投稿。
type CampaignEntry struct {
	WorkPublication
	Revision      int   `json:"revision" gorm:"default:null"`
	Invalid       bool  `json:"invalid" gorm:"-"`
	Id            int   `json:"id"`
	CampaignId    int   `json:"campaign_id" gorm:"uniqueIndex:idx_campaign_work,priority:1"`
	WorkId        int   `json:"work_id" gorm:"uniqueIndex:idx_campaign_work,priority:2"`
	UserId        int   `json:"user_id" gorm:"index"`
	Status        int   `json:"status" gorm:"index;default:0;comment:0 待审 1 通过 2 驳回"`
	LikesSnapshot int   `json:"likes_snapshot" gorm:"default:0"`
	Rank          int   `json:"rank" gorm:"default:0"`
	PrizePoints   int   `json:"prize_points" gorm:"default:0"`
	PrizeDays     int   `json:"prize_days" gorm:"default:0"`
	CreatedAt     int64 `json:"created_at" gorm:"bigint"`

	Work *Work       `json:"work,omitempty" gorm:"-"`
	User *WorkAuthor `json:"user,omitempty" gorm:"-"`
}

func (CampaignEntry) TableName() string { return "campaign_entry" }

func (c *Campaign) FillView() {
	if c.Prizes == "" {
		c.PrizesView = json.RawMessage("[]")
	} else {
		c.PrizesView = json.RawMessage(c.Prizes)
	}
	c.ModelPromoItems = ParseCampaignModelPromo(c.ModelPromo)
}

func (c *Campaign) ParsePrizes() []CampaignPrize {
	var list []CampaignPrize
	_ = json.Unmarshal([]byte(c.Prizes), &list)
	return list
}

// EffectiveStatus 按时间推导展示状态：草稿、已结束、已发奖按存的状态；进行中的到期后算已结束。
func (c *Campaign) EffectiveStatus(now int64) int {
	if c.Status == CampaignStatusDraft || c.Status == CampaignStatusEnded || c.Status == CampaignStatusSettled {
		return c.Status
	}
	if c.EndsAt > 0 && now >= c.EndsAt {
		return CampaignStatusEnded
	}
	return CampaignStatusActive
}

func (c *Campaign) Insert() error {
	now := common.GetTimestamp()
	c.CreatedAt, c.UpdatedAt = now, now
	return DB.Create(c).Error
}

func GetCampaignById(id int) (*Campaign, error) {
	c := &Campaign{}
	if err := DB.Where("id = ?", id).First(c).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	c.FillView()
	return c, nil
}

func GetCampaignBySlug(slug string) (*Campaign, error) {
	c := &Campaign{}
	if err := DB.Where("slug = ?", slug).First(c).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	c.FillView()
	return c, nil
}

// GetPublicCampaigns 进行中（按开始时间）+ 最近 3 个已结束 / 已发奖。
func GetPublicCampaigns() ([]*Campaign, error) {
	now := common.GetTimestamp()
	var active, ended []*Campaign
	if err := DB.Where("status = ? AND (ends_at = 0 OR ends_at > ?)", CampaignStatusActive, now).Order("starts_at desc").Find(&active).Error; err != nil {
		return nil, err
	}
	DB.Where("status IN ? OR (status = ? AND ends_at > 0 AND ends_at <= ?)", []int{CampaignStatusEnded, CampaignStatusSettled}, CampaignStatusActive, now).
		Order("ends_at desc").Limit(3).Find(&ended)
	list := append(active, ended...)
	for _, c := range list {
		c.FillView()
	}
	return list, nil
}

func GetCampaigns(keyword string, status *int, pageInfo *common.PageInfo) (list []*Campaign, total int64, err error) {
	q := DB.Model(&Campaign{})
	if kw := strings.TrimSpace(keyword); kw != "" {
		like := "%" + kw + "%"
		q = q.Where("(title LIKE ? OR slug LIKE ? OR tag LIKE ?)", like, like, like)
	}
	if status != nil {
		q = q.Where("status = ?", *status)
	}
	if err = q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err = q.Order("id desc").Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	for _, c := range list {
		c.FillView()
	}
	return list, total, err
}

func UpdateCampaignFields(id int, fields map[string]any) error {
	fields["updated_at"] = common.GetTimestamp()
	return updateOne(DB.Model(&Campaign{}).Where("id = ?", id), fields)
}

func DeleteCampaign(id int) error {
	return DB.Where("id = ?", id).Delete(&Campaign{}).Error
}

// ---- 投稿 ----

// CampaignResubmitRequired 只有作者确认同一条失效投稿和当前作品版本后才能重新送审。
type CampaignResubmitRequired struct{ Token string }

var ErrCampaignAlreadyEntered = errors.New("这个作品已经投过这个活动")

func (*CampaignResubmitRequired) Error() string {
	return "原投稿的作品版本已变更，请确认以当前版本重新投稿"
}

func (e *CampaignEntry) Insert() error { return e.Submit("") }

func (e *CampaignEntry) Submit(resubmitToken string) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		w, err := lockPublicationWork(tx, e.WorkId)
		if err != nil {
			return err
		}
		if w.UserId != e.UserId || w.Status != WorkStatusPublished || !e.WorkPublication.Matches(w) {
			return ErrPublicationChanged
		}
		e.WorkPublication = PublicationOf(w)
		e.CreatedAt = common.GetTimestamp()
		var campaign Campaign
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id,status,starts_at,ends_at").Where("id=?", e.CampaignId).First(&campaign).Error; err != nil {
			return err
		}
		now := common.GetTimestamp()
		if campaign.EffectiveStatus(now) != CampaignStatusActive || campaign.StartsAt > now {
			return ErrPublicationChanged
		}
		var prior CampaignEntry
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("campaign_id=? AND work_id=?", e.CampaignId, e.WorkId).First(&prior).Error
		if err == nil {
			if prior.UserId != w.UserId || prior.Rank > 0 {
				return ErrPublicationChanged
			}
			if prior.Matches(w) {
				return ErrCampaignAlreadyEntered
			}
			token := digest(fmt.Sprintf("%d.%d.%d.%s", prior.Id, prior.Revision, w.SnapshotId, e.WorkMediaHash))
			if resubmitToken == "" {
				return &CampaignResubmitRequired{Token: token}
			}
			if resubmitToken != token {
				return ErrPublicationChanged
			}
			e.Id, e.Status, e.Revision = prior.Id, CampaignEntryPending, prior.Revision+1
			return updateOne(tx.Model(&CampaignEntry{}).Where("id=? AND COALESCE(revision,0)=?", prior.Id, prior.Revision), map[string]any{
				"work_snapshot_id": w.SnapshotId, "work_media_hash": e.WorkMediaHash, "revision": e.Revision, "created_at": now, "status": e.Status,
				"likes_snapshot": e.LikesSnapshot, "rank": 0, "prize_points": 0, "prize_days": 0,
			})
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if resubmitToken != "" {
			return ErrPublicationChanged
		}
		if err := tx.Create(e).Error; err != nil {
			return err
		}
		return updateOne(tx.Model(&Campaign{}).Where("id = ?", e.CampaignId), map[string]any{"entries_count": gorm.Expr("entries_count + 1")})
	})
}

func GetCampaignEntryById(id int) (*CampaignEntry, error) {
	e := &CampaignEntry{}
	if err := DB.Where("id = ?", id).First(e).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	return e, nil
}

func GetUserCampaignEntry(campaignId, userId int) *CampaignEntry {
	e := &CampaignEntry{}
	if err := DB.Where("campaign_id = ? AND user_id = ?", campaignId, userId).Order("created_at desc, id desc").First(e).Error; err != nil {
		return nil
	}
	// 个人状态只返回是否失效，不把作品详情拼进此响应。
	var w Work
	err := DB.Select("id,user_id,status,snapshot_id,asset_id,video_url,cover_url").Where("id=?", e.WorkId).First(&w).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	e.Invalid = !e.activeFor(&w)
	return e
}

// GetCampaignEntries 投稿列表；sort=likes 按作品当前点赞排序（已发奖后按 rank）。
func GetCampaignEntries(campaignId int, status *int, sort string, pageInfo *common.PageInfo) (list []*CampaignEntry, total int64, err error) {
	return getCampaignEntries(campaignId, status, sort, pageInfo, false)
}

// GetPublicCampaignEntries 隐藏下架和版本失效的作品。后台仍保留原始投稿记录。
func GetPublicCampaignEntries(campaignId int, sort string, pageInfo *common.PageInfo) ([]*CampaignEntry, int64, error) {
	approved := CampaignEntryApproved
	return getCampaignEntries(campaignId, &approved, sort, pageInfo, true)
}

func getCampaignEntries(campaignId int, status *int, sort string, pageInfo *common.PageInfo, public bool) (list []*CampaignEntry, total int64, err error) {
	q := DB.Model(&CampaignEntry{}).Where("campaign_id = ?", campaignId)
	if public {
		q = q.Where("work_id IN (?)", publishedReferences(DB, "campaign_entry.").Where("user_id = campaign_entry.user_id"))
	}
	if status != nil {
		q = q.Where("status = ?", *status)
	}
	if err = q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	order := "id desc"
	switch sort {
	case "likes":
		order = "likes_snapshot desc, id asc"
	case "rank":
		order = "CASE WHEN `rank` > 0 THEN 0 ELSE 1 END, `rank` asc, id asc"
	}
	err = q.Order(order).Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Find(&list).Error
	if err != nil {
		return nil, 0, err
	}
	if err = attachCampaignEntryRefs(list, public); err != nil {
		return nil, 0, err
	}
	if public {
		visible := list[:0]
		for _, e := range list {
			if e.Work != nil {
				visible = append(visible, e)
			}
		}
		list = visible
	}
	return list, total, nil
}

// 填充作品与作者。分页后作品可能已撤回，实际读取内容时再次限定状态。
func attachCampaignEntryRefs(list []*CampaignEntry, public bool) error {
	if len(list) == 0 {
		return nil
	}
	workIds, userIds := []int{}, []int{}
	for _, e := range list {
		workIds = append(workIds, e.WorkId)
		userIds = append(userIds, e.UserId)
	}
	var works []*Work
	q := DB.Where("id IN ?", workIds)
	if public {
		q = q.Where("status = ?", WorkStatusPublished)
	}
	if err := q.Find(&works).Error; err != nil {
		return err
	}
	attachWorkAuthors(works)
	byId := map[int]*Work{}
	for _, w := range works {
		byId[w.Id] = w
	}
	names := GetUserNicknames(userIds)
	for _, e := range list {
		w := byId[e.WorkId]
		e.Invalid = !e.activeFor(w)
		if !e.Invalid {
			e.Work = w
		}
		e.User = &WorkAuthor{Id: e.UserId, Nickname: names[e.UserId]}
	}
	return nil
}

func (e *CampaignEntry) activeFor(w *Work) bool {
	return w != nil && w.Status == WorkStatusPublished && w.UserId == e.UserId && e.Matches(w)
}

func UpdateCampaignEntryFields(id int, fields map[string]any) error {
	return UpdateCampaignEntryRevision(id, 0, fields)
}

func UpdateCampaignEntryRevision(id, revision int, fields map[string]any) error {
	q := DB.Model(&CampaignEntry{}).Where("id = ? AND COALESCE(revision,0)=?", id, revision)
	_, settling := fields["rank"]
	if settling {
		q = q.Where("status=? AND COALESCE(`rank`,0)=0", CampaignEntryApproved)
	}
	if fields["status"] == CampaignEntryApproved || settling {
		q = q.Where("work_id IN (?)", publishedReferences(DB, "campaign_entry.").Where("user_id = campaign_entry.user_id"))
	}
	return updateOne(q, fields)
}

// CampaignSettlementEntries 锁定参赛作品和投稿，先按公开状态、作者和版本过滤再排序。
func CampaignSettlementEntries(tx *gorm.DB, campaignId int) ([]CampaignEntry, error) {
	var entries []CampaignEntry
	err := tx.Model(&CampaignEntry{}).Clauses(clause.Locking{Strength: "UPDATE"}).
		Select("campaign_entry.id, campaign_entry.user_id, campaign_entry.work_id, campaign_entry.revision, campaign_entry.`rank`, w.like_count AS likes_snapshot").
		Joins("JOIN work w ON w.id=campaign_entry.work_id AND w.user_id=campaign_entry.user_id").
		Where("campaign_entry.campaign_id=? AND campaign_entry.status=? AND w.status=? AND w.deleted_at IS NULL", campaignId, CampaignEntryApproved, WorkStatusPublished).
		Where(publicationSQL("w", "campaign_entry.")).
		Order("w.like_count DESC, campaign_entry.id ASC").Limit(100).Find(&entries).Error
	return entries, err
}

// RefreshCampaignLikes 把作品当前点赞数刷进投稿快照。
func RefreshCampaignLikes(campaignId int) error {
	return DB.Exec("UPDATE campaign_entry e JOIN work w ON w.id = e.work_id SET e.likes_snapshot = w.like_count WHERE e.campaign_id = ? AND w.user_id=e.user_id AND w.status=? AND w.deleted_at IS NULL AND "+publicationSQL("w", "e."), campaignId, WorkStatusPublished).Error
}
