package main

import (
	"reflect"
	"testing"
)

func TestMergeRanges(t *testing.T) {
	in := []addrRange{{0x30, 0x40}, {0x10, 0x20}, {0x18, 0x28}, {0x100, 0x110}, {0x44, 0x50}}
	got := mergeRanges(in, 16)
	want := []addrRange{{0x10, 0x28}, {0x30, 0x40}, {0x44, 0x50}, {0x100, 0x110}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merge: got %x, want %x", got, want)
	}
	// at most 2: the smallest gaps (0x40..0x44, then 0x28..0x30) are closed
	got = mergeRanges(want, 2)
	want = []addrRange{{0x10, 0x50}, {0x100, 0x110}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("limit: got %x, want %x", got, want)
	}
}

func TestRLEDecode(t *testing.T) {
	for in, want := range map[string]string{
		"OK":      "OK",
		"0* ":     "0000",
		"ab0*\"f": "ab000000f",
		"1234":    "1234",
		"0*\x7e":  repeat("0", 98),
	} {
		if got := rleDecode(in); got != want {
			t.Errorf("rleDecode(%q) = %q, want %q", in, got, want)
		}
	}
}

func repeat(s string, n int) string {
	r := ""
	for i := 0; i < n; i++ {
		r += s
	}
	return r
}
