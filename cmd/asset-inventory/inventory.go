package main

import (
	"crypto/sha256"
	"encoding/binary"
	"strings"
)

type row struct {
	Instance, Bucket, Key, Version, State, Authorization, Checksum string
	Size                                                           *int64
	Shared, Protected, Expired                                     bool
}

type digest = [32]byte

type counter struct {
	Count  int    `json:"count"`
	Source string `json:"example_manifest,omitempty"`
	Line   int    `json:"example_line,omitempty"`
}

func (c *counter) add(source string, line int) {
	c.Count++
	if c.Line == 0 || source < c.Source || (source == c.Source && line < c.Line) {
		c.Source, c.Line = source, line
	}
}

type report struct {
	Rows          map[string]int      `json:"rows"`
	Unresolved    int                 `json:"unresolved_rows"`
	RowIssues     map[string]*counter `json:"row_issues"`
	Identities    int                 `json:"identities"`
	Findings      map[string]*counter `json:"identity_findings"`
	Complete      bool                `json:"declared_complete"`
	ReviewEnabled bool                `json:"review_enabled"`
	Review        counter             `json:"manual_review_only"`
}

func newReport(complete bool) *report {
	return &report{Rows: map[string]int{"assets": 0, "refs": 0, "objects": 0}, RowIssues: map[string]*counter{}, Findings: map[string]*counter{}, Complete: complete}
}

func record(m map[string]*counter, issue, source string, line int) {
	if m[issue] == nil {
		m[issue] = &counter{}
	}
	m[issue].add(source, line)
}

type group struct {
	key, checksum                                        digest
	size                                                 int64
	kind, line, objectLine                               int
	liveAssets                                           int
	activeRef, shared, protected, unauthorized, conflict bool
	ready, missing, incomplete, expired                  bool
}

type location struct {
	bucket, instance   digest
	buckets, instances bool
}

type partition struct {
	index, total int
	groups       map[digest]*group
	locations    map[digest]*location
}

func newPartition(index, total int) *partition {
	return &partition{index, total, make(map[digest]*group), make(map[digest]*location)}
}

func validState(kind int, state string) bool {
	switch kind {
	case assets:
		return state == "active" || state == "trash" || state == "released"
	case refs:
		return state == "active" || state == "inactive"
	case objects:
		return state == "ready" || state == "missing" || state == "uploading" || state == "unverified"
	}
	return false
}

func unknown(s string) bool {
	if s != strings.TrimSpace(s) || strings.ContainsAny(s, "\x00\r\n\uFFFD") || strings.Contains(s, "://") {
		return true
	}
	switch strings.ToLower(s) {
	case "", "?", "-", "unknown", "null", "latest":
		return true
	}
	return false
}

func (p *partition) add(a row, kind, line int, r *report) bool {
	invalid := false
	flag := func(reason string) {
		invalid = true
		if p.index == 0 {
			record(r.RowIssues, reason, kinds[kind], line)
		}
	}
	if unknown(a.Key) {
		flag("missing_or_invalid_key")
	}
	if unknown(a.Instance) || unknown(a.Bucket) {
		flag("unknown_location")
	}
	if unknown(a.Version) {
		flag("unknown_version")
	}
	if invalid {
		if p.index == 0 {
			r.Unresolved++
		}
		return true
	}
	key := sha256.Sum256([]byte(a.Key))
	if int(binary.BigEndian.Uint32(key[:4])%uint32(p.total)) != p.index {
		return true
	}
	// 域内不使用下载域名、文件名或内容摘要关联。字段禁止 NUL，避免拼接歧义。
	id := sha256.Sum256([]byte(strings.Join([]string{a.Instance, a.Bucket, a.Key, a.Version}, "\x00")))
	g := p.groups[id]
	if g == nil {
		if len(p.groups) >= 100000 {
			return false
		}
		g = &group{key: key, kind: kind, line: line, size: -1}
		p.groups[id] = g
		b, i := sha256.Sum256([]byte(a.Bucket)), sha256.Sum256([]byte(a.Instance))
		loc := p.locations[key]
		if loc == nil {
			p.locations[key] = &location{bucket: b, instance: i}
		} else {
			loc.buckets = loc.buckets || loc.bucket != b
			loc.instances = loc.instances || loc.instance != i
		}
	}
	if a.Size != nil {
		if g.size >= 0 && g.size != *a.Size {
			g.conflict = true
		}
		g.size = *a.Size
	}
	if a.Checksum != "" {
		hash := sha256.Sum256([]byte(a.Checksum))
		if g.checksum != (digest{}) && g.checksum != hash {
			g.conflict = true
		}
		g.checksum = hash
	}
	g.unauthorized = g.unauthorized || a.Authorization != "confirmed"
	g.shared = g.shared || a.Shared
	g.protected = g.protected || a.Protected
	switch kind {
	case assets:
		if a.State != "released" {
			g.liveAssets++
		}
	case refs:
		g.activeRef = g.activeRef || a.State == "active"
	case objects:
		if g.objectLine != 0 {
			g.conflict = true
		}
		g.objectLine = line
		g.expired = a.Expired
		switch a.State {
		case "ready":
			g.ready = true
		case "missing":
			g.missing = true
		default:
			g.incomplete = true
		}
	}
	return true
}

func (p *partition) finish(r *report) {
	r.Identities += len(p.groups)
	for _, g := range p.groups {
		loc := p.locations[g.key]
		hold := false
		mark := func(reason string, yes bool) {
			if yes {
				hold = true
				record(r.Findings, reason, kinds[g.kind], g.line)
			}
		}
		mark("same_key_other_bucket", loc.buckets)
		mark("same_key_other_instance", loc.instances)
		mark("authorization_unconfirmed", g.unauthorized)
		mark("metadata_conflict", g.conflict)
		mark("missing_object", g.missing || g.objectLine == 0)
		mark("incomplete_upload", g.incomplete)
		mark("retention_unconfirmed", g.ready && !g.expired)
		mark("shared", g.shared || g.liveAssets > 1)
		mark("protected", g.protected)
		mark("asset_retained", g.liveAssets > 0)
		mark("active_reference", g.activeRef)
		if !hold && g.ready {
			r.Review.add("objects", g.objectLine)
		}
	}
}
