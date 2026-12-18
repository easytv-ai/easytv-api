package main

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
)

func fixture(state, key, version, extra string) string {
	return `{"state":"` + state + `","instance":"i","bucket":"b","key":"` + key + `","version":"` + version + `","authorization":"confirmed","retention_elapsed":true` + extra + "}\n"
}

func readTest(rows [3]string, parts int, complete bool) (*report, error) {
	return inventory(options{files: kinds, parts: parts, complete: complete}, func(name string) (io.ReadCloser, error) {
		for i, k := range kinds {
			if k == name {
				return io.NopCloser(strings.NewReader(rows[i])), nil
			}
		}
		panic("bad input type")
	})
}

func TestInventoryProtectionAndIsolation(t *testing.T) {
	obj := func(key string) string { return fixture("ready", key, "v1", "") }
	rows := [3]string{
		fixture("active", "in-use", "v1", "") + fixture("trash", "in-use", "v1", "") + fixture("active", "absent", "v1", "") + fixture("released", "candidate", "v1", ""),
		fixture("active", "live", "v1", "") + fixture("inactive", "protected", "v1", `,"protected":true`) + fixture("inactive", "conflict", "v1", `,"size":8`),
		obj("candidate") + obj("in-use") + obj("live") + obj("protected") + fixture("ready", "conflict", "v1", `,"size":9`) + fixture("uploading", "pending", "v1", "") + fixture("unverified", "not-verified", "v1", "") + strings.Replace(obj("auth"), "confirmed", "unknown", 1) + strings.Replace(obj("recent"), "true", "false", 1) + fixture("ready", "in-use", "v2", "") + obj("same") + strings.Replace(obj("same"), `"bucket":"b"`, `"bucket":"c"`, 1) + obj("duplicate") + obj("duplicate") + fixture("ready", "shared", "v1", `,"shared":true`),
	}
	r, err := readTest(rows, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if !r.ReviewEnabled || r.Review.Count != 2 || r.Identities != 15 {
		t.Fatalf("unexpected report: %+v", r)
	}
	for code, count := range map[string]int{"same_key_other_bucket": 2, "metadata_conflict": 2, "active_reference": 1, "shared": 2, "protected": 1, "missing_object": 1, "authorization_unconfirmed": 1, "incomplete_upload": 2, "retention_unconfirmed": 1, "asset_retained": 2} {
		if got := r.Findings[code]; got == nil || got.Count != count {
			t.Errorf("%s: got %+v, want %d", code, got, count)
		}
	}
	split, err := readTest(rows, 7, true)
	if err != nil || !reflect.DeepEqual(r, split) {
		t.Fatal("partitioned and single-pass reports differ")
	}
	data, _ := json.Marshal(r)
	for _, s := range []string{"in-use", "candidate", "duplicate", "https://"} {
		if bytes.Contains(data, []byte(s)) {
			t.Errorf("raw data in output")
		}
	}
}

func TestIncompleteManifestsDisableReview(t *testing.T) {
	rows := [3]string{"", "", fixture("ready", "standalone", "v1", "")}
	r, err := readTest(rows, 1, false)
	if err != nil || r.ReviewEnabled || r.Review.Count != 0 {
		t.Fatal("default mode must withhold candidates")
	}
	rows[refs] = fixture("active", "", "v1", "") + fixture("active", "unknown-version", "latest", "") + fixture("active", "https://hidden.example/private?sig=do-not-print", "v1", "")
	r, err = readTest(rows, 3, true)
	if err != nil || r.ReviewEnabled || r.Unresolved != 3 || r.Review.Count != 0 || r.RowIssues["unknown_version"].Count != 1 {
		t.Fatalf("incomplete manifest: %+v %v", r, err)
	}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "hidden.example") {
		t.Fatal("URL leaked")
	}
}

func TestInvalidInputDoesNotEcho(t *testing.T) {
	for _, raw := range []string{`{"url":"https://sensitive.example"}`, `{"state":"ready","key":"sensitive","protected":true,"protected":false}`, `{"state":"ready","protected":null}`, `{"state":"ready","size":-1}`, "sensitive", strings.Repeat("x", 1024*1024)} {
		r, err := readTest([3]string{"", "", raw}, 1, true)
		if err == nil || r != nil || strings.Contains(err.Error(), "sensitive") {
			t.Fatal("invalid record emitted data")
		}
	}
	for _, arg := range []string{"-sensitive", "-objects=https://sensitive.example"} {
		var out bytes.Buffer
		if err := run([]string{arg}, &out); err == nil || out.Len() != 0 || strings.Contains(err.Error(), "sensitive") {
			t.Fatal("unsafe error")
		}
	}
}

func TestChangedManifestRejectsReport(t *testing.T) {
	n := 0
	r, err := inventory(options{files: kinds, parts: 2, complete: true}, func(name string) (io.ReadCloser, error) {
		var s string
		if name == "objects" {
			n++
			s = fixture("ready", "object", "v1", "")
			if n == 2 {
				s = fixture("ready", "other", "v1", "")
			}
		}
		return io.NopCloser(strings.NewReader(s)), nil
	})
	if err == nil || r != nil {
		t.Fatal("inconsistent manifest")
	}
}
