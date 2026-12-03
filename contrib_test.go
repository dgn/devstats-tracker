package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeliveringPushEvent(t *testing.T) {
	mk := func(id, eventType, head string, shas ...string) Event {
		var e Event
		e.ID = id
		e.Type = eventType
		e.Payload.Head = head
		for _, sha := range shas {
			e.Payload.Commits = append(e.Payload.Commits, struct {
				SHA string `json:"sha"`
			}{SHA: sha})
		}
		return e
	}

	events := []Event{
		mk("1", "IssuesEvent", ""),
		mk("2", "PushEvent", "aaa", "aaa", "bbb"),
		mk("3", "PushEvent", "ccc", "ccc"),
	}

	if got := deliveringPushEvent(events, "bbb"); got != "2" {
		t.Errorf("bbb delivered by %q, want 2", got)
	}
	if got := deliveringPushEvent(events, "ccc"); got != "3" {
		t.Errorf("ccc delivered by %q, want 3", got)
	}
	if got := deliveringPushEvent(events, "ddd"); got != "" {
		t.Errorf("ddd delivered by %q, want empty", got)
	}
}

func webFlow(c apiCommit) apiCommit {
	c.Commit.Committer.Email = "noreply@github.com"
	return c
}

func TestCommitByUser(t *testing.T) {
	user := func(login string) *apiUser { return &apiUser{Login: login} }
	tests := []struct {
		name   string
		commit apiCommit
		want   bool
	}{
		{"author, GitHub committed", webFlow(apiCommit{Author: user("dgn"), Committer: user("web-flow")}), true},
		{"author, GitHub committed (GraphQL: no user)", webFlow(apiCommit{Author: user("dgn")}), true},
		{"committer", apiCommit{Author: user("someone"), Committer: user("dgn")}, true},
		{"case-insensitive", webFlow(apiCommit{Author: user("DGN")}), true},
		{"author, committed by someone else", apiCommit{Author: user("dgn"), Committer: user("someone")}, false},
		{"author, unknown committer", apiCommit{Author: user("dgn")}, false},
		{"neither", webFlow(apiCommit{Author: user("someone"), Committer: user("web-flow")}), false},
		{"nil users", apiCommit{}, false},
	}
	for _, tt := range tests {
		if got := commitByUser(tt.commit, "dgn"); got != tt.want {
			t.Errorf("%s: commitByUser = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestDayBounds(t *testing.T) {
	start, end := dayBounds("2026-11-30")
	if start.UTC().Format("2006-01-02T15:04:05Z07:00") != "2026-11-30T00:00:00Z" {
		t.Errorf("start = %v", start)
	}
	if end.Sub(start).Hours() != 24 {
		t.Errorf("end-start = %v", end.Sub(start))
	}
}

func TestSortedCounts(t *testing.T) {
	got := sortedCounts(map[string]int{"a": 2, "b": 5, "c": 2})
	if len(got) != 3 || got[0].name != "b" || got[1].name != "a" || got[2].name != "c" {
		t.Errorf("unexpected order: %+v", got)
	}
}

func mkEvent(id, typ, repo, createdAt string, size int, shas ...string) Event {
	var e Event
	e.ID = id
	e.Type = typ
	e.CreatedAt = createdAt
	e.Repo.Name = repo
	e.Payload.Size = size
	for _, sha := range shas {
		e.Payload.Commits = append(e.Payload.Commits, struct {
			SHA string `json:"sha"`
		}{SHA: sha})
	}
	return e
}

func TestAssembleCounts(t *testing.T) {
	const day = "2026-11-30"
	cfg := Config{
		RepoGlob: "o/*",
		Events:   map[string]bool{"PushEvent": true, "IssuesEvent": true},
	}

	push := mkEvent("p1", "PushEvent", "o/r", day+"T10:00:00Z", 1, "aaa")
	push.Payload.Head = "ddd" // head is not in the payload commit list
	issue := mkEvent("i1", "IssuesEvent", "o/r", day+"T11:00:00Z", 0)
	oldPush := mkEvent("oldpush", "PushEvent", "o/r", "2026-11-20T10:00:00Z", 1, "bbb")
	oldPush.Payload.Head = "bbb"

	commits := []commitRef{
		{SHA: "aaa", Repo: "o/r"}, // delivered by the user's own push: skipped
		{SHA: "bbb", Repo: "o/r"}, // delivered by oldpush: counted as that event
		{SHA: "ccc", Repo: "o/r"}, // not in any feed: counted as a commit
		{SHA: "ddd", Repo: "o/r"}, // delivers p1, already counted: skipped
	}
	repoEvents := func(string) []Event { return []Event{push, oldPush} }

	res := Result{ByType: map[string]int{}, ByRepo: map[string]int{}}
	assembleCounts(&res, cfg, []Event{push, issue}, commits, repoEvents)

	if res.EventCount != 2 {
		t.Errorf("EventCount = %d, want 2", res.EventCount)
	}
	if res.CommitCount != 4 {
		t.Errorf("CommitCount = %d, want 4", res.CommitCount)
	}
	if res.CommitEvents != 2 {
		t.Errorf("CommitEvents = %d, want 2", res.CommitEvents)
	}
	if res.Total != 4 {
		t.Errorf("Total = %d, want 4", res.Total)
	}
	if res.ByType["PushEvent"] != 1 || res.ByType["IssuesEvent"] != 1 || res.ByType["commit push events"] != 2 {
		t.Errorf("ByType = %v", res.ByType)
	}
	if res.ByRepo["o/r"] != 4 {
		t.Errorf("ByRepo[o/r] = %d, want 4", res.ByRepo["o/r"])
	}
	if len(res.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", res.Warnings)
	}
}

func TestAssembleCountsWarnsOnTruncatedPush(t *testing.T) {
	cfg := Config{RepoGlob: "o/*", Events: map[string]bool{"PushEvent": true}}
	push := mkEvent("p1", "PushEvent", "o/r", "2026-11-30T10:00:00Z", 25, "aaa")

	res := Result{ByType: map[string]int{}, ByRepo: map[string]int{}}
	assembleCounts(&res, cfg, []Event{push}, nil, func(string) []Event { return nil })

	if len(res.Warnings) != 1 {
		t.Fatalf("warnings = %v, want one truncation warning", res.Warnings)
	}
}

// Pages repeat events as the feed shifts; each event must be kept once.
func TestFetchEventPagesReadsAllPages(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "requests")
	t.Setenv("FAKE_GH_MARKER", marker)
	script := filepath.Join(dir, "gh")
	body := `#!/bin/sh
echo "$*" >> "$FAKE_GH_MARKER"
echo '[[{"id":"a","created_at":"2026-11-30T09:01:15Z"},{"id":"b","created_at":"2026-11-27T23:22:26Z"}],[{"id":"b","created_at":"2026-11-27T23:22:26Z"},{"id":"c","created_at":"2026-11-30T09:00:35Z"}]]'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	evs, err := fetchEventPages(context.Background(), Config{GhBin: script}, "/users/x/events")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range evs {
		ids = append(ids, e.ID)
	}
	if got, want := strings.Join(ids, ","), "a,b,c"; got != want {
		t.Errorf("event IDs = %s, want %s", got, want)
	}
	reqs, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(reqs), "--paginate") {
		t.Errorf("request %q does not paginate", reqs)
	}
}

func TestFetchBranchCommitsBatch(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "requests")
	t.Setenv("FAKE_GH_MARKER", marker)
	script := filepath.Join(dir, "gh")
	body := `#!/bin/sh
echo "$*" >> "$FAKE_GH_MARKER"
case "$*" in
*graphql*)
  cat <<'JSON'
{"data":{"repository":{
  "b0":{"target":{"history":{"pageInfo":{"hasNextPage":false},"nodes":[
    {"oid":"aaa","author":{"user":{"login":"dgn"}},"committer":{"user":null,"email":"noreply@github.com"}}]}}},
  "b1":{"target":{"history":{"pageInfo":{"hasNextPage":false},"nodes":[
    {"oid":"bbb","author":{"user":{"login":"someone"}},"committer":{"user":{"login":"DGN"}}}]}}},
  "b2":{"target":{"history":{"pageInfo":{"hasNextPage":true},"nodes":[]}}}
}}}
JSON
  ;;
*)
  printf '[[{"sha":"ccc","author":{"login":"dgn"},"committer":{"login":"web-flow"},"commit":{"committer":{"email":"noreply@github.com"}}}]]'
  ;;
esac
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	start, end := dayBounds("2026-11-30")
	byBranch, warns := fetchBranchCommitsBatch(context.Background(), Config{GhBin: script}, "o/r",
		[]string{"master", "release-1.0", "release-2.0"}, start, end)
	if len(warns) != 0 {
		t.Fatalf("warnings = %v, want none", warns)
	}

	// master and release-1.0 come from the batch; release-2.0 overflowed 100
	// commits and must fall back to the REST listing.
	if got := byBranch["master"]; len(got) != 1 || got[0].SHA != "aaa" || got[0].Author.Login != "dgn" {
		t.Errorf("master commits = %+v", got)
	}
	if got := byBranch["release-1.0"]; len(got) != 1 || got[0].SHA != "bbb" || got[0].Committer.Login != "DGN" {
		t.Errorf("release-1.0 commits = %+v", got)
	}
	if got := byBranch["release-2.0"]; len(got) != 1 || got[0].SHA != "ccc" || got[0].Author.Login != "dgn" {
		t.Errorf("release-2.0 commits = %+v", got)
	}

	reqs, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(reqs)), "\n")
	graphql, rest := 0, 0
	for _, l := range lines {
		switch {
		case strings.Contains(l, "graphql"):
			graphql++
		case strings.Contains(l, "/commits?"):
			rest++
		}
	}
	if graphql != 1 || rest != 1 {
		t.Errorf("made %d graphql and %d REST commit calls, want 1 and 1: %q", graphql, rest, reqs)
	}
}

func TestReposNeedingFeeds(t *testing.T) {
	own := map[string]struct{}{"aaa": {}}
	commits := []commitRef{
		{SHA: "aaa", Repo: "o/own"},
		{SHA: "bbb", Repo: "o/other"},
		{SHA: "ccc", Repo: "o/other"},
	}
	got := reposNeedingFeeds(commits, own)
	if len(got) != 1 || got[0] != "o/other" {
		t.Errorf("reposNeedingFeeds = %v, want [o/other]", got)
	}
	if got := reposNeedingFeeds(nil, own); len(got) != 0 {
		t.Errorf("reposNeedingFeeds(nil) = %v, want none", got)
	}
}

func TestFeedCoverageWarning(t *testing.T) {
	events := []Event{
		mkEvent("2", "IssuesEvent", "o/r", "2026-02-01T00:00:00Z", 0),
		mkEvent("1", "IssuesEvent", "o/r", "2026-01-15T00:00:00Z", 0),
	}
	if feedCoverageWarning(events, "2026-01-01") == "" {
		t.Error("expected a warning when the day predates the feed")
	}
	if feedCoverageWarning(events, "2026-01-15") != "" {
		t.Error("expected no warning when the day is covered")
	}
	if feedCoverageWarning(nil, "2026-01-01") != "" {
		t.Error("expected no warning for an empty feed")
	}
}
