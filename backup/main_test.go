package main

import (
	"strings"
	"testing"
	"time"
)

func TestIntervalForSize(t *testing.T) {
	cases := []struct {
		sizeKB int64
		want   time.Duration
	}{
		{0, time.Hour},
		{10 * 1024, time.Hour},
		{10*1024 + 1, 23 * time.Hour},
		{100 * 1024, 23 * time.Hour},
		{100*1024 + 1, 71 * time.Hour},
		{500 * 1024, 71 * time.Hour},
		{500*1024 + 1, 167 * time.Hour},
	}
	for _, tc := range cases {
		if got := intervalForSize(tc.sizeKB); got != tc.want {
			t.Errorf("intervalForSize(%d) = %s, want %s", tc.sizeKB, got, tc.want)
		}
	}
}

func TestMaxIncrementsForSize(t *testing.T) {
	cases := []struct {
		sizeKB int64
		want   int
	}{
		{10 * 1024, 30},
		{100 * 1024, 14},
		{500 * 1024, 6},
		{500*1024 + 1, 4},
	}
	for _, tc := range cases {
		if got := maxIncrementsForSize(tc.sizeKB); got != tc.want {
			t.Errorf("maxIncrementsForSize(%d) = %d, want %d", tc.sizeKB, got, tc.want)
		}
	}
}

func TestMaskRepoName(t *testing.T) {
	if got := maskRepoName("mrai-me/secret-repo"); got != "mrai-me/******" {
		t.Fatalf("maskRepoName = %q", got)
	}
	if got := maskRepoName("secret-repo"); got != "******" {
		t.Fatalf("maskRepoName without owner = %q", got)
	}
}

func TestRedactRepo(t *testing.T) {
	tgt := target{owner: "mrai-me", name: "secret-repo"}
	msg := "clone https://github.com/mrai-me/secret-repo.git failed: key state/mrai-me/secret-repo.json"
	got := redactRepo(tgt, msg)
	if strings.Contains(got, "secret-repo") {
		t.Fatalf("redacted message still contains repository name: %q", got)
	}
	if !strings.Contains(got, "mrai-me/******") {
		t.Fatalf("redacted message missing mask: %q", got)
	}
}
