package service

import (
	"strings"
	"testing"
)

func TestSubjectCandidateReview(t *testing.T) {
	raw := "model: " + `{"items":[{"kind":"prop","name":" 箱子 ","look":"蓝色","matched_id":543,"frames":[3,0,-1,2,2,1,12]},{"kind":"prop","name":"箱子","look":"另一只"},{"kind":"scene","name":"箱子","look":"室内"},{"kind":"other","name":"x","look":"xx"}]}`
	rows, err := parseSubjectCandidates(raw, 3)
	if err != nil || len(rows) != 2 || rows[0].Name != "箱子" || rows[0].MatchedId != 0 || len(rows[0].Frames) != 3 || rows[0].Frames[0] != 3 || rows[0].Frames[2] != 1 {
		t.Fatalf("%+v, %v", rows, err)
	}
	rows, err = parseSubjectCandidates(raw, 0)
	if err != nil || len(rows[0].Frames) != 0 {
		t.Fatal("script results must never include image refs")
	}
	for _, bad := range []string{"", "{}", `{"items":[{"kind":"character","name":"a"}]}`} {
		if _, err := parseSubjectCandidates(bad, 0); err == nil {
			t.Fatal("invalid analysis must not be billed")
		}
	}
}

func TestSubjectAnalysisInput(t *testing.T) {
	for _, r := range []SubjectAnalysisRequest{{}, {Script: "  "}, {Script: "剧本", FrameIds: []int{1}}, {FrameIds: make([]int, 7)}, {Script: strings.Repeat("文", 20001)}, {Script: "剧本", AssetId: 4}} {
		if r.validate(false) == nil {
			t.Fatalf("invalid extract request accepted")
		}
	}
	r := SubjectAnalysisRequest{Kind: "character", AssetId: 2}
	if r.validate(true) != nil || r.validate(false) == nil {
		t.Fatal("description and extraction inputs must be distinct")
	}
	r = SubjectAnalysisRequest{Script: strings.Repeat("文", 20000)}
	if err := r.validate(false); err != nil {
		t.Fatal(err)
	}
}
