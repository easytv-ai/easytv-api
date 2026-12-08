package service

import "testing"

func TestRemovedGraphAssetIds(t *testing.T) {
	old := `{"nodes":[{"id":"a","data":{"assetId":5,"refAssetId":6,"content":"keep"}}]}`
	next := `{"nodes":[{"id":"a","data":{"assetId":5}}]}`
	got := RemovedGraphAssetIds(old, next)
	if len(got) != 1 || got[0] != 6 {
		t.Fatalf("removed = %v, want [6]", got)
	}
}

func TestRemovedGraphAssetIdsKeepsShared(t *testing.T) {
	old := `{"nodes":[{"data":{"assetId":5}},{"data":{"assetId":5}}]}`
	next := `{"nodes":[{"data":{"assetId":5}}]}`
	if got := RemovedGraphAssetIds(old, next); len(got) != 0 {
		t.Fatalf("removed = %v, want none", got)
	}
}
