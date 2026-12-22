package model

import (
	"encoding/json"
	"strings"
	"testing"

	"gorm.io/gorm"
)

func TestProjectMoveSubjectVisibility(t *testing.T) {
	personal := newProjectMoveScan(Project{UserId: 2, TeamId: 7}, 0)
	team := newProjectMoveScan(Project{UserId: 2}, 7)
	for _, tc := range []struct {
		subject Subject
		private bool
		shared  bool
	}{
		{Subject{UserId: 2}, true, false},
		{Subject{UserId: 3}, false, false},
		{Subject{UserId: 2, TeamId: 7}, false, false},
		{Subject{UserId: 2, TeamId: 7, Shared: 1}, false, true},
		{Subject{UserId: 3, TeamId: 8, Shared: 1}, false, false},
	} {
		if personal.canKeepSubject(tc.subject) != tc.private || team.canKeepSubject(tc.subject) != tc.shared {
			t.Fatalf("incorrect visibility for user %d, team %d, shared %d", tc.subject.UserId, tc.subject.TeamId, tc.subject.Shared)
		}
	}
}

func TestProjectMoveCountsActualOwnershipAndUnknowns(t *testing.T) {
	p := Project{Id: 5, UserId: 2, TeamId: 7}
	scan := newProjectMoveScan(p, 0)
	scan.document(`{"nodes":[{"data":{"assetId":10,"refItems":[{"asset_id":"11"},{"assetId":10}],"styleAssetIds":[12,13],"content":"/upload/10"}}]}`)
	scan.results[11] = true
	scan.document(`{"tracks":[{"bgm_asset_id":"bad"}]}`)
	scan.document(`invalid`)
	scan.document(`{"refUrl":"/upload/unresolved"}`)
	scan.classify([]Asset{
		{Id: 10, UserId: 2, TeamId: 7, ProjectId: 5, Size: 11, Url: "/upload/10"},
		{Id: 11, UserId: 2, TeamId: 7, Size: 36},
		{Id: 12, UserId: 2, TeamId: 0, Size: 8},
		{Id: 13, UserId: 3, TeamId: 7, ProjectId: 5},
		{Id: 14, UserId: 2, TeamId: 7, ProjectId: 5, Size: 100, DeletedAt: gorm.DeletedAt{Valid: true}},
	})
	if scan.CanMove || scan.MovableCount != 3 || scan.RetainedCount != 1 || scan.ReplacementCount != 4 || scan.AdditionalBytes != 47 {
		t.Fatalf("plan=%+v", scan.ProjectMovePlan)
	}
}

func TestProjectMoveTeamAudioCountedOnce(t *testing.T) {
	scan := newProjectMoveScan(Project{Id: 14, UserId: 4, TeamId: 6}, 0)
	scan.document(`{"nodes":[{"data":{"assetId":35,"content":"/upload/voice.mp3"}}]}`)
	scan.classify([]Asset{{Id: 35, UserId: 2, TeamId: 6, Url: "/upload/voice.mp3"}})
	if scan.CanMove || scan.MovableCount != 0 || scan.RetainedCount != 0 || scan.ReplacementCount != 1 {
		t.Fatalf("plan=%+v", scan.ProjectMovePlan)
	}
}

func TestProjectMoveMalformedIDAndTrashedURLAreBlocked(t *testing.T) {
	scan := newProjectMoveScan(Project{Id: 5, UserId: 2, CoverUrl: "/upload/trashed"}, 7)
	scan.document(`{"nodes":[{"data":{"assetId":{"invalid":17}}}]}`)
	scan.classify([]Asset{{Id: 17, UserId: 2, ProjectId: 5, Url: "/upload/trashed", DeletedAt: gorm.DeletedAt{Valid: true}}})
	if scan.CanMove || scan.ReplacementCount != 2 {
		t.Fatalf("plan=%+v", scan.ProjectMovePlan)
	}
}

func TestProjectMoveDoesNotMovePrivateLibraryOrImportedAsset(t *testing.T) {
	scan := newProjectMoveScan(Project{Id: 5, UserId: 2}, 7)
	scan.document(`{"nodes":[{"data":{"assetIds":[14,15]}}]}`)
	scan.classify([]Asset{{Id: 14, UserId: 2, TeamId: 0}, {Id: 15, UserId: 2, TeamId: 0, ProjectId: 5, ImportFrom: 111}})
	if scan.CanMove || scan.MovableCount != 0 || scan.ReplacementCount != 2 {
		t.Fatalf("plan=%+v", scan.ProjectMovePlan)
	}
}

func TestProjectMoveKeepsCollectedOrExternallyUsedSource(t *testing.T) {
	for _, category := range []string{"scene", ""} {
		s := newProjectMoveScan(Project{Id: 5, UserId: 2}, 7)
		s.activeCanvases = 1
		s.position = ProjectMoveBlocker{Kind: "canvas", CanvasId: 3}
		s.document(`{"nodes":[{"data":{"assetId":14}}]}`)
		s.shared[14] = category == ""
		s.classify([]Asset{{Id: 14, UserId: 2, ProjectId: 5, LibraryCategory: category, Url: "/upload/x", Size: 50}})
		if s.CanMove || !s.CanCopyCurrent || s.MovableCount != 0 || !s.copySources[14] || s.Blockers[0].Reason != "shared" {
			t.Fatalf("source would be lost or not copyable: %+v", s.ProjectMovePlan)
		}
	}
}

func TestProjectMoveHistoryLocationsAreBoundedAndPrivate(t *testing.T) {
	for _, live := range []bool{false, true} {
		s := newProjectMoveScan(Project{Id: 5, UserId: 2}, 7)
		s.activeCanvases = 1
		for i := 1; i < 16; i++ {
			s.position = ProjectMoveBlocker{Kind: "version", CanvasId: 50, Version: i, InTrash: i < 4}
			s.document(`{"nodes":[{"data":{"assetId":9876543,"refUrl":"/upload/private"}}]}`)
		}
		if live {
			s.position = ProjectMoveBlocker{Kind: "timeline", CanvasId: 52, Version: 24}
			s.document(`{"bgm_asset_id":9876543}`)
		}
		s.classify(nil)
		if s.CanMove || s.CanCopyCurrent == live || !s.BlockersTruncated || len(s.Blockers) != moveLocationLimit {
			t.Fatalf("live=%v: %+v", live, s.ProjectMovePlan)
		}
		if live && (s.Blockers[0].Kind != "timeline" || s.Blockers[0].Version != 24 || s.CopyBlockedReason != "current") {
			t.Fatalf("current use was dropped: %+v", s.ProjectMovePlan)
		}
		data, _ := json.Marshal(s.ProjectMovePlan)
		if strings.Contains(string(data), "9876543") || strings.Contains(string(data), "private") {
			t.Fatalf("external resource leaked: %s", data)
		}
	}
}

func TestProjectCopyOnlyCurrentSources(t *testing.T) {
	s := newProjectMoveScan(Project{Id: 5, UserId: 2}, 7)
	s.activeCanvases = 1
	s.position = ProjectMoveBlocker{Kind: "canvas", CanvasId: 3, Version: 5}
	s.document(`{"nodes":[{"data":{"assetId":10,"refUrl":"/upload/two","styleAssetIds":[11,12]}}]}`)
	s.position = ProjectMoveBlocker{Kind: "canvas", CanvasId: 4, InTrash: true}
	s.document(`{"nodes":[{"assetId":13,"refUrl":"/upload/missing"}]}`)
	s.classify([]Asset{
		{Id: 10, UserId: 2, ProjectId: 5, Url: "/upload/one"},
		{Id: 11, UserId: 2, ProjectId: 5, Url: "/upload/two"},
		{Id: 12, UserId: 6, TeamId: 7, Url: "/upload/team"},
		{Id: 13, UserId: 2, ProjectId: 5, Url: "/upload/trash"},
		{Id: 14, UserId: 2, ProjectId: 5, Url: "/upload/unused"},
	})
	if !s.CanCopyCurrent || len(s.copySources) != 2 || !s.copySources[10] || !s.copySources[11] || len(s.Blockers) != 1 || !s.Blockers[0].InTrash {
		t.Fatalf("copy sources=%v plan=%+v", s.copySources, s.ProjectMovePlan)
	}
}

func TestProjectCopyRewritesIDsAndStripsJobs(t *testing.T) {
	raw := `{"nodes":[{"data":{"assetId":10,"refItems":[{"asset_id":"10"}],"styleAssetIds":[10,11],"mediaJobId":93,"taskId":98,"taskStatus":"failed","share_token":"secret"}}]}`
	out, err := copyProjectDocument(raw, map[int]int{10: 1000})
	if err != nil || out != `{"nodes":[{"data":{"assetId":1000,"refItems":[{"asset_id":"1000"}],"styleAssetIds":[1000,11]}}]}` {
		t.Fatalf("copy %s %v", out, err)
	}
	for _, doc := range []string{`{"nodes":[{"opaque":"https://other/private.mp4"}]}`, `{"nodes":[{"data":{"subjectVersions":{"1":2}}}]}`, `{"nodes":[{"data":{"prompt":"see /share/secret"}}]}`, `{"nodes":[],"history":[]}`} {
		s := newProjectMoveScan(Project{Id: 5, UserId: 2}, 7)
		s.activeCanvases = 1
		s.position = ProjectMoveBlocker{Kind: "canvas", CanvasId: 3}
		s.document(doc)
		s.position = ProjectMoveBlocker{Kind: "version", CanvasId: 3, Version: 1}
		s.document(`{"asset_id":12}`)
		s.classify(nil)
		if s.CanCopyCurrent || s.CopyBlockedReason != "unsupported" {
			t.Fatalf("unverified content allowed: %+v", s.ProjectMovePlan)
		}
	}
}

func TestProjectCopyPolicy(t *testing.T) {
	for _, tc := range []struct {
		a  projectCopyAccess
		ok bool
	}{
		{projectCopyAccess{}, false},
		{projectCopyAccess{TeamId: 8, Role: TeamRoleOwner}, false},
		{projectCopyAccess{TeamId: 7, Role: TeamRoleOwner, AssetCopyPolicy: "internal", AllowAssetCopy: true}, false},
		{projectCopyAccess{TeamId: 7, Role: TeamRoleMember, AssetCopyPolicy: "approved"}, false},
		{projectCopyAccess{TeamId: 7, Role: TeamRoleOwner, AssetCopyPolicy: "approved"}, true},
		{projectCopyAccess{TeamId: 7, Role: TeamRoleMember, AssetCopyPolicy: "approved", AllowAssetCopy: true}, true},
		{projectCopyAccess{TeamId: 7, Role: TeamRoleMember}, true},
	} {
		if tc.a.allowed(7) != tc.ok {
			t.Fatalf("policy=%+v", tc)
		}
	}
}
