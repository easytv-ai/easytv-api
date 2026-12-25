package model

import (
	"reflect"
	"testing"
)

func TestWorkFeedScores(t *testing.T) {
	const now int64 = 1900000000
	score := func(s workSignals, age int64, open int) WorkRecommendation {
		w := feedWork{PublishedAt: now - age, OpenSource: open, SourceCanvasId: 1}
		w.evaluate(s, now)
		return w.WorkRecommendation
	}
	base := score(workSignals{}, 0, 0)
	if !base.New || base.Score != score(workSignals{}, 0, 1).Score {
		t.Fatal("冷启动未开放同款不应受罚", base)
	}
	if score(workSignals{Impressions: 100}, 0, 0).New || score(workSignals{}, 3*daySeconds, 0).New {
		t.Fatal("试推超出窗口")
	}
	strong := workSignals{Impressions: 300, Clicks: 75, Plays: 61, Finishes: 48, Likes: 9, Comments: 3, Follows: 4}
	tiny := workSignals{Impressions: 1, Clicks: 1, Plays: 1, Finishes: 1, Likes: 1}
	if score(strong, 0, 0).Score <= score(tiny, 0, 0).Score || score(strong, 0, 0).Score <= score(strong, daySeconds*14, 0).Score {
		t.Fatal("平滑或衰减失效")
	}
	old := score(strong, 0, 1)
	strong.Clones, strong.Remixes = 8, 4
	if score(strong, 0, 1).Score <= old.Score {
		t.Fatal("同款、二创未加分")
	}
}

func TestWorkFeedMix(t *testing.T) {
	var works []*feedWork
	for i := 1; i <= 90; i++ {
		w := &feedWork{Id: i, UserId: i}
		w.Score = float64(100 - i)
		if i <= 15 {
			w.UserId = 1
		}
		if i > 60 {
			w.New = true
		}
		if i > 87 {
			w.Featured = 1
			w.SortOrder = 90 - i
		}
		works = append(works, w)
	}
	ids := orderWorks(works, 1)
	if !reflect.DeepEqual(ids, orderWorks(works, 1)) || len(ids) != len(works) {
		t.Fatal("排序不稳定或漏作品", ids)
	}
	if ids[0] != 90 || ids[12] != 89 || ids[24] != 88 {
		t.Fatal("人工顺序不正确", ids)
	}
	counts := map[int]int{}
	seen := map[int]bool{}
	for i, id := range ids {
		if seen[id] {
			t.Fatal("重复作品", id)
		}
		seen[id] = true
		if i >= 24 {
			continue
		}
		counts[works[id-1].UserId]++
		if counts[works[id-1].UserId] > 2 {
			t.Fatal("同作者占据首屏", ids)
		}
		if i%6 == 3 && !works[id-1].New {
			t.Fatal("新品没有获得曝光", ids)
		}
	}
	if reflect.DeepEqual(ids[:24], orderWorks(works, 2)[:24]) {
		t.Fatal("低曝光新品未轮换")
	}
	if len(orderWorks(works[:12], 1)) != 12 {
		t.Fatal("单一作者补位丢失作品")
	}
	if len(orderWorks(works[87:], 1)) != 3 {
		t.Fatal("仅人工候选时未补齐")
	}
}
