package model

import (
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"easytv-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// WorkPublication 用于活动投稿、创作伙伴投稿和从作品推荐的轮播。
// NULL 表示旧关联未固定版本；明确的 0 表示投稿时是尚无快照的旧作品。
// 即使旧作品没有快照，后续直接替换视频、封面也不能沿用原推荐。
type WorkPublication struct {
	WorkSnapshotId *int   `json:"work_snapshot_id,omitempty" gorm:"default:null"`
	WorkMediaHash  string `json:"-" gorm:"type:char(64);default:null"`
}

func PublicationOf(w *Work) WorkPublication {
	id := w.SnapshotId
	return WorkPublication{WorkSnapshotId: &id, WorkMediaHash: digest(strconv.Itoa(w.AssetId) + "\x00" + w.VideoUrl + "\x00" + w.CoverUrl)}
}

func (p WorkPublication) Matches(w *Work) bool {
	if w == nil {
		return false
	}
	if p.WorkSnapshotId == nil {
		return true
	}
	return *p.WorkSnapshotId == w.SnapshotId && p.WorkMediaHash == PublicationOf(w).WorkMediaHash
}

// 先按关联版本过滤再做总数、排序和分页。alias 和 prefix 仅由本包常量传入。
func publicationSQL(alias, prefix string) string {
	return "(" + prefix + "work_snapshot_id IS NULL OR (" + prefix + "work_snapshot_id = COALESCE(" + alias + ".snapshot_id,0) AND " +
		prefix + "work_media_hash = SHA2(CONCAT(COALESCE(" + alias + ".asset_id,0),CHAR(0),COALESCE(" + alias + ".video_url,''),CHAR(0),COALESCE(" + alias + ".cover_url,'')),256)))"
}

func publishedReferences(tx *gorm.DB, prefix string) *gorm.DB {
	return tx.Model(&Work{}).Select("id").Where("status = ?", WorkStatusPublished).Where(publicationSQL("work", prefix))
}

var ErrPublicationChanged = errors.New("关联作品已下架或内容版本已变化，请刷新后重试")

var bannerWatchPath = regexp.MustCompile(`^/(?:[a-zA-Z]{2}(?:-[a-zA-Z]{2})?/)?watch/([0-9]+)/?$`)

// 只识别站内作品路由，不把外链中恰好同名的路径当成本地作品。
func bannerLinkWork(raw string) int {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.IsAbs() || u.Host != "" {
		return 0
	}
	m := bannerWatchPath.FindStringSubmatch(u.Path)
	if len(m) == 0 {
		return 0
	}
	id, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return id
}

func lockPublicationWork(tx *gorm.DB, id int) (*Work, error) {
	var w Work
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id,user_id,status,snapshot_id,asset_id,cover_url,video_url").
		Where("id = ?", id).First(&w).Error; err != nil {
		return nil, wrapNotFound(err)
	}
	return &w, nil
}

// 作品推荐保留原片依赖。运营另改跳转目标时，链接也单独绑定当时的版本。
func (b *Banner) insertPublication(tx *gorm.DB) error {
	var source *Work
	var err error
	if b.SourceWorkId > 0 {
		source, err = lockPublicationWork(tx, b.SourceWorkId)
		if err != nil {
			return err
		}
		if source.Status != WorkStatusPublished || !b.WorkPublication.Matches(source) {
			return ErrPublicationChanged
		}
		b.WorkPublication = PublicationOf(source)
	}
	b.LinkWorkId = bannerLinkWork(b.LinkUrl)
	if b.LinkWorkId > 0 {
		dest := source
		if dest == nil || dest.Id != b.LinkWorkId {
			dest, err = lockPublicationWork(tx, b.LinkWorkId)
			if err != nil {
				return err
			}
		}
		p := PublicationOf(dest)
		b.LinkWorkSnapshotId, b.LinkWorkMediaHash = p.WorkSnapshotId, p.WorkMediaHash
	}
	return tx.Create(b).Error
}

func updateLinkedBanner(id int, fields map[string]any, link string) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var b Banner
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id,link_url,link_work_id").Where("id = ? AND placement = ?", id, BannerHome).First(&b).Error; err != nil {
			return wrapNotFound(err)
		}
		next := bannerLinkWork(link)
		// 原样回传链接或只改查询参数不能替换运营最初选中的作品版本。
		if next != bannerLinkWork(b.LinkUrl) {
			fields["link_work_id"], fields["link_work_snapshot_id"], fields["link_work_media_hash"] = next, nil, nil
			if next > 0 {
				w, err := lockPublicationWork(tx, next)
				if err != nil {
					return err
				}
				p := PublicationOf(w)
				fields["link_work_snapshot_id"], fields["link_work_media_hash"] = *p.WorkSnapshotId, p.WorkMediaHash
			}
		}
		return updateOne(tx.Model(&Banner{}).Where("id = ? AND placement = ?", id, BannerHome), fields)
	})
}

// ApproveUgcWithBanner 原站外积分审核与创建推荐共用一次提交，审核失败不发奖励。
// 权限仍由管理端路由校验，旧投稿也要确认推荐的是作者本人的公开作品。
func ApproveUgcWithBanner(u *UgcSubmission, fields map[string]any) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var w Work
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND user_id = ? AND status = ?", u.WorkId, u.UserId, WorkStatusPublished).First(&w).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrPublicationChanged
			}
			return err
		}
		if !u.WorkPublication.Matches(&w) {
			return ErrPublicationChanged
		}
		if err := updateOne(tx.Model(&UgcSubmission{}).Where("id = ? AND status = ?", u.Id, UgcStatusPending), fields); err != nil {
			return err
		}
		now := common.GetTimestamp()
		b := Banner{SourceWorkId: w.Id, WorkPublication: PublicationOf(&w), Title: w.Title, Subtitle: "来自创作伙伴计划", Tag: "创作伙伴", CoverUrl: w.CoverUrl, VideoUrl: w.PlaybackVideoURL(),
			LinkUrl: "/watch/" + strconv.Itoa(w.Id), Cta: "立即观看", Status: ContentStatusOn, CreatedAt: now, UpdatedAt: now}
		b.LinkWorkId, b.LinkWorkSnapshotId, b.LinkWorkMediaHash = w.Id, b.WorkSnapshotId, b.WorkMediaHash
		return tx.Create(&b).Error
	})
}
