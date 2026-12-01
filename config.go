package main

import (
	"bytes"
	"errors"
	"fmt"
	"image/color"
	"io"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const defaultInterval = 15 * time.Minute

// fileConfig is the on-disk YAML schema:
//
//	repoGlob: "istio/*"
//	branchGlob: "master|release-*"
//	events:
//	  - PushEvent
//	  - PullRequestEvent
//	thresholds:
//	  10: "#2e7d32"
//	  5:  "#ffd60a"
//	  1:  "#ef6c00"
//	  0:  "#c62828"
//	menu:
//	  Triage Issues: "https://github.com/istio/istio/issues"
//	  Review PRs: "https://github.com/istio/istio/pulls"
type fileConfig struct {
	RepoGlob   string         `yaml:"repoGlob"`
	BranchGlob string         `yaml:"branchGlob"`
	Events     []string       `yaml:"events"`
	Thresholds map[int]string `yaml:"thresholds"`
	Menu       orderedLinks   `yaml:"menu"`
}

type Link struct {
	Label string
	URL   string
}

// orderedLinks preserves YAML mapping order.
type orderedLinks []Link

func (l *orderedLinks) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("menu must be a mapping of label to URL")
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		var label, rawURL string
		if err := node.Content[i].Decode(&label); err != nil {
			return fmt.Errorf("menu label: %w", err)
		}
		if err := node.Content[i+1].Decode(&rawURL); err != nil {
			return fmt.Errorf("menu %q: %w", label, err)
		}
		label = strings.TrimSpace(label)
		if label == "" {
			return fmt.Errorf("menu label must not be empty")
		}
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("menu %q: invalid URL %q", label, rawURL)
		}
		*l = append(*l, Link{Label: label, URL: rawURL})
	}
	return nil
}

// Threshold colors the badge once the count reaches Min.
type Threshold struct {
	Min int
	Bg  color.RGBA
	Fg  color.RGBA
}

var (
	white = color.RGBA{0xff, 0xff, 0xff, 0xff}
	black = color.RGBA{0x1b, 0x1b, 0x1b, 0xff}
	gray  = color.RGBA{0x61, 0x61, 0x61, 0xff}
)

// thresholdFor returns the highest threshold whose minimum the count reaches.
func thresholdFor(ts []Threshold, count int) Threshold {
	for _, t := range ts {
		if count >= t.Min {
			return t
		}
	}
	if len(ts) == 0 {
		return Threshold{}
	}
	return ts[len(ts)-1]
}

func buildEvents(in []string) (map[string]bool, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("events is required")
	}
	out := make(map[string]bool, len(in))
	for _, e := range in {
		e = strings.TrimSpace(e)
		if e == "" {
			return nil, fmt.Errorf("events: empty event type")
		}
		out[e] = true
	}
	return out, nil
}

func buildThresholds(in map[int]string) ([]Threshold, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("thresholds is required")
	}
	ts := make([]Threshold, 0, len(in))
	hasZero := false
	for min, hex := range in {
		if min < 0 {
			return nil, fmt.Errorf("threshold %d: minimum must be >= 0", min)
		}
		if min == 0 {
			hasZero = true
		}
		bg, err := parseHexColor(hex)
		if err != nil {
			return nil, fmt.Errorf("threshold %d: %w", min, err)
		}
		ts = append(ts, Threshold{Min: min, Bg: bg, Fg: contrastColor(bg)})
	}
	if !hasZero {
		return nil, fmt.Errorf("thresholds must include a minimum of 0")
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].Min > ts[j].Min })
	return ts, nil
}

func parseHexColor(s string) (color.RGBA, error) {
	orig := s
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "#")
	switch len(s) {
	case 3:
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	case 6:
	case 8: // RRGGBBAA
	default:
		return color.RGBA{}, fmt.Errorf("invalid color %q: want #rgb, #rrggbb or #rrggbbaa", orig)
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return color.RGBA{}, fmt.Errorf("invalid color %q: %w", orig, err)
	}
	if len(s) == 8 {
		return color.RGBA{uint8(v >> 24), uint8(v >> 16), uint8(v >> 8), uint8(v)}, nil
	}
	return color.RGBA{uint8(v >> 16), uint8(v >> 8), uint8(v), 0xff}, nil
}

// contrastColor picks black or white by WCAG contrast ratio.
func contrastColor(bg color.RGBA) color.RGBA {
	if relativeLuminance(bg) > 0.1791 {
		return black
	}
	return white
}

func relativeLuminance(c color.RGBA) float64 {
	linear := func(v uint8) float64 {
		s := float64(v) / 255
		if s <= 0.04045 {
			return s / 12.92
		}
		return math.Pow((s+0.055)/1.055, 2.4)
	}
	return 0.2126*linear(c.R) + 0.7152*linear(c.G) + 0.0722*linear(c.B)
}

// splitGlobs splits a "|"-separated glob list, trimming each alternative.
func splitGlobs(pattern string) []string {
	var out []string
	for _, g := range strings.Split(pattern, "|") {
		if g = strings.TrimSpace(g); g != "" {
			out = append(out, g)
		}
	}
	return out
}

// globMatches reports whether value matches any "|"-separated path.Match glob.
func globMatches(pattern, value string) bool {
	for _, g := range splitGlobs(pattern) {
		if ok, err := path.Match(g, value); err == nil && ok {
			return true
		}
	}
	return false
}

// validateGlobs rejects empty or malformed "|"-separated glob alternatives.
func validateGlobs(name, pattern string) error {
	for _, g := range strings.Split(pattern, "|") {
		g = strings.TrimSpace(g)
		if g == "" {
			return fmt.Errorf("%s: empty alternative", name)
		}
		if _, err := path.Match(g, "x"); err != nil {
			return fmt.Errorf("invalid %s alternative %q: %w", name, g, err)
		}
	}
	return nil
}

// normalizeRepoGlob turns each bare owner ("istio") or trailing slash
// ("istio/") in a "|"-separated list into "owner/*"; globs match the full
// owner/repo.
func normalizeRepoGlob(g string) string {
	g = strings.TrimSpace(g)
	if g == "" {
		return ""
	}
	parts := strings.Split(g, "|")
	for i, p := range parts {
		p = strings.TrimSpace(p)
		switch {
		case p == "":
		case !strings.Contains(p, "/"):
			p += "/*"
		case strings.HasSuffix(p, "/"):
			p += "*"
		}
		parts[i] = p
	}
	return strings.Join(parts, "|")
}

func repoMatches(glob, repo string) bool {
	return globMatches(glob, repo)
}

// buildBranchGlob validates an optional "|"-separated list of branch globs.
// An empty value disables branch enumeration.
func buildBranchGlob(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if err := validateGlobs("branchGlob", s); err != nil {
		return "", err
	}
	return s, nil
}

// loadFileConfig reads the YAML config. An explicit path must exist. The default
// lookup tries config.yaml, then ~/.config/devstats-tracker itself as a file.
func loadFileConfig(explicit string) (fileConfig, string, error) {
	var candidates []string
	if explicit != "" {
		candidates = []string{explicit}
	} else {
		candidates = defaultConfigCandidates()
	}

	for _, p := range candidates {
		fi, err := os.Stat(p)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fileConfig{}, "", fmt.Errorf("stat config %s: %w", p, err)
			}
			if explicit != "" {
				return fileConfig{}, "", fmt.Errorf("config file %s does not exist", p)
			}
			continue
		}
		if fi.IsDir() {
			if explicit != "" {
				return fileConfig{}, "", fmt.Errorf("config path %s is a directory", p)
			}
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return fileConfig{}, "", fmt.Errorf("read config %s: %w", p, err)
		}
		var fc fileConfig
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&fc); err != nil && !errors.Is(err, io.EOF) {
			return fileConfig{}, "", fmt.Errorf("parse config %s: %w", p, err)
		}
		var extra any
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			return fileConfig{}, "", fmt.Errorf("parse config %s: multiple YAML documents are not supported", p)
		}
		return fc, p, nil
	}
	return fileConfig{}, "", nil
}

func defaultConfigCandidates() []string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		base = filepath.Join(home, ".config")
	}
	dir := filepath.Join(base, "devstats-tracker")
	return []string{filepath.Join(dir, "config.yaml"), dir}
}
