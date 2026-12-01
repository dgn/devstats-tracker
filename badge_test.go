package main

import (
	"image/color"
	"testing"
)

var testThresholds = func() []Threshold {
	ts, err := buildThresholds(map[int]string{
		10: "#2e7d32",
		5:  "#ffd60a",
		1:  "#ef6c00",
		0:  "#c62828",
	})
	if err != nil {
		panic(err)
	}
	return ts
}()

func TestThresholdFor(t *testing.T) {
	tests := []struct {
		count int
		want  color.RGBA
	}{
		{0, mustHex(t, "#c62828")},
		{1, mustHex(t, "#ef6c00")},
		{4, mustHex(t, "#ef6c00")},
		{5, mustHex(t, "#ffd60a")},
		{9, mustHex(t, "#ffd60a")},
		{10, mustHex(t, "#2e7d32")},
		{42, mustHex(t, "#2e7d32")},
	}
	for _, tt := range tests {
		if got := thresholdFor(testThresholds, tt.count).Bg; got != tt.want {
			t.Errorf("count %d: got %v, want %v", tt.count, got, tt.want)
		}
	}
}

func TestBuildThresholds(t *testing.T) {
	ts, err := buildThresholds(map[int]string{
		100: "#000000",
		0:   "#ffffff",
		7:   "#123456",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ts) != 3 {
		t.Fatalf("got %d thresholds, want 3", len(ts))
	}
	for i := 1; i < len(ts); i++ {
		if ts[i-1].Min <= ts[i].Min {
			t.Errorf("thresholds not sorted descending: %v", ts)
		}
	}
	if ts[0].Min != 100 || ts[0].Bg != (color.RGBA{0, 0, 0, 0xff}) {
		t.Errorf("unexpected highest threshold: %+v", ts[0])
	}
}

func TestBuildThresholdsRejectsBadColor(t *testing.T) {
	if _, err := buildThresholds(map[int]string{1: "nope"}); err == nil {
		t.Fatal("expected an error for an invalid color")
	}
	if _, err := buildThresholds(map[int]string{-1: "#ffffff"}); err == nil {
		t.Fatal("expected an error for a negative minimum")
	}
}

func TestContrastColor(t *testing.T) {
	if got := contrastColor(mustHex(t, "#ffd60a")); got != black {
		t.Errorf("yellow should get black text, got %v", got)
	}
	if got := contrastColor(mustHex(t, "#2e7d32")); got != white {
		t.Errorf("green should get white text, got %v", got)
	}
}

func TestRenderBadgePixmaps(t *testing.T) {
	pixmaps := renderBadgePixmaps(12, testThresholds)
	if len(pixmaps) != len(badgeSizes) {
		t.Fatalf("got %d pixmaps, want %d", len(pixmaps), len(badgeSizes))
	}
	for i, p := range pixmaps {
		if int(p.Width) != badgeSizes[i] || int(p.Height) != badgeSizes[i] {
			t.Errorf("pixmap %d: got %dx%d, want %dx%d", i, p.Width, p.Height, badgeSizes[i], badgeSizes[i])
		}
		if len(p.Data) != int(p.Width*p.Height*4) {
			t.Errorf("pixmap %d: got %d bytes, want %d", i, len(p.Data), p.Width*p.Height*4)
		}
		if p.Data[3] != 0 { // top-left corner (A,R,G,B)
			t.Errorf("pixmap %d: corner alpha = %d, want 0", i, p.Data[3])
		}
	}
}

func TestRepoGlob(t *testing.T) {
	tests := []struct {
		glob, repo string
		want       bool
	}{
		{"istio/*", "istio/istio", true},
		{"istio/*", "istio-ecosystem/foo", false},
		{"istio-ecosystem/*", "istio-ecosystem/foo", true},
		{"istio/istio", "istio/istio", true},
	}
	for _, tt := range tests {
		if got := repoMatches(tt.glob, tt.repo); got != tt.want {
			t.Errorf("%q matches %q = %v, want %v", tt.glob, tt.repo, got, tt.want)
		}
	}

	if got := normalizeRepoGlob("istio"); got != "istio/*" {
		t.Errorf("normalizeRepoGlob(istio) = %q", got)
	}
	if got := normalizeRepoGlob("istio/"); got != "istio/*" {
		t.Errorf("normalizeRepoGlob(istio/) = %q", got)
	}
	if got := normalizeRepoGlob(""); got != "" {
		t.Errorf("normalizeRepoGlob(empty) = %q, want empty", got)
	}
}

func mustHex(t *testing.T, s string) color.RGBA {
	t.Helper()
	c, err := parseHexColor(s)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
