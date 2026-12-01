package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestFileConfigDecode(t *testing.T) {
	data := []byte(`repoGlob: "istio/*"
branchGlob: "master|release-*"
events:
  - PushEvent
  - IssuesEvent
thresholds:
  10: "#2e7d32"
  5: "#ffd60a"
  1: "#ef6c00"
  0: "#c62828"
menu:
  Triage Issues: "https://github.com/istio/istio/issues"
  Review PRs: "https://github.com/istio/istio/pulls"
`)
	var fc fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&fc); err != nil {
		t.Fatal(err)
	}
	if fc.RepoGlob != "istio/*" {
		t.Errorf("repoGlob = %q", fc.RepoGlob)
	}
	if fc.BranchGlob != "master|release-*" {
		t.Errorf("branchGlob = %q", fc.BranchGlob)
	}
	if len(fc.Events) != 2 || fc.Events[0] != "PushEvent" || fc.Events[1] != "IssuesEvent" {
		t.Errorf("events = %v", fc.Events)
	}
	want := map[int]string{
		10: "#2e7d32",
		5:  "#ffd60a",
		1:  "#ef6c00",
		0:  "#c62828",
	}
	if len(fc.Thresholds) != len(want) {
		t.Fatalf("got %d thresholds, want %d", len(fc.Thresholds), len(want))
	}
	for min, hex := range want {
		if fc.Thresholds[min] != hex {
			t.Errorf("threshold %d = %q, want %q", min, fc.Thresholds[min], hex)
		}
	}
	if len(fc.Menu) != 2 || fc.Menu[0].Label != "Triage Issues" || fc.Menu[1].Label != "Review PRs" {
		t.Fatalf("menu order not preserved: %+v", fc.Menu)
	}
	if fc.Menu[0].URL != "https://github.com/istio/istio/issues" {
		t.Errorf("menu URL = %q", fc.Menu[0].URL)
	}
}

func TestMenuValidation(t *testing.T) {
	for _, doc := range []string{
		"menu:\n  Bad: \"ftp://example.com\"\n",
		"menu:\n  Bad: \"https://\"\n",
		"menu:\n  Bad: \"not a url\"\n",
		"menu: [a, b]\n",
	} {
		var fc fileConfig
		if err := yaml.Unmarshal([]byte(doc), &fc); err == nil {
			t.Errorf("expected an error for %q", doc)
		}
	}
}

func TestBuildEvents(t *testing.T) {
	if _, err := buildEvents(nil); err == nil {
		t.Error("expected an error when events is missing")
	}

	got, err := buildEvents([]string{"IssuesEvent", "IssuesEvent"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got["IssuesEvent"] {
		t.Errorf("configured events = %v", got)
	}

	if _, err := buildEvents([]string{" "}); err == nil {
		t.Error("expected an error for an empty event type")
	}
}

func TestBuildBranchGlob(t *testing.T) {
	if got, err := buildBranchGlob("  "); err != nil || got != "" {
		t.Errorf("empty branchGlob = %q, %v; want disabled", got, err)
	}
	if got, err := buildBranchGlob(" master | release-* "); err != nil || got != "master | release-*" {
		t.Errorf("branchGlob = %q, %v", got, err)
	}
	for _, bad := range []string{"master|", "|master", "mas[ter"} {
		if _, err := buildBranchGlob(bad); err == nil {
			t.Errorf("expected an error for branchGlob %q", bad)
		}
	}
}

func TestRepoMatchesAlternation(t *testing.T) {
	pattern := "istio/*|kubernetes-sigs/*"
	for _, repo := range []string{"istio/istio", "kubernetes-sigs/kind"} {
		if !repoMatches(pattern, repo) {
			t.Errorf("%q should match %q", repo, pattern)
		}
	}
	for _, repo := range []string{"foo/bar", "istio"} {
		if repoMatches(pattern, repo) {
			t.Errorf("%q should not match %q", repo, pattern)
		}
	}
}

func TestNormalizeRepoGlob(t *testing.T) {
	tests := map[string]string{
		"istio":                        "istio/*",
		"istio/":                       "istio/*",
		"istio/*":                      "istio/*",
		"istio|kubernetes-sigs":        "istio/*|kubernetes-sigs/*",
		" istio/* | kubernetes-sigs/ ": "istio/*|kubernetes-sigs/*",
	}
	for in, want := range tests {
		if got := normalizeRepoGlob(in); got != want {
			t.Errorf("normalizeRepoGlob(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidateGlobs(t *testing.T) {
	if err := validateGlobs("repoGlob", "istio/*|kubernetes-sigs/*"); err != nil {
		t.Errorf("valid globs rejected: %v", err)
	}
	for _, bad := range []string{"istio/*|", "|istio/*", "istio/[x"} {
		if err := validateGlobs("repoGlob", bad); err == nil {
			t.Errorf("expected an error for repoGlob %q", bad)
		}
	}
}

func TestBranchMatches(t *testing.T) {
	pattern := "master|release-*"
	for _, branch := range []string{"master", "release-1.30", "release-1.0"} {
		if !branchMatches(pattern, branch) {
			t.Errorf("%q should match %q", branch, pattern)
		}
	}
	for _, branch := range []string{"main", "release", "feature/foo", "master-old"} {
		if branchMatches(pattern, branch) {
			t.Errorf("%q should not match %q", branch, pattern)
		}
	}
}

func TestBuildThresholdsRequiresZero(t *testing.T) {
	if _, err := buildThresholds(nil); err == nil {
		t.Error("expected an error when thresholds is missing")
	}
	if _, err := buildThresholds(map[int]string{5: "#ffffff"}); err == nil {
		t.Error("expected an error without a minimum of 0")
	}
}

func TestMenuIDs(t *testing.T) {
	tr := &Tray{links: []Link{{Label: "a"}, {Label: "b"}}}
	got := (&menuService{tray: tr}).itemIDs()
	want := []int32{menuInfo, menuLinkBase, menuLinkBase + 1, menuSeparator, menuRefresh, menuQuit}
	if len(got) != len(want) {
		t.Fatalf("itemIDs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("itemIDs = %v, want %v", got, want)
		}
	}
}

func TestFileConfigRejectsUnknownKeys(t *testing.T) {
	var fc fileConfig
	dec := yaml.NewDecoder(bytes.NewBufferString("repoGlob: \"istio/*\"\nwat: true\n"))
	dec.KnownFields(true)
	if err := dec.Decode(&fc); err == nil {
		t.Fatal("expected an error for an unknown key")
	}
}

func TestFileConfigRejectsMultipleDocuments(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte("repoGlob: \"a/*\"\n---\nrepoGlob: \"b/*\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadFileConfig(p); err == nil {
		t.Fatal("expected an error for multiple YAML documents")
	}
}

func TestParseHexColor(t *testing.T) {
	tests := []struct {
		in   string
		want [4]uint8
	}{
		{"#fff", [4]uint8{255, 255, 255, 255}},
		{"2e7d32", [4]uint8{0x2e, 0x7d, 0x32, 255}},
		{"#2e7d3280", [4]uint8{0x2e, 0x7d, 0x32, 0x80}},
	}
	for _, tt := range tests {
		got, err := parseHexColor(tt.in)
		if err != nil {
			t.Errorf("parseHexColor(%q): %v", tt.in, err)
			continue
		}
		if [4]uint8{got.R, got.G, got.B, got.A} != tt.want {
			t.Errorf("parseHexColor(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
	if _, err := parseHexColor("12"); err == nil {
		t.Error("expected an error for a short color")
	}
}

func TestResolveDay(t *testing.T) {
	if _, err := resolveDay("2999-01-01"); err == nil {
		t.Error("expected an error for a future date")
	}
	for _, s := range []string{"2026-1-2", "2026/01/02", "yesterday"} {
		if _, err := resolveDay(s); err == nil {
			t.Errorf("expected an error for %q", s)
		}
	}
	if got, err := resolveDay("2026-11-30"); err != nil || got != "2026-11-30" {
		t.Errorf("resolveDay(2026-11-30) = %q, %v", got, err)
	}
}
