package common

import "testing"

func TestMediaProcessRole(t *testing.T) {
	for _, tc := range []struct {
		role, n string
		want    int
		bad     bool
	}{
		{"", "", 1, false}, {"all", "1", 1, false}, {"api", "8", 0, false}, {"media-worker", "2", 2, false},
		{"media-worker", "0", 0, true}, {"media-worker", "17", 0, true}, {"other", "1", 0, true},
	} {
		t.Setenv("EASYTV_ROLE", tc.role)
		t.Setenv("MEDIA_WORKER_CONCURRENCY", tc.n)
		got, err := MediaConcurrency()
		if got != tc.want || (err != nil) != tc.bad {
			t.Fatalf("%+v: got %d %v", tc, got, err)
		}
	}
}
