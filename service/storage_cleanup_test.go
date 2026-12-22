package service

import (
	"context"
	"slices"
	"testing"

	"easytv-api/model"
)

func TestCollectConfirmedFilesOnlyClaimsCommittedBatch(t *testing.T) {
	t.Setenv("WORKER_TAG", "dev-local")
	t.Setenv("ASSET_AUTO_PURGE_DISABLED", "true")
	var ids, got []int
	for i := 1; i <= 26; i++ {
		ids = append(ids, i)
	}
	collect := func(_ context.Context, remove func(context.Context, model.StorageFile) error, group []int) (int, int, error) {
		if len(group) == 0 || len(group) > 16 || remove == nil {
			t.Fatal("unsafe claim", group)
		}
		got = append(got, group...)
		return len(group), 0, nil
	}
	ctx := context.Background()
	t.Setenv("ASSET_PURGE_DISABLED", "true")
	collectConfirmedFiles(ctx, ids, collect)
	t.Setenv("ASSET_PURGE_DISABLED", "false")
	collectConfirmedFiles(ctx, nil, collect)
	collectConfirmedFiles(ctx, []int{}, collect)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	collectConfirmedFiles(canceled, ids, collect)
	if len(got) != 0 {
		t.Fatal("paused, canceled or empty request claimed files")
	}
	collectConfirmedFiles(ctx, ids, collect)
	if !slices.Equal(got, ids) || AutomaticRecycleEnabled() {
		t.Fatalf("manual batch changed scope: %v", got)
	}
}

func TestAutomaticRecyclePolicy(t *testing.T) {
	for _, tc := range []struct {
		tag, all, auto string
		want, manual   bool
	}{
		{"", "", "", true, true},
		{"local", "", "", false, true},
		{"", "true", "", false, false},
		{"", "", "true", false, true},
		{"", "true", "true", false, false},
	} {
		t.Setenv("WORKER_TAG", tc.tag)
		t.Setenv("ASSET_PURGE_DISABLED", tc.all)
		t.Setenv("ASSET_AUTO_PURGE_DISABLED", tc.auto)
		if AutomaticRecycleEnabled() != tc.want || purgeEnabled() != tc.manual {
			t.Fatalf("unexpected recycle policy for %+v", tc)
		}
	}
}

func TestAssetCleanupPauseOnlyReportsCommittedFiles(t *testing.T) {
	t.Setenv("ASSET_PURGE_DISABLED", "true")
	if result, err := finishAssetRemoval(&model.AssetRemoval{Removed: []int{7}}, nil); err != nil || result.FilesPaused {
		t.Fatalf("no file was queued: %+v, %v", result, err)
	}
	r := &model.AssetRemoval{Removed: []int{7}, PendingFileIDs: []int{51}}
	if result, err := finishAssetRemoval(r, nil); err != nil || !result.FilesPaused {
		t.Fatalf("pending files should report pause: %+v, %v", result, err)
	}
	if result, err := finishAssetRemoval(r, model.ErrAssetCheckIncomplete); err == nil || result != nil {
		t.Fatalf("failed transaction returned queue: %+v, %v", result, err)
	}
}
