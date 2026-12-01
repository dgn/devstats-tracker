package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// GitHub login. Validated so it can't alter the gh API path or search query.
var loginRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)

type options struct {
	user        string
	userSet     bool
	repoGlob    string
	repoGlobSet bool
	date        string
	interval    time.Duration
	ghBin       string
	configPath  string
	once        bool
}

type runtimeConfig struct {
	cfg         Config
	thresholds  []Threshold
	links       []Link
	configPath  string
	loginSource string
}

func main() {
	flagUser := flag.String("user", "", "GitHub login to count (default: $GITHUB_USER, else the gh-authenticated user)")
	flagDate := flag.String("date", "", "day to count, YYYY-MM-DD (default: today UTC)")
	flagRepoGlob := flag.String("repo-glob", "", "override the config's repoGlob")
	flagInterval := flag.Duration("interval", defaultInterval, "refresh interval")
	flagGh := flag.String("gh", "gh", "path to the gh CLI")
	flagConfig := flag.String("config", "", "YAML config path (default: ~/.config/devstats-tracker/config.yaml)")
	flagOnce := flag.Bool("once", false, "print the count and exit instead of starting the tray")
	flag.Parse()

	explicit := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	opts := options{
		user:        *flagUser,
		userSet:     explicit["user"],
		repoGlob:    *flagRepoGlob,
		repoGlobSet: explicit["repo-glob"],
		date:        *flagDate,
		interval:    *flagInterval,
		ghBin:       *flagGh,
		configPath:  *flagConfig,
		once:        *flagOnce,
	}
	if opts.interval <= 0 {
		log.Fatalf("interval must be positive, got %s", opts.interval)
	}
	if opts.ghBin == "" {
		log.Fatal("-gh must not be empty")
	}

	if opts.once {
		rt, err := loadRuntime(opts)
		if err != nil {
			log.Fatal(err)
		}
		day, err := resolveDay(opts.date)
		if err != nil {
			log.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		res, err := Fetch(ctx, rt.cfg, day)
		if err != nil {
			log.Fatalf("fetch: %v", err)
		}
		fmt.Print(res.Report())
		return
	}

	refresh := make(chan struct{}, 1)
	quit := make(chan struct{}, 1)
	tray, err := NewTray(
		nil,
		func() {
			select {
			case refresh <- struct{}{}:
			default:
			}
		},
		func() {
			select {
			case quit <- struct{}{}:
			default:
			}
		},
	)
	if err != nil {
		log.Fatalf("tray: %v", err)
	}
	defer tray.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Join workers before Close; SetMust panics on a closed connection.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		tray.Watch(ctx)
	}()
	go func() {
		defer wg.Done()
		runTray(ctx, tray, opts, refresh)
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case <-sig:
	case <-quit:
	}
	cancel()
	wg.Wait()
}

// runTray retries a broken config every 30s (showing "?"), else refreshes on the interval.
func runTray(ctx context.Context, tray *Tray, opts options, refresh <-chan struct{}) {
	var (
		loaded  bool
		rt      runtimeConfig
		lastErr string
	)

	for {
		if !loaded {
			r, err := loadRuntime(opts)
			if err != nil {
				msg := err.Error()
				if msg != lastErr {
					log.Printf("config: %v", err)
					lastErr = msg
					tray.SetMissing(msg)
				}
			} else {
				loaded = true
				lastErr = ""
				rt = r
				log.Printf("using config %s", r.configPath)
				log.Printf("GitHub login: %s (from %s)", r.cfg.Login, r.loginSource)
				tray.SetLinks(r.links)
			}
		}

		if loaded {
			refreshOnce(ctx, tray, rt.cfg, rt.thresholds, opts.date)
		}

		wait := opts.interval
		if !loaded {
			wait = 30 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-refresh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
	}
}

func loadRuntime(opts options) (runtimeConfig, error) {
	fc, configPath, err := loadFileConfig(opts.configPath)
	if err != nil {
		return runtimeConfig{}, err
	}
	if configPath == "" {
		return runtimeConfig{}, fmt.Errorf("config missing: create %s (example: dist/config.example.yaml)", opts.configHint())
	}

	glob := fc.RepoGlob
	if opts.repoGlobSet {
		glob = opts.repoGlob
	}
	glob = normalizeRepoGlob(glob)
	if glob == "" {
		return runtimeConfig{}, fmt.Errorf("%s: repoGlob is required", configPath)
	}
	if err := validateGlobs("repoGlob", glob); err != nil {
		return runtimeConfig{}, fmt.Errorf("%s: %w", configPath, err)
	}

	events, err := buildEvents(fc.Events)
	if err != nil {
		return runtimeConfig{}, fmt.Errorf("%s: %w", configPath, err)
	}
	branchGlob, err := buildBranchGlob(fc.BranchGlob)
	if err != nil {
		return runtimeConfig{}, fmt.Errorf("%s: %w", configPath, err)
	}
	thresholds, err := buildThresholds(fc.Thresholds)
	if err != nil {
		return runtimeConfig{}, fmt.Errorf("%s: %w", configPath, err)
	}
	login, source, err := resolveLogin(opts)
	if err != nil {
		return runtimeConfig{}, err
	}

	return runtimeConfig{
		cfg: Config{
			Login:      login,
			RepoGlob:   glob,
			BranchGlob: branchGlob,
			GhBin:      opts.ghBin,
			Events:     events,
		},
		thresholds:  thresholds,
		links:       fc.Menu,
		configPath:  configPath,
		loginSource: source,
	}, nil
}

func (o options) configHint() string {
	if o.configPath != "" {
		return o.configPath
	}
	if candidates := defaultConfigCandidates(); len(candidates) > 0 {
		return candidates[0]
	}
	return "~/.config/devstats-tracker/config.yaml"
}

func resolveLogin(opts options) (string, string, error) {
	login, source := opts.user, "-user"
	switch {
	case opts.userSet:
	case os.Getenv("GITHUB_USER") != "":
		login, source = os.Getenv("GITHUB_USER"), "GITHUB_USER"
	default:
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		detected, err := detectLogin(ctx, opts.ghBin)
		if err != nil {
			return "", "", fmt.Errorf("cannot determine GitHub login from gh: %w (use -user or GITHUB_USER)", err)
		}
		login, source = detected, "gh"
	}
	if login == "" {
		return "", "", fmt.Errorf("%s must not be empty", source)
	}
	if !loginRE.MatchString(login) {
		return "", "", fmt.Errorf("invalid GitHub login %q (from %s)", login, source)
	}
	return login, source, nil
}

func refreshOnce(parent context.Context, tray *Tray, cfg Config, thresholds []Threshold, fixedDay string) {
	day, err := resolveDay(fixedDay)
	if err != nil {
		log.Printf("refresh: %v", err)
		tray.SetError(err)
		return
	}

	ctx, cancel := context.WithTimeout(parent, 3*time.Minute)
	defer cancel()

	log.Printf("fetching contributions for %s (%s UTC)", cfg.Login, day)
	res, err := Fetch(ctx, cfg, day)
	if err != nil {
		log.Printf("refresh failed: %v", err)
		tray.SetError(err)
		return
	}
	tray.SetResult(res, thresholds)
	log.Print(res.Summary())
	for _, w := range res.Warnings {
		log.Printf("warning: %s", w)
	}
}

func detectLogin(ctx context.Context, ghBin string) (string, error) {
	out, err := gh(ctx, ghBin, "api", "user", "--jq", ".login")
	if err != nil {
		return "", err
	}
	login := strings.TrimSpace(string(out))
	if login == "" {
		return "", fmt.Errorf("gh returned an empty login")
	}
	return login, nil
}

func resolveDay(s string) (string, error) {
	if s == "" {
		return time.Now().UTC().Format("2006-01-02"), nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil || t.Format("2006-01-02") != s {
		return "", fmt.Errorf("date must be YYYY-MM-DD, got %q", s)
	}
	if today := time.Now().UTC().Format("2006-01-02"); s > today {
		return "", fmt.Errorf("%s is in the future", s)
	}
	return s, nil
}
