package providers

import "testing"

func TestReplaceInputAssetIDs(t *testing.T) {
	got, ok := replaceInputAssetIDs(`[{"asset_id":688,"role":"first_frame"}]`, map[int]int{688: 690})
	if !ok || got != `[{"asset_id":690,"role":"first_frame"}]` {
		t.Fatalf("应把视频首帧换成末帧图：ok=%v got=%s", ok, got)
	}
	same, ok := replaceInputAssetIDs(`[{"asset_id":686,"role":"first_frame"}]`, map[int]int{688: 690})
	if ok || same != `[{"asset_id":686,"role":"first_frame"}]` {
		t.Fatalf("对不上的素材不要改：ok=%v got=%s", ok, same)
	}
}
