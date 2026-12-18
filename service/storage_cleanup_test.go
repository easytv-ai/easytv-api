package service

import "testing"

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
