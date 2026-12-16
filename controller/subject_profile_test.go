package controller

import (
	"encoding/json"
	"strings"
	"testing"

	"easytv-api/model"
)

func TestSubjectProfileInput(t *testing.T) {
	var body subjectPayload
	err := json.Unmarshal([]byte(`{"folder":" 第一集 ","tags":["车"," 夜晚 ", "夜晚", ""],"looks":[{"name":" 夜装 ","look":" 黑色套装 ","refs":[]}],"voice_asset_id":0}`), &body)
	if err != nil {
		t.Fatal(err)
	}
	row := &model.Subject{Kind: model.SubjectKindCharacter}
	if _, err := body.applyProfile(row, row.Kind); err != nil {
		t.Fatal(err)
	}
	variants := row.Variants()
	if row.Folder != "第一集" || string(row.Tags) != `["车","夜晚"]` || len(variants) != 1 || variants[0].Name != "夜装" || variants[0].Look != "黑色套装" {
		t.Fatalf("%+v", row.SubjectProfile)
	}
	row.Id = 54
	row.VoiceAssetId = 1
	row.VoiceUrl = "voice"
	next := subjectPayload{}
	fields, err := next.applyProfile(row, model.SubjectKindProp)
	if err != nil || fields["voice_asset_id"] != 0 || fields["voice_url"] != "" || row.VoiceAssetId != 1 || len(fields) != 2 {
		t.Fatal("kind change must clear voice only on the new version")
	}
}

func TestRejectInvalidSubjectProfiles(t *testing.T) {
	row := &model.Subject{Kind: model.SubjectKindCharacter}
	for _, profile := range []subjectProfileInput{
		{Tags: &[]string{strings.Repeat("标", 21)}},
		{Looks: &[]model.SubjectLook{{Name: "A"}, {Name: " A "}}},
		{Looks: &[]model.SubjectLook{{Name: "  "}}},
		{Looks: &[]model.SubjectLook{{Name: "A", Refs: []model.SubjectRef{{AssetId: 0, Url: "fake"}}}}},
	} {
		if _, err := profile.applyProfile(row, row.Kind); err == nil {
			t.Fatalf("accepted invalid profile: %+v", profile)
		}
	}
}
