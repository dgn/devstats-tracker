package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Login      string
	RepoGlob   string
	BranchGlob string
	GhBin      string
	Events     map[string]bool
}

// maxParallel bounds concurrent gh invocations.
const maxParallel = 8

// maxBranchesPerQuery bounds how many branch histories one GraphQL call asks
// for, keeping query cost and response size reasonable.
const maxBranchesPerQuery = 20

type Event struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	CreatedAt string `json:"created_at"`
	Repo      struct {
		Name string `json:"name"`
	} `json:"repo"`
	Payload struct {
		Head    string `json:"head"`
		Size    int    `json:"size"`
		Commits []struct {
			SHA string `json:"sha"`
		} `json:"commits"`
	} `json:"payload"`
}

type searchCommit struct {
	SHA        string    `json:"sha"`
	Commit     gitCommit `json:"commit"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

type searchPage struct {
	Items []searchCommit `json:"items"`
}

type commitRef struct {
	SHA  string
	Repo string
}

type Result struct {
	Login        string
	Day          string
	RepoGlob     string
	Total        int
	EventCount   int
	CommitEvents int
	CommitCount  int
	ByType       map[string]int
	ByRepo       map[string]int
	Warnings     []string
}

// Fetch counts DevStats-style contributions for day: public events plus commits
// authored or committed that day, deduped through the push that delivered them.
func Fetch(ctx context.Context, cfg Config, day string) (Result, error) {
	res := Result{
		Login:    cfg.Login,
		Day:      day,
		RepoGlob: cfg.RepoGlob,
		ByType:   map[string]int{},
		ByRepo:   map[string]int{},
	}

	if len(cfg.Events) == 0 {
		return res, fmt.Errorf("no event types configured")
	}

	// The user feed and commit search are independent; run them together.
	type eventResult struct {
		events []Event
		err    error
	}
	eventCh := make(chan eventResult, 1)
	go func() {
		evs, err := fetchUserEvents(ctx, cfg, day)
		eventCh <- eventResult{events: evs, err: err}
	}()

	type searchResult struct {
		commits []commitRef
		repos   []string
		warns   []string
	}
	var searchCh chan searchResult
	if cfg.Events["PushEvent"] {
		searchCh = make(chan searchResult, 1)
		go func() {
			commits, repos, warns := searchCommits(ctx, cfg, day)
			searchCh <- searchResult{commits: commits, repos: repos, warns: warns}
		}()
	}

	er := <-eventCh
	if er.err != nil {
		return res, fmt.Errorf("fetch user events for %s: %w", cfg.Login, er.err)
	}
	events := er.events
	if w := feedCoverageWarning(events, day); w != "" {
		res.Warnings = append(res.Warnings, w)
	}

	var todays []Event
	for _, e := range events {
		if strings.HasPrefix(e.CreatedAt, day) && repoMatches(cfg.RepoGlob, e.Repo.Name) {
			todays = append(todays, e)
		}
	}

	// Commits delivered by the user's own pushes are already counted as push
	// events, so their repos' feeds are not needed to attribute them.
	ownPush := pushPayloadSHAs(todays)

	// Per-repo feed cache; a fetch failure counts as an empty feed.
	repoEventCache := make(map[string][]Event)

	// Commits count through their push event, so only when PushEvent is configured.
	var commits []commitRef
	if searchCh != nil {
		sr := <-searchCh
		commits = sr.commits
		res.Warnings = append(res.Warnings, sr.warns...)

		// Repo feeds are only needed to attribute commits the user's own
		// pushes didn't deliver; start those fetches while branch scans run.
		prefetched := make(chan struct{})
		go func() {
			defer close(prefetched)
			prefetchRepoEvents(ctx, cfg, day, reposNeedingFeeds(commits, ownPush), repoEventCache)
		}()

		if cfg.BranchGlob != "" {
			// search/commits only indexes the default branch, so scan the
			// branches that had activity since day for missed commits.
			repos := uniqueStrings(append(repoNames(todays), sr.repos...))
			branchCommits, warns := enumerateBranchCommits(ctx, cfg, day, repos)
			commits = append(commits, branchCommits...)
			res.Warnings = append(res.Warnings, warns...)
		}
		<-prefetched

		// Branch scans may have found commits in repos the prefetch above
		// didn't know about.
		prefetchRepoEvents(ctx, cfg, day, reposNeedingFeeds(commits, ownPush), repoEventCache)

		commits = dedupeCommits(commits)
		sort.Slice(commits, func(i, j int) bool {
			if commits[i].Repo != commits[j].Repo {
				return commits[i].Repo < commits[j].Repo
			}
			return commits[i].SHA < commits[j].SHA
		})
	}

	repoEvents := func(repo string) []Event {
		if evs, ok := repoEventCache[repo]; ok {
			return evs
		}
		evs, _ := fetchRepoEvents(ctx, cfg, repo, day)
		repoEventCache[repo] = evs
		return evs
	}

	assembleCounts(&res, cfg, todays, commits, repoEvents)
	return res, nil
}

func repoNames(events []Event) []string {
	names := make([]string, 0, len(events))
	for _, e := range events {
		names = append(names, e.Repo.Name)
	}
	return names
}

// pushPayloadSHAs returns the SHAs carried by the user's push events, which
// count as those push events rather than as separate commits.
func pushPayloadSHAs(events []Event) map[string]struct{} {
	shas := make(map[string]struct{})
	for _, e := range events {
		if e.Type != "PushEvent" {
			continue
		}
		for _, c := range e.Payload.Commits {
			shas[c.SHA] = struct{}{}
		}
	}
	return shas
}

// reposNeedingFeeds returns the repos of commits not delivered by the user's
// own pushes, i.e. the only ones whose event feeds can affect attribution.
func reposNeedingFeeds(commits []commitRef, ownPush map[string]struct{}) []string {
	var repos []string
	for _, c := range commits {
		if _, ok := ownPush[c.SHA]; ok {
			continue
		}
		repos = append(repos, c.Repo)
	}
	return uniqueStrings(repos)
}

func uniqueStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func dedupeCommits(refs []commitRef) []commitRef {
	seen := make(map[string]struct{}, len(refs))
	out := refs[:0]
	for _, c := range refs {
		key := c.SHA + "\t" + c.Repo
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, c)
	}
	return out
}

// prefetchRepoEvents fills cache concurrently; failures are cached as empty.
func prefetchRepoEvents(ctx context.Context, cfg Config, day string, repos []string, cache map[string][]Event) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxParallel)
	for _, repo := range repos {
		if _, ok := cache[repo]; ok {
			continue
		}
		repo := repo
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			evs, _ := fetchRepoEvents(ctx, cfg, repo, day)
			mu.Lock()
			cache[repo] = evs
			mu.Unlock()
		}()
	}
	wg.Wait()
}

// feedCoverageWarning warns when the capped, newest-first public feed doesn't
// reach back to day.
func feedCoverageWarning(events []Event, day string) string {
	if len(events) == 0 {
		return ""
	}
	if oldest := events[len(events)-1].CreatedAt; len(oldest) >= 10 && oldest[:10] > day {
		return fmt.Sprintf("public event feed only reaches back to %s; event counts for %s may be incomplete", oldest[:10], day)
	}
	return ""
}

// assembleCounts applies the counting rules; repoEvents may return nil.
func assembleCounts(res *Result, cfg Config, todays []Event, commits []commitRef, repoEvents func(string) []Event) {
	counted := cfg.Events
	eventIDs := make(map[string]struct{})
	ownPushSHAs := pushPayloadSHAs(todays)
	// Dedupe per repo, like sort -u: one push's commits count once.
	repoIDs := make(map[string]map[string]struct{})
	addRepoID := func(repo, id string) {
		ids := repoIDs[repo]
		if ids == nil {
			ids = make(map[string]struct{})
			repoIDs[repo] = ids
		}
		ids[id] = struct{}{}
	}

	truncatedPushes := 0
	for _, e := range todays {
		if counted[e.Type] {
			eventIDs["event:"+e.ID] = struct{}{}
			addRepoID(e.Repo.Name, "event:"+e.ID)
			res.ByType[e.Type]++
		}
		// Payload commits are capped at 20; size > len means SHAs are missing.
		if e.Type == "PushEvent" && e.Payload.Size > len(e.Payload.Commits) {
			truncatedPushes++
		}
	}
	res.EventCount = len(eventIDs)

	res.CommitCount = len(commits)
	commitEventIDs := make(map[string]struct{})
	for _, c := range commits {
		// Delivered by the user's own push, already counted.
		if _, ok := ownPushSHAs[c.SHA]; ok {
			continue
		}
		if id := deliveringPushEvent(repoEvents(c.Repo), c.SHA); id != "" {
			eventID := "event:" + id
			// Already counted as an event; don't double-count.
			if _, ok := eventIDs[eventID]; ok {
				continue
			}
			commitEventIDs[eventID] = struct{}{}
			addRepoID(c.Repo, eventID)
		} else {
			// No push in the feed; count the commit itself.
			commitID := "commit:" + c.SHA
			commitEventIDs[commitID] = struct{}{}
			addRepoID(c.Repo, commitID)
		}
	}
	res.CommitEvents = len(commitEventIDs)
	for repo, ids := range repoIDs {
		res.ByRepo[repo] = len(ids)
	}

	// Disjoint sets: commit IDs are prefixed, counted event IDs skipped above.
	res.Total = res.EventCount + res.CommitEvents
	if res.CommitEvents > 0 {
		res.ByType["commit push events"] = res.CommitEvents
	}
	if truncatedPushes > 0 {
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"%d push event(s) had truncated commit lists; commit counts may be approximate", truncatedPushes))
	}
}

func fetchUserEvents(ctx context.Context, cfg Config, day string) ([]Event, error) {
	return fetchEventPages(ctx, cfg, "/users/"+cfg.Login+"/events")
}

func fetchRepoEvents(ctx context.Context, cfg Config, repo, day string) ([]Event, error) {
	return fetchEventPages(ctx, cfg, "/repos/"+repo+"/events")
}

// fetchEventPages reads the whole feed (GitHub serves at most 300 events). The
// feed has no reliable order and events can arrive days late, so no page can
// prove the rest holds nothing from the day we count.
func fetchEventPages(ctx context.Context, cfg Config, path string) ([]Event, error) {
	out, err := gh(ctx, cfg.GhBin, "api", "-X", "GET", "--paginate", "--slurp", path+"?per_page=100")
	if err != nil {
		return nil, err
	}
	var pages [][]Event
	if err := json.Unmarshal(out, &pages); err != nil {
		return nil, fmt.Errorf("decode events: %w", err)
	}
	var events []Event
	seen := make(map[string]struct{})
	for _, page := range pages {
		for _, e := range page {
			// The feed shifts as events arrive, repeating events across pages.
			if _, ok := seen[e.ID]; ok {
				continue
			}
			seen[e.ID] = struct{}{}
			events = append(events, e)
		}
	}
	return events, nil
}

// searchCommits returns unique (sha, repo) commits authored or committed on day
// via the search API, which only indexes each repo's default branch. The repos
// seen are returned so branch enumeration can cover non-default branches.
func searchCommits(ctx context.Context, cfg Config, day string) ([]commitRef, []string, []string) {
	type result struct {
		qualifier string
		items     []searchCommit
		err       error
	}
	ch := make(chan result, 2)
	for _, qualifier := range []string{"author", "committer"} {
		qualifier := qualifier
		go func() {
			items, err := searchCommitsBy(ctx, cfg, qualifier, day)
			ch <- result{qualifier: qualifier, items: items, err: err}
		}()
	}

	seen := make(map[string]struct{})
	repoSet := make(map[string]struct{})
	var refs []commitRef
	var warns []string
	for i := 0; i < 2; i++ {
		r := <-ch
		if r.err != nil {
			warns = append(warns, fmt.Sprintf("search %s:%s on %s failed: %v", r.qualifier, cfg.Login, day, r.err))
			continue
		}
		for _, it := range r.items {
			if !repoMatches(cfg.RepoGlob, it.Repository.FullName) {
				continue
			}
			if r.qualifier == "author" && !it.Commit.webFlow() {
				continue
			}
			repoSet[it.Repository.FullName] = struct{}{}
			key := it.SHA + "\t" + it.Repository.FullName
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			refs = append(refs, commitRef{SHA: it.SHA, Repo: it.Repository.FullName})
		}
	}

	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Repo != refs[j].Repo {
			return refs[i].Repo < refs[j].Repo
		}
		return refs[i].SHA < refs[j].SHA
	})
	repos := make([]string, 0, len(repoSet))
	for repo := range repoSet {
		repos = append(repos, repo)
	}
	sort.Strings(repos)
	return refs, repos, warns
}

func searchCommitsBy(ctx context.Context, cfg Config, qualifier, day string) ([]searchCommit, error) {
	q := fmt.Sprintf("%s:%s committer-date:%s..%s", qualifier, cfg.Login, day, day)
	out, err := gh(ctx, cfg.GhBin, "api", "-X", "GET", "search/commits",
		"--paginate", "--slurp", "-f", "q="+q, "-f", "per_page=100")
	if err != nil {
		return nil, err
	}
	var pages []searchPage
	if err := json.Unmarshal(out, &pages); err != nil {
		return nil, fmt.Errorf("decode search/commits: %w", err)
	}
	var items []searchCommit
	for _, page := range pages {
		items = append(items, page.Items...)
	}
	return items, nil
}

// enumerateBranchCommits finds commits by cfg.Login on branches matching
// cfg.BranchGlob in repos, restricted to day.
func enumerateBranchCommits(ctx context.Context, cfg Config, day string, repos []string) ([]commitRef, []string) {
	dayStart, dayEnd := dayBounds(day)
	type result struct {
		refs  []commitRef
		warns []string
	}
	results := make([]result, len(repos))
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxParallel)
	for i, repo := range repos {
		i, repo := i, repo
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i].refs, results[i].warns = branchCommitsForRepo(ctx, cfg, repo, dayStart, dayEnd)
		}()
	}
	wg.Wait()

	var refs []commitRef
	var warns []string
	for _, r := range results {
		refs = append(refs, r.refs...)
		warns = append(warns, r.warns...)
	}
	return refs, warns
}

func branchCommitsForRepo(ctx context.Context, cfg Config, repo string, dayStart, dayEnd time.Time) ([]commitRef, []string) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" {
		return nil, nil
	}
	tips, err := fetchBranchTips(ctx, cfg, owner, name)
	if err != nil {
		return nil, []string{fmt.Sprintf("list branches for %s failed: %v", repo, err)}
	}

	// A branch whose tip predates day cannot contain a commit from day.
	var branches []string
	for _, tip := range tips {
		if !branchMatches(cfg.BranchGlob, tip.Name) {
			continue
		}
		if !tip.CommittedDate.IsZero() && tip.CommittedDate.Before(dayStart) {
			continue
		}
		branches = append(branches, tip.Name)
	}

	var refs []commitRef
	var warns []string
	for start := 0; start < len(branches); start += maxBranchesPerQuery {
		end := start + maxBranchesPerQuery
		if end > len(branches) {
			end = len(branches)
		}
		chunk := branches[start:end]
		byBranch, w := fetchBranchCommitsBatch(ctx, cfg, repo, chunk, dayStart, dayEnd)
		warns = append(warns, w...)
		for _, branch := range chunk {
			for _, c := range byBranch[branch] {
				if !commitByUser(c, cfg.Login) {
					continue
				}
				refs = append(refs, commitRef{SHA: c.SHA, Repo: repo})
			}
		}
	}
	return refs, warns
}

type apiUser struct {
	Login string `json:"login"`
}

type apiCommit struct {
	SHA       string    `json:"sha"`
	Author    *apiUser  `json:"author"`
	Committer *apiUser  `json:"committer"`
	Commit    gitCommit `json:"commit"`
}

type gitCommit struct {
	Committer struct {
		Email string `json:"email"`
	} `json:"committer"`
}

// webFlow reports whether GitHub committed it (merges in the UI or by bots
// through the API). DevStats checks the email too: GraphQL resolves no user
// for it, REST calls it web-flow.
func (c gitCommit) webFlow() bool {
	return strings.EqualFold(c.Committer.Email, "noreply@github.com")
}

type branchTip struct {
	Name          string
	CommittedDate time.Time
}

// commitByUser mirrors who DevStats credits for a commit no recorded push
// claims: the committer, or the author when GitHub committed it.
func commitByUser(c apiCommit, login string) bool {
	if c.Committer != nil && strings.EqualFold(c.Committer.Login, login) {
		return true
	}
	return c.Commit.webFlow() && c.Author != nil && strings.EqualFold(c.Author.Login, login)
}

// fetchBranchTips lists branches and their tip commit dates via GraphQL.
func fetchBranchTips(ctx context.Context, cfg Config, owner, name string) ([]branchTip, error) {
	const query = `query($owner:String!,$name:String!,$endCursor:String){repository(owner:$owner,name:$name){refs(refPrefix:"refs/heads/",first:100,after:$endCursor){pageInfo{hasNextPage endCursor} nodes{name target{... on Commit{committedDate}}}}}}`
	out, err := gh(ctx, cfg.GhBin, "api", "graphql", "--paginate", "--slurp",
		"-f", "query="+query, "-f", "owner="+owner, "-f", "name="+name)
	if err != nil {
		return nil, err
	}
	var pages []struct {
		Data struct {
			Repository struct {
				Refs struct {
					Nodes []struct {
						Name   string `json:"name"`
						Target struct {
							CommittedDate string `json:"committedDate"`
						} `json:"target"`
					} `json:"nodes"`
				} `json:"refs"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &pages); err != nil {
		return nil, fmt.Errorf("decode refs: %w", err)
	}
	var tips []branchTip
	for _, page := range pages {
		for _, n := range page.Data.Repository.Refs.Nodes {
			t, _ := time.Parse(time.RFC3339, n.Target.CommittedDate)
			tips = append(tips, branchTip{Name: n.Name, CommittedDate: t})
		}
	}
	return tips, nil
}

func fetchBranchCommits(ctx context.Context, cfg Config, repo, branch string, dayStart, dayEnd time.Time) ([]apiCommit, error) {
	q := url.Values{}
	q.Set("sha", branch)
	q.Set("since", dayStart.UTC().Format(time.RFC3339))
	q.Set("until", dayEnd.UTC().Format(time.RFC3339))
	q.Set("per_page", "100")
	out, err := gh(ctx, cfg.GhBin, "api", "--paginate", "--slurp",
		"/repos/"+repo+"/commits?"+q.Encode())
	if err != nil {
		return nil, err
	}
	var pages [][]apiCommit
	if err := json.Unmarshal(out, &pages); err != nil {
		return nil, fmt.Errorf("decode commits: %w", err)
	}
	var commits []apiCommit
	for _, page := range pages {
		commits = append(commits, page...)
	}
	return commits, nil
}

type gqlActor struct {
	User  *apiUser `json:"user"`
	Email string   `json:"email"`
}

type gqlCommit struct {
	OID       string    `json:"oid"`
	Author    *gqlActor `json:"author"`
	Committer *gqlActor `json:"committer"`
}

type gqlHistory struct {
	PageInfo struct {
		HasNextPage bool `json:"hasNextPage"`
	} `json:"pageInfo"`
	Nodes []gqlCommit `json:"nodes"`
}

// fetchBranchCommitsBatch fetches the day's commits for several branches of a
// repo in one GraphQL request, keyed by branch. A branch whose in-window
// history overflows 100 commits falls back to the paginated REST listing.
func fetchBranchCommitsBatch(ctx context.Context, cfg Config, repo string, branches []string, dayStart, dayEnd time.Time) (map[string][]apiCommit, []string) {
	byBranch := make(map[string][]apiCommit, len(branches))
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || len(branches) == 0 {
		return byBranch, nil
	}

	var q strings.Builder
	q.WriteString("query($owner:String!,$name:String!,$since:GitTimestamp!,$until:GitTimestamp!")
	for i := range branches {
		fmt.Fprintf(&q, ",$b%d:String!", i)
	}
	q.WriteString("){repository(owner:$owner,name:$name){")
	for i := range branches {
		fmt.Fprintf(&q, `b%d:ref(qualifiedName:$b%d){target{... on Commit{`+
			`history(since:$since,until:$until,first:100){`+
			`pageInfo{hasNextPage} nodes{oid author{user{login}} committer{user{login} email}}}}}}`, i, i)
	}
	q.WriteString("}}")

	args := []string{"api", "graphql", "-f", "query=" + q.String(),
		"-f", "owner=" + owner, "-f", "name=" + name,
		"-f", "since=" + dayStart.UTC().Format(time.RFC3339),
		"-f", "until=" + dayEnd.UTC().Format(time.RFC3339)}
	for i, branch := range branches {
		args = append(args, "-f", fmt.Sprintf("b%d=refs/heads/%s", i, branch))
	}
	out, err := gh(ctx, cfg.GhBin, args...)
	if err != nil {
		// Fall back to per-branch listings so a failed batch doesn't drop a repo.
		var warns []string
		for _, branch := range branches {
			commits, ferr := fetchBranchCommits(ctx, cfg, repo, branch, dayStart, dayEnd)
			if ferr != nil {
				warns = append(warns, fmt.Sprintf("list commits for %s@%s failed: %v", repo, branch, ferr))
				continue
			}
			byBranch[branch] = commits
		}
		warns = append(warns, fmt.Sprintf("batch commits for %s failed, used per-branch requests: %v", repo, err))
		return byBranch, warns
	}

	var resp struct {
		Data struct {
			Repository map[string]*struct {
				Target *struct {
					History *gqlHistory `json:"history"`
				} `json:"target"`
			} `json:"repository"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return byBranch, []string{fmt.Sprintf("decode commits for %s: %v", repo, err)}
	}

	var warns []string
	for i, branch := range branches {
		ref := resp.Data.Repository[fmt.Sprintf("b%d", i)]
		if ref == nil || ref.Target == nil || ref.Target.History == nil {
			// The branch disappeared between listing and fetching.
			continue
		}
		h := ref.Target.History
		if h.PageInfo.HasNextPage {
			commits, err := fetchBranchCommits(ctx, cfg, repo, branch, dayStart, dayEnd)
			if err != nil {
				warns = append(warns, fmt.Sprintf("list commits for %s@%s failed: %v", repo, branch, err))
				continue
			}
			byBranch[branch] = commits
			continue
		}
		commits := make([]apiCommit, 0, len(h.Nodes))
		for _, n := range h.Nodes {
			c := apiCommit{SHA: n.OID}
			if n.Author != nil {
				c.Author = n.Author.User
			}
			if n.Committer != nil {
				c.Committer = n.Committer.User
				c.Commit.Committer.Email = n.Committer.Email
			}
			commits = append(commits, c)
		}
		byBranch[branch] = commits
	}
	return byBranch, warns
}

func dayBounds(day string) (time.Time, time.Time) {
	t, err := time.Parse("2006-01-02", day)
	if err != nil {
		return time.Time{}, time.Time{}
	}
	return t, t.Add(24 * time.Hour)
}

// branchMatches reports whether branch matches any '|'-separated glob in pattern.
func branchMatches(pattern, branch string) bool {
	return globMatches(pattern, branch)
}

// deliveringPushEvent returns the push ID that delivered sha, or "" if absent.
func deliveringPushEvent(events []Event, sha string) string {
	for _, e := range events {
		if e.Type != "PushEvent" {
			continue
		}
		if e.Payload.Head == sha {
			return e.ID
		}
		for _, c := range e.Payload.Commits {
			if c.SHA == sha {
				return e.ID
			}
		}
	}
	return ""
}

func gh(ctx context.Context, bin string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("%s %s: %s", bin, strings.Join(args, " "), msg)
	}
	return out, nil
}

func (r Result) Summary() string {
	return fmt.Sprintf("%s — %d contributions for %s (UTC), repos matching %s",
		r.Login, r.Total, r.Day, r.RepoGlob)
}

func (r Result) Report() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s — DevStats-style contributions for %s (UTC), repos matching %s\n\n",
		r.Login, r.Day, r.RepoGlob)

	if r.EventCount == 0 && r.CommitEvents == 0 {
		b.WriteString("No contribution events found.\n")
	} else {
		b.WriteString("Contribution events by type:\n")
		for _, kv := range sortedCounts(r.ByType) {
			fmt.Fprintf(&b, "  %-28s %3d\n", kv.name, kv.count)
		}
		fmt.Fprintf(&b, "\n  %-28s %3d\n", "TOTAL", r.Total)
	}

	if r.EventCount > 0 || r.CommitEvents > 0 {
		b.WriteString("\nBy repository (distinct event IDs):\n")
		for _, kv := range sortedCounts(r.ByRepo) {
			fmt.Fprintf(&b, "  %-40s %3d\n", kv.name, kv.count)
		}
	}

	for _, w := range r.Warnings {
		fmt.Fprintf(&b, "\nwarning: %s\n", w)
	}
	return b.String()
}

type nameCount struct {
	name  string
	count int
}

func sortedCounts(m map[string]int) []nameCount {
	out := make([]nameCount, 0, len(m))
	for name, count := range m {
		out = append(out, nameCount{name, count})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].count != out[j].count {
			return out[i].count > out[j].count
		}
		return out[i].name < out[j].name
	})
	return out
}
