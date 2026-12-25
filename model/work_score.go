package model

import "math"

// 只读统计。曝光、点击和有效播放按作品及观众去重，作者本人的行为不参与。
type workSignals struct {
	Impressions, Clicks, Plays, Finishes, Processes, Shares int
	Likes, Comments, Clones, Follows, Remixes               int
}

type WorkRecommendation struct {
	Score       float64 `json:"score"`
	Impressions int     `json:"impressions"`
	New         bool    `json:"new"`
	Blocked     bool    `json:"blocked"`
	Manual      bool    `json:"-"`
	HomeRank    int     `json:"home_rank,omitempty"` // 本语种首页（全部分类）中的实际位置
}

type feedWork struct {
	Id, UserId, Featured, SortOrder int
	PublishedAt                     int64
	Lang, Category                  string
	OpenSource                      int
	SourceCanvasId, CanvasId        int
	ShowProcess                     bool
	WorkRecommendation              `gorm:"-"`
}

func (w *feedWork) evaluate(s workSignals, now int64) {
	age := max(now-w.PublishedAt, 0)
	w.Manual = w.Featured == 1
	w.New = w.PublishedAt > 0 && age < 3*daySeconds && s.Impressions < 100
	w.Impressions = s.Impressions
	// 以同一窗口内的人数作分母。少量样本向先验值平滑，避免 1 次点击冲顶。
	// 站外分享也可直接进入播放页，不能把这些播放全部算作卡片点击。
	audience := max(s.Plays, s.Clicks, s.Likes, s.Comments, s.Follows, s.Processes, s.Shares, s.Clones, s.Remixes)
	var sum, weights float64
	add := func(weight float64, count, base int, target float64) {
		rate := (float64(count) + 20*target*0.25) / (float64(base) + 20)
		sum += weight * min(1.0, rate/target)
		weights += weight
	}
	add(15, s.Clicks, max(s.Clicks, s.Impressions), .25)
	add(12, s.Plays, audience, .8)
	add(13, s.Finishes, s.Plays, .7)
	add(10, s.Likes, audience, .12)
	add(5, s.Shares, audience, .05)
	add(5, s.Comments, audience, .05)
	add(5, s.Follows, audience, .04)
	clone := w.OpenSource == 1 && w.SourceCanvasId > 0
	if clone || (w.ShowProcess && w.CanvasId > 0) {
		add(10, s.Processes, audience, .15)
	}
	if clone {
		add(20, s.Clones, audience, .10)
		add(5, s.Remixes, audience, .035)
	}
	// 两周半衰，保留优质长尾。没有任何反馈的旧片靠发布时间打破平局。
	freshness := 0.3 + 0.7*math.Exp2(-float64(age)/float64(14*daySeconds))
	w.Score = math.Round(10000*sum/weights*freshness) / 100
}

// 行为表已有 (name,created_at) 索引。按数据库收到事件的时间取最近七天，
// 先折叠到人，再按作品汇总。匿名请求无标识时忽略，分享按钮点击只作弱信号。
const feedEventSQL = `
SELECT work_id, SUM(seen) impressions, SUM(clicked) clicks, SUM(played) plays,
       SUM(finished) finishes, SUM(processed) processes, SUM(shared) shares
FROM (
 SELECT e.work_id, e.viewer,
        MAX(e.name='work_impression' OR e.name='work_click') seen,
        MAX(e.name='work_click') clicked,
        MAX(e.name IN ('work_play','work_finish')) played,
        MAX(e.name='work_finish') finished,
        MAX(e.name='work_process') processed,
        MAX(e.name='share_click') shared
 FROM (
    SELECT CAST(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(props),props,'{}'),'$.work_id')) AS UNSIGNED) work_id,
           user_id, name,
           CASE WHEN user_id>0 THEN CONCAT('u',user_id)
                WHEN anon_id<>'' THEN CONCAT('a',anon_id) END viewer
    FROM track_event
    WHERE name IN ('work_impression','work_click','work_play','work_finish','work_process','share_click')
      AND created_at>=?
 ) e JOIN work w ON w.id=e.work_id AND w.user_id<>e.user_id AND w.status=1 AND w.deleted_at IS NULL
 WHERE e.viewer IS NOT NULL
 GROUP BY e.work_id,e.viewer
) interactions GROUP BY work_id`

func loadWorkSignals(since int64) (map[int]workSignals, error) {
	var events []struct {
		WorkId                                                  int
		Impressions, Clicks, Plays, Finishes, Processes, Shares int
	}
	if err := DB.Raw(feedEventSQL, since).Scan(&events).Error; err != nil {
		return nil, err
	}
	stats := make(map[int]workSignals, len(events))
	for _, e := range events {
		stats[e.WorkId] = workSignals{Impressions: e.Impressions, Clicks: e.Clicks, Plays: e.Plays, Finishes: e.Finishes, Processes: e.Processes, Shares: e.Shares}
	}
	// 高价值行为只认业务表。撤赞、隐藏评论、已删除项目和未发布的二创不计。
	var rows []struct {
		WorkId, Likes, Comments, Follows, Clones, Remixes int
	}
	err := DB.Raw(`
 SELECT a.work_id,
 COUNT(DISTINCT IF(kind=1,a.user_id,NULL)) likes,
 COUNT(DISTINCT IF(kind=2,a.user_id,NULL)) comments,
 COUNT(DISTINCT IF(kind=3,a.user_id,NULL)) follows,
 COUNT(DISTINCT IF(kind=4,a.user_id,NULL)) clones,
 COUNT(DISTINCT IF(kind=5,a.user_id,NULL)) remixes
 FROM (
   SELECT work_id,user_id,1 kind FROM work_like WHERE created_at>=?
   UNION ALL SELECT work_id,user_id,2 FROM work_comment WHERE created_at>=? AND status=1 AND deleted_at IS NULL
   UNION ALL SELECT work_id,user_id,3 FROM work_follow WHERE created_at>=?
   UNION ALL SELECT source_work_id,user_id,4 FROM project WHERE source_work_id>0 AND created_at>=? AND deleted_at IS NULL
   UNION ALL SELECT p.source_work_id,r.user_id,5 FROM project p JOIN work r ON r.project_id=p.id
     WHERE p.source_work_id>0 AND p.deleted_at IS NULL AND r.status=1 AND r.deleted_at IS NULL AND r.published_at>=?
 ) a JOIN work w ON w.id=a.work_id AND w.user_id<>a.user_id AND w.status=1 AND w.deleted_at IS NULL
 GROUP BY a.work_id`, since, since, since, since, since).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		s := stats[r.WorkId]
		s.Likes, s.Comments, s.Follows, s.Clones, s.Remixes = r.Likes, r.Comments, r.Follows, r.Clones, r.Remixes
		stats[r.WorkId] = s
	}
	return stats, nil
}
