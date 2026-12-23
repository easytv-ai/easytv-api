package controller

import (
	"strings"
	"testing"

	"easytv-api/service"
)

func TestUploadMatchesMedia(t *testing.T) {
	for _, tc := range []struct {
		raw, mime string
		valid     bool
	}{
		{"\x89PNG\r\n\x1a\n", "image/png", true},
		{"\x89PNG\r\n\x1a\n", "video/mp4", false},
		{"\x00\x00\x00\x20ftypisom", "video/mp4", true},
		{"RIFF1234WAVE", "audio/wav", true},
		{"<html>fake</html>", "image/png", false},
		{"random bytes", "video/mp4", false},
	} {
		r := strings.NewReader(tc.raw)
		if service.UploadMatchesMedia(r, tc.mime) != tc.valid || r.Len() != len(tc.raw) {
			t.Fatalf("type validation or stream rewind failed for %s", tc.mime)
		}
	}
}
