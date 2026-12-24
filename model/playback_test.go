package model

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestPlaybackWorkJSONPreservesFrozenSource(t *testing.T) {
	for _, tc := range []struct {
		status, want string
		publishable  bool
	}{
		{"", "source.mp4", true}, {PlaybackQueued, "", false}, {PlaybackProcessing, "", false}, {PlaybackFailed, "", false}, {PlaybackReady, "small.mp4", true},
	} {
		w := Work{Id: 5, VideoUrl: "source.mp4", PlaybackStatus: tc.status, PlaybackKey: "server-only"}
		if tc.status == PlaybackReady {
			w.PreviewUrl = "small.mp4"
			w.HLSUrl = "master.m3u8"
		}
		before := PublicationOf(&w)
		data, err := json.Marshal(&w)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		if fields["video_url"] != tc.want || strings.Contains(string(data), "server-only") || w.VideoUrl != "source.mp4" ||
			!before.Matches(&w) || w.PlaybackPublishable() != tc.publishable {
			t.Fatalf("%s: %s", tc.status, data)
		}
	}
}

func TestPlaybackIdentityScoped(t *testing.T) {
	t.Setenv("WORKER_TAG", "dev")
	a := Asset{UserId: 3, TeamId: 1, Id: 5, FileId: 4, Url: "source.mp4"}
	old := NewPlaybackJob(&a, "object").PlaybackKey
	if len(old) != 64 || old != NewPlaybackJob(&a, "object").PlaybackKey {
		t.Fatal("unstable key")
	}
	for _, change := range []func(*Asset){func(a *Asset) { a.UserId++ }, func(a *Asset) { a.TeamId++ }, func(a *Asset) { a.FileId++ }, func(a *Asset) { a.Url = "new" }} {
		copy := a
		change(&copy)
		if old == NewPlaybackJob(&copy, "object").PlaybackKey {
			t.Fatal("unsafe reuse")
		}
	}
	t.Setenv("WORKER_TAG", "")
	if old == NewPlaybackJob(&a, "object").PlaybackKey {
		t.Fatal("worker scopes overlap")
	}
}

func TestPlaybackEditAcceptsOnlyOriginalOrPublicURL(t *testing.T) {
	w := Work{AssetId: 7, VideoUrl: "source", PreviewUrl: "preview", PlaybackStatus: PlaybackReady}
	wrongID, wrongURL := 8, "other"
	if !w.MatchesPlaybackSource(nil, nil) || !w.MatchesPlaybackSource(nil, &w.VideoUrl) ||
		!w.MatchesPlaybackSource(&w.AssetId, &w.PreviewUrl) || w.MatchesPlaybackSource(&wrongID, &w.PreviewUrl) ||
		w.MatchesPlaybackSource(nil, &wrongURL) {
		t.Fatal("incorrect source edit guard")
	}
}

func TestPlaybackProfileUpgrade(t *testing.T) {
	t.Setenv("WORKER_TAG", "dev")
	a := Asset{UserId: 3, TeamId: 1, Id: 5, FileId: 4, Url: "source.mp4"}
	const source = "\x00dev\x003/1/5/4\x00object\x00source.mp4"
	current := NewPlaybackJob(&a, "object")
	if current.PlaybackKey != digest("ims-v3"+source) || current.MatchesPlaybackKey("") {
		t.Fatal("new publications must use the current profile")
	}
	other := a
	other.TeamId++
	for version, want := range map[string]PlaybackProfile{
		"ims-v1": PlaybackTwoTiersV1, "ims-v2": PlaybackFiveTiersV2, "ims-v3": PlaybackFourTiers,
	} {
		key := digest(version + source)
		if got, ok := current.ProfileForKey(key); !ok || got != want || !current.MatchesPlaybackKey(key) {
			t.Fatalf("cannot resume %s with original profile", version)
		}
		if NewPlaybackJob(&a, "different").MatchesPlaybackKey(key) || NewPlaybackJob(&other, "object").MatchesPlaybackKey(key) {
			t.Fatalf("%s retry crossed source or workspace", version)
		}
	}
}

func TestPlaybackLeaseAndPublication(t *testing.T) {
	m := mockMediaDB(t)
	job := &PlaybackJob{PlaybackKey: "v", Lease: 4, Status: PlaybackReady, PreviewUrl: "preview.mp4", HLSUrl: "master.m3u8", UserId: 2, AssetId: 7}
	m.ExpectBegin()
	m.ExpectExec("UPDATE .playback_job. SET .*WHERE playback_key = .* AND status = .* AND lease = ").WillReturnResult(sqlmock.NewResult(0, 0))
	m.ExpectRollback()
	if works, err := SavePlayback(job); !errors.Is(err, ErrNotFound) || len(works) > 0 {
		t.Fatalf("stale lease: %v", err)
	}
	m.ExpectBegin()
	m.ExpectExec("UPDATE .playback_job. SET .*lease.*").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectQuery("SELECT .* FROM .work. WHERE .*playback_key.*deleted_at.*FOR UPDATE").WillReturnRows(
		sqlmock.NewRows([]string{"id", "snapshot_id", "status", "playback_status", "review_status"}).
			AddRow(9, 5, WorkStatusDraft, PlaybackProcessing, WorkReviewPending).
			AddRow(10, 7, WorkStatusUnlisted, PlaybackProcessing, WorkReviewPending).
			AddRow(11, 4, WorkStatusRejected, PlaybackProcessing, WorkReviewRejected).
			AddRow(12, 6, WorkStatusDraft, PlaybackProcessing, WorkReviewRejected))
	m.ExpectExec("UPDATE .work. SET .*published_at.*status.*").WillReturnResult(sqlmock.NewResult(0, 1))
	for i := 0; i < 3; i++ {
		m.ExpectExec("UPDATE .work. SET .hls_url.=.,.playback_status.=.,.preview_url.=.,.updated_at.=. WHERE .*").WillReturnResult(sqlmock.NewResult(0, 1))
	}
	m.ExpectCommit()
	works, err := SavePlayback(job)
	if err != nil || len(works) != 1 || works[0].Id != 9 || works[0].PublishedAt == 0 || works[0].Status != WorkStatusPublished {
		t.Fatalf("wrong publication: %v %v", works, err)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPlaybackFirstPublishAndReuse(t *testing.T) {
	for _, status := range []string{PlaybackQueued, PlaybackProcessing, PlaybackFailed, PlaybackReady} {
		m := mockMediaDB(t)
		j := PlaybackJob{PlaybackKey: "key", UserId: 7, AssetId: 8, SourceUrl: "source", Status: PlaybackQueued}
		w := Work{VideoUrl: "source", UserId: 7, AssetId: 8, Status: WorkStatusPublished, PublishedAt: 150}
		m.ExpectBegin()
		m.ExpectExec("INSERT INTO .playback_job. .*ON DUPLICATE KEY UPDATE.*").WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectCommit()
		m.ExpectQuery("SELECT .* FROM .playback_job. .*FOR UPDATE").WillReturnRows(sqlmock.NewRows([]string{"playback_key", "user_id", "asset_id", "source_url", "status", "preview_url", "hls_url"}).AddRow("key", 7, 8, "source", status, "preview", "master"))
		if err := BindPlayback(DB, &w, &j); err != nil {
			t.Fatal(err)
		}
		if w.PlaybackStatus != status || (w.Status == WorkStatusPublished) != (status == PlaybackReady) || (w.PublishedAt == 0) != (status != PlaybackReady) ||
			(w.HLSUrl == "master") != (status == PlaybackReady) {
			t.Fatalf("incorrect visibility: %+v", w)
		}
		if err := m.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPlaybackClaimAndRetry(t *testing.T) {
	t.Setenv("WORKER_TAG", "dev")
	m := mockMediaDB(t)
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .playback_job. WHERE worker_tag = .* AND status IN .* AND next_at <= .* LIMIT 1 FOR UPDATE").
		WithArgs("dev", PlaybackQueued, PlaybackProcessing, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"playback_key", "worker_tag", "status", "lease"}).AddRow("abc", "dev", PlaybackQueued, 3))
	m.ExpectExec("UPDATE .work. SET .*playback_status.* WHERE .*playback_key.*playback_status.*deleted_at").WillReturnResult(sqlmock.NewResult(0, 2))
	m.ExpectExec("UPDATE .playback_job. SET .*lease.*next_at.*started_at.* WHERE .*playback_key.*").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	j, err := ClaimPlayback()
	if err != nil || j == nil || j.Lease != 4 || j.Status != PlaybackProcessing || j.StartedAt == 0 || j.NextAt <= j.StartedAt {
		t.Fatalf("failed to claim job: %+v %v", j, err)
	}
	w := &Work{Id: 9, UserId: 7, AssetId: 8, PlaybackKey: "abc", PlaybackStatus: PlaybackFailed}
	m.ExpectBegin()
	m.ExpectQuery("SELECT .* FROM .playback_job. WHERE worker_tag = .*playback_key.*user_id.*status.*FOR UPDATE").
		WithArgs("dev", "abc", 7, PlaybackFailed).
		WillReturnRows(sqlmock.NewRows([]string{"playback_key", "user_id", "asset_id", "attempt"}).AddRow("abc", 7, 8, 1))
	m.ExpectQuery("SELECT .* FROM .work. .*review_status.*playback_status.*deleted_at.* FOR UPDATE").
		WillReturnRows(sqlmock.NewRows([]string{"id", "status", "playback_status"}).AddRow(9, WorkStatusDraft, PlaybackFailed))
	m.ExpectExec("UPDATE .playback_job. SET .*attempt.*parent_job_id.* WHERE .*playback_key.*").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectExec("UPDATE .work. SET .*playback_status.* WHERE .*playback_key.*playback_status.*deleted_at").WillReturnResult(sqlmock.NewResult(0, 1))
	m.ExpectCommit()
	if err := RetryPlayback(w); err != nil || w.PlaybackStatus != PlaybackQueued {
		t.Fatalf("retry failed: %v %+v", err, w)
	}
	if err := m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPlaybackTransientRetryPreservesSubmission(t *testing.T) {
	t.Setenv("WORKER_TAG", "dev")
	for _, parent := range []string{"", "existing"} {
		m := mockMediaDB(t)
		w := &Work{Id: 9, UserId: 7, AssetId: 8, PlaybackKey: "abc", PlaybackStatus: PlaybackFailed}
		m.ExpectBegin()
		m.ExpectQuery("SELECT .* FROM .playback_job. .*FOR UPDATE").WillReturnRows(
			sqlmock.NewRows([]string{"playback_key", "user_id", "asset_id", "attempt", "parent_job_id", "last_error"}).
				AddRow("abc", 7, 8, 2, parent, "transient"))
		m.ExpectQuery("SELECT .* FROM .work. .*FOR UPDATE").WillReturnRows(
			sqlmock.NewRows([]string{"id", "status", "playback_status"}).AddRow(9, WorkStatusDraft, PlaybackFailed))
		m.ExpectExec("UPDATE .playback_job. SET .failures.=.,.last_error.=.,.next_at.=.,.started_at.=.,.status.=.,.updated_at.=. WHERE .*playback_key.*").
			WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectExec("UPDATE .work. SET .*playback_status.*").WillReturnResult(sqlmock.NewResult(0, 1))
		m.ExpectCommit()
		if err := RetryPlayback(w); err != nil || w.PlaybackStatus != PlaybackQueued {
			t.Fatalf("transient retry failed: %v", err)
		}
		if err := m.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}
