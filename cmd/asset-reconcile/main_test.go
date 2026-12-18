package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProofMustBeCompleteAndConsistent(t *testing.T) {
	entry := evidence{URL: hash("url"), Identity: hash("identity"), State: "verified", Checksum: hash("file"), Size: 5}
	line := func(v evidence) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	if p, err := readProof(strings.NewReader(line(entry) + line(entry))); err != nil || len(p) != 1 || p[entry.URL] != entry {
		t.Fatal("expected one verified object")
	}
	for _, change := range []func(*evidence){
		func(e *evidence) { e.Size++ }, func(e *evidence) { e.Size = 0 }, func(e *evidence) { e.Identity = hash("other") },
		func(e *evidence) { e.State = "pending" }, func(e *evidence) { e.Checksum = strings.Repeat("0", 64) },
		func(e *evidence) { e.URL = "url" },
	} {
		bad := entry
		change(&bad)
		if _, err := readProof(strings.NewReader(line(entry) + line(bad))); err == nil {
			t.Fatal("accepted invalid or conflicting evidence")
		}
	}
}

func TestMatchRequiresExactNamespaceAndKey(t *testing.T) {
	const base = "https://cdn.example.invalid/studio/"
	const name = "images/photo.jpg"
	inv := inventory{base: base, prefix: "studio/", endpoint: "region.example.invalid", bucket: "fixtures", proof: map[string]evidence{}}
	for _, rel := range []string{name, "../" + name, "/" + name, name + "?v=1", "images%2Fphoto.jpg", name + "#fragment"} {
		url := base + rel
		e := evidence{URL: hash(url), Identity: hash(strings.Join([]string{"oss", inv.endpoint, inv.bucket, inv.prefix + rel}, "\x00")), State: "verified", Checksum: hash("file"), Size: 5}
		inv.proof[e.URL] = e
		f, ok := inv.match(url, rel)
		if ok != (rel == name) || ok && (f.StorageKey != inv.prefix+name || f.Checksum != e.Checksum || f.URLHash != e.URL) {
			t.Errorf("unexpected match for %q", rel)
		}
	}
	if _, ok := inv.match(base+name, "images/other.jpg"); ok {
		t.Fatal("accepted a different key")
	}
	inv.bucket = "another"
	if _, ok := inv.match(base+name, name); ok {
		t.Fatal("accepted another bucket")
	}
}
