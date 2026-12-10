package service

import "testing"

func TestPartialThoughtStreamsBeforeJSONCloses(t *testing.T) {
	if got := partialThought(""); got != "" {
		t.Fatalf("empty = %q", got)
	}
	if got := partialThought(`{"thought": "先看画布`); got != "先看画布" {
		t.Fatalf("open = %q", got)
	}
	got := partialThought(`{"thought":"先看画布","tool":"get_canvas"}`)
	if got != "先看画布" {
		t.Fatalf("closed = %q", got)
	}
	if got := partialThought("先看一下画布上有什么"); got != "先看一下画布上有什么" {
		t.Fatalf("plain = %q", got)
	}
	if got := partialThought(`{"reply":"好"}`); got != "" {
		t.Fatalf("no thought = %q", got)
	}
}
