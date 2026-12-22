package controller

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestProjectPurgeChoices(t *testing.T) {
	for _, tc := range []struct {
		query                string
		remove, files, valid bool
	}{
		{"", false, false, true},
		{"remove_unused=false", false, false, true},
		{"remove_unused=true", true, false, true},
		{"remove_unused=true&purge_files=false", true, false, true},
		{"remove_unused=true&purge_files=true", true, true, true},
		{"purge_files=true", false, false, false},
		{"remove_unused=false&purge_files=true", false, false, false},
		{"remove_unused=true&purge_files=1", false, false, false},
		{"remove_unused=true&purge_files=true&purge_files=false", false, false, false},
		{"remove_unused=true&remove_unused=false&purge_files=true", false, false, false},
	} {
		c := &gin.Context{Request: httptest.NewRequest("DELETE", "/user/project/3/purge?"+tc.query, nil)}
		remove, files, valid := projectPurgeChoices(c)
		if valid != tc.valid || valid && (remove != tc.remove || files != tc.files) {
			t.Fatalf("query %q: remove=%v, files=%v, valid=%v", tc.query, remove, files, valid)
		}
	}
}
