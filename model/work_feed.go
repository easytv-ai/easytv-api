package model

import (
	"sort"
	"sync"
	"time"

	"easytv-api/common"
	"gorm.io/gorm"
)

// 每 24 个位置预留两个按运营顺序排列的精选和四个低曝光新作。
// 首页最多取 96 部自动作品，探索保留全部候选。位置不足时相互补齐。
const homeAutoLimit = 96

func orderWorks(works []*feedWork, epoch int64) []int {
	var manual, fresh, ranked []*feedWork
	for _, w := range works {
		if w.Featured == 1 {
			manual = append(manual, w)
			continue
		}
		ranked = append(ranked, w)
		if w.New {
			fresh = append(fresh, w)
		}
	}
	newer := func(a, b *feedWork) bool {
		if a.PublishedAt != b.PublishedAt {
			return a.PublishedAt > b.PublishedAt
		}
		return a.Id > b.Id
	}
	sort.Slice(manual, func(i, j int) bool {
		a, b := manual[i], manual[j]
		if a.SortOrder != b.SortOrder {
			return a.SortOrder < b.SortOrder
		}
		return newer(a, b)
	})
	sort.Slice(ranked, func(i, j int) bool {
		a, b := ranked[i], ranked[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		return newer(a, b)
	})
	// 同等曝光的新品轮换，避免只有最后发布的几部得到试推机会。
	rotation := func(id int) uint32 { return uint32(id)*2654435761 + uint32(epoch)*2246822519 }
	sort.Slice(fresh, func(i, j int) bool {
		a, b := fresh[i], fresh[j]
		if a.Impressions != b.Impressions {
			return a.Impressions < b.Impressions
		}
		return rotation(a.Id) < rotation(b.Id)
	})
	used := make(map[int]bool, len(works))
	authors := make(map[int]int)
	order := make([]int, 0, len(works))
	var deferred []*feedWork
	diversify := true
	take := func(pool *[]*feedWork) bool {
		for len(*pool) > 0 {
			w := (*pool)[0]
			*pool = (*pool)[1:]
			if used[w.Id] {
				continue
			}
			used[w.Id] = true
			if diversify && len(order) < 24 && authors[w.UserId] >= 2 && w.Featured != 1 {
				deferred = append(deferred, w)
				continue
			}
			order = append(order, w.Id)
			authors[w.UserId]++
			return true
		}
		return false
	}
	for len(order) < 24 {
		pos := len(order)
		if pos%12 == 0 && take(&manual) {
			continue
		}
		if pos%6 == 3 && take(&fresh) {
			continue
		}
		if !take(&ranked) {
			break
		}
	}
	// 优先保证首屏作者多样性，候选不足时仍保留同作者作品。
	diversify = false
	for _, w := range deferred {
		used[w.Id] = false
	}
	for len(order) < len(works) {
		pos := len(order)
		if pos%12 == 0 && take(&manual) {
			continue
		}
		if pos%6 == 3 && take(&fresh) {
			continue
		}
		if !take(&deferred) && !take(&ranked) && !take(&manual) {
			break
		}
	}
	return order
}

type feedScope struct{ lang, category string }
type feedOrder struct{ home, explore []int }
type workFeedSnapshot struct {
	version int64
	groups  map[feedScope]feedOrder
	info    map[int]WorkRecommendation
}

func eligibleWorks() *gorm.DB {
	return DB.Model(&Work{}).Where("status = ? AND COALESCE(review_status,0) <> ? AND COALESCE(playback_status,'') IN ('','ready') AND recommend_blocked = ?",
		WorkStatusPublished, WorkReviewRejected, false)
}

func buildWorkFeed(stats map[int]workSignals, now time.Time) (*workFeedSnapshot, error) {
	var works []feedWork
	err := eligibleWorks().Select("id,user_id,lang,category,featured,sort_order,published_at,open_source,source_canvas_id,show_process,canvas_id").Scan(&works).Error
	if err != nil {
		return nil, err
	}
	snap := &workFeedSnapshot{version: now.UnixMilli(), groups: make(map[feedScope]feedOrder), info: make(map[int]WorkRecommendation, len(works))}
	groups := make(map[feedScope][]*feedWork)
	for i := range works {
		w := &works[i]
		if w.Lang == "" {
			w.Lang = "zh"
		}
		w.evaluate(stats[w.Id], now.Unix())
		snap.info[w.Id] = w.WorkRecommendation
		for _, lang := range []string{"", w.Lang} {
			key := feedScope{lang, ""}
			groups[key] = append(groups[key], w)
			if w.Category != "" {
				key.category = w.Category
				groups[key] = append(groups[key], w)
			}
		}
	}
	for key, group := range groups {
		ids := orderWorks(group, now.Unix()/900)
		home := make([]int, 0, min(len(ids), homeAutoLimit))
		auto := 0
		for _, id := range ids {
			if snap.info[id].Manual {
				home = append(home, id)
			} else if auto < homeAutoLimit {
				auto++
				home = append(home, id)
			}
		}
		snap.groups[key] = feedOrder{home, ids}
		if key.lang != "" && key.category == "" {
			for i, id := range home {
				info := snap.info[id]
				info.HomeRank = i + 1
				snap.info[id] = info
			}
		}
	}
	return snap, nil
}

// 快照只存排序后的 ID 和展示分。读列表不聚合行为，旧版本供正在翻页的用户继续使用。
var workFeeds struct {
	sync.Mutex
	stats             map[int]workSignals
	current, previous *workFeedSnapshot
	dirty             bool
	published         bool
}

// 发布量大时合并刷新，避免每次有人发布都触发全量排序。运营操作仍即时生效。
func ScheduleNewWork() {
	workFeeds.Lock()
	workFeeds.published = true
	workFeeds.Unlock()
}

func InvalidateWorkFeed() {
	workFeeds.Lock()
	workFeeds.dirty = true
	workFeeds.Unlock()
}

func workFeed(version int64) (*workFeedSnapshot, error) {
	workFeeds.Lock()
	defer workFeeds.Unlock()
	if old := workFeeds.previous; old != nil && old.version == version {
		return old, nil
	}
	snap := workFeeds.current
	due := workFeeds.published && snap != nil && time.Since(time.UnixMilli(snap.version)) >= time.Minute
	if snap != nil && ((!workFeeds.dirty && !due) || version == snap.version) {
		return snap, nil
	}
	next, err := buildWorkFeed(workFeeds.stats, time.Now())
	if err != nil {
		return nil, err
	}
	workFeeds.previous, workFeeds.current = snap, next
	workFeeds.dirty, workFeeds.published = false, false
	return next, nil
}

func RefreshWorkScores() error {
	stats, err := loadWorkSignals(common.GetTimestamp() - 7*daySeconds)
	if err != nil {
		return err
	}
	workFeeds.Lock()
	workFeeds.stats, workFeeds.dirty = stats, true
	workFeeds.Unlock()
	_, err = workFeed(0)
	return err
}

func AttachRecommendations(list []*Work) {
	snap, err := workFeed(0)
	if err != nil {
		return
	}
	for _, w := range list {
		info, ok := snap.info[w.Id]
		if !ok && !w.RecommendBlocked {
			continue
		}
		info.Blocked = w.RecommendBlocked
		w.Recommendation = &info
	}
}

func RecommendedWorks(filter WorkFilter, home bool, version int64, page *common.PageInfo) ([]*Work, int64, int64, error) {
	snap, err := workFeed(version)
	if err != nil {
		return nil, 0, 0, err
	}
	group := snap.groups[feedScope{filter.Lang, filter.Category}]
	ids := group.explore
	if home {
		ids = group.home
	}
	total := len(ids)
	start := page.GetStartIdx()
	list := make([]*Work, 0, page.GetPageSize())
	if start < 0 || start >= total {
		return list, int64(total), snap.version, nil
	}
	// 缓存命中也重新校验状态、投放范围和人工屏蔽，不能从旧快照读到下架作品。
	ids = ids[start : start+min(total-start, page.GetPageSize())]
	query := scopeWorkLang(eligibleWorks(), "lang", filter.Lang)
	if filter.Category != "" {
		query = query.Where("category = ?", filter.Category)
	}
	var rows []*Work
	if err := query.Where("id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, 0, 0, err
	}
	byID := make(map[int]*Work, len(rows))
	for _, w := range rows {
		byID[w.Id] = w
	}
	for _, id := range ids {
		if w := byID[id]; w != nil {
			list = append(list, w)
		}
	}
	attachWorkAuthors(list)
	return list, int64(total), snap.version, nil
}
