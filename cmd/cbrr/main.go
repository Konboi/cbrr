package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

func main() {
	ctx, stop := signalContext()
	defer stop()

	opts, err := parseOptions()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error parsing flags: %v\n", err)
		os.Exit(2)
	}
	if err := run(ctx, opts); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func signalContext() (context.Context, context.CancelFunc) {
	ctx := context.Background()
	return signal.NotifyContext(ctx, os.Interrupt)
}

type options struct {
	limit  int
	pr     int
	cbPath string
	config string
	useFZF bool
}

type Config struct {
	Profiles map[string]string `json:"profiles"`
}

var errSelectionAborted = errors.New("selection aborted")

func parseOptions() (options, error) {
	opts := options{}
	flag.IntVar(&opts.limit, "limit", 30, "maximum number of pull requests to fetch")
	flag.IntVar(&opts.pr, "pr", 0, "pull request number to inspect directly")
	flag.StringVar(&opts.cbPath, "cb", "", "path to the cb binary (defaults to $CBRR_CB_PATH or 'cb')")
	flag.StringVar(&opts.config, "config", "", "path to config file (defaults to $CBRR_CONFIG or ~/.config/cbrr/config.json)")
	flag.BoolVar(&opts.useFZF, "fzf", true, "use fzf for pull-request selection when available")
	flag.Parse()
	if opts.limit <= 0 {
		return opts, fmt.Errorf("limit must be positive")
	}
	if opts.cbPath == "" {
		if env := os.Getenv("CBRR_CB_PATH"); env != "" {
			opts.cbPath = env
		} else {
			opts.cbPath = "cb"
		}
	}
	return opts, nil
}

func loadConfig(path string) (Config, error) {
	cfg := Config{}
	resolved := path
	if resolved == "" {
		if env := os.Getenv("CBRR_CONFIG"); env != "" {
			resolved = env
		} else if def, err := defaultConfigPath(); err == nil {
			resolved = def
		}
	}
	if resolved == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("load config %s: %w", resolved, err)
	}
	if len(data) == 0 {
		return cfg, nil
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", resolved, err)
	}
	return cfg, nil
}

func defaultConfigPath() (string, error) {
	if env := os.Getenv("XDG_CONFIG_HOME"); env != "" {
		return filepath.Join(env, "cbrr", "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "cbrr", "config.json"), nil
}

func (c Config) profileForCheck(name string) string {
	if len(c.Profiles) == 0 {
		return ""
	}
	return c.Profiles[name]
}

func run(ctx context.Context, opts options) error {
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	cfg, err := loadConfig(opts.config)
	if err != nil {
		return err
	}
	useFZF := opts.useFZF && hasCommand("fzf")

	var pr PullRequest
	if opts.pr > 0 {
		pr = PullRequest{Number: opts.pr, Title: fmt.Sprintf("PR #%d", opts.pr)}
	} else {
		prs, err := fetchPullRequests(ctx, wd, opts.limit)
		if err != nil {
			return err
		}
		if len(prs) == 0 {
			return errors.New("no pull requests found")
		}
		pr, err = selectPullRequest(ctx, prs, useFZF)
		if err != nil {
			return err
		}
	}

	fmt.Printf("Selected PR #%d\n", pr.Number)

	checks, err := fetchChecks(ctx, wd, pr.Number)
	if err != nil {
		return err
	}
	printCodeBuildStatuses(checks, cfg)

	builds := collectFailingBuilds(checks, cfg)
	if len(builds) == 0 {
		fmt.Println("No failing AWS CodeBuild checks detected. Nothing to do.")
		return nil
	}

	chosen, err := selectBuild(builds)
	if err != nil {
		return err
	}

	fmt.Printf("\nInspecting build %s from check %s\n", chosen.BuildID, chosen.CheckName)
	env := profileEnv(chosen.Profile)
	if err := runCB(ctx, wd, opts.cbPath, env, "less", chosen.BuildID); err != nil {
		return err
	}

	rerun, err := confirmRerun(chosen.BuildID)
	if err != nil {
		return err
	}
	if !rerun {
		return nil
	}

	fmt.Printf("\nTriggering rerun for %s\n", chosen.BuildID)
	return runCB(ctx, wd, opts.cbPath, env, "rerun", chosen.BuildID)
}

type PullRequest struct {
	Number     int
	Title      string
	HeadRef    string
	Author     string
	UpdatedAgo string
}

type ghPullRequest struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	HeadRefName string    `json:"headRefName"`
	Author      ghAuthor  `json:"author"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type ghAuthor struct {
	Login string `json:"login"`
}

func fetchPullRequests(ctx context.Context, dir string, limit int) ([]PullRequest, error) {
	args := []string{"pr", "list", "--limit", strconv.Itoa(limit), "--json", "number,title,headRefName,author,updatedAt"}
	out, err := runCommand(ctx, dir, "gh", args...)
	if err != nil {
		return nil, err
	}
	var raw []ghPullRequest
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("parse gh pr list output: %w", err)
	}
	prs := make([]PullRequest, 0, len(raw))
	now := time.Now()
	for _, pr := range raw {
		updatedAgo := "unknown"
		if !pr.UpdatedAt.IsZero() {
			diff := now.Sub(pr.UpdatedAt)
			if diff < 0 {
				diff = -diff
			}
			updatedAgo = humanDuration(diff) + " ago"
		}
		prs = append(prs, PullRequest{
			Number:     pr.Number,
			Title:      pr.Title,
			HeadRef:    pr.HeadRefName,
			Author:     pr.Author.Login,
			UpdatedAgo: updatedAgo,
		})
	}
	return prs, nil
}

func humanDuration(d time.Duration) string {
	if d <= time.Minute {
		return "1m"
	}
	units := []struct {
		dur   time.Duration
		label string
	}{
		{time.Hour * 24 * 30, "mo"},
		{time.Hour * 24 * 7, "w"},
		{time.Hour * 24, "d"},
		{time.Hour, "h"},
		{time.Minute, "m"},
	}
	parts := make([]string, 0, 2)
	remain := d
	for _, u := range units {
		if remain >= u.dur {
			value := remain / u.dur
			parts = append(parts, fmt.Sprintf("%d%s", value, u.label))
			remain -= value * u.dur
		}
		if len(parts) == 2 {
			break
		}
	}
	if len(parts) == 0 {
		return "<1m"
	}
	return strings.Join(parts, " ")
}

func selectPullRequest(ctx context.Context, prs []PullRequest, useFZF bool) (PullRequest, error) {
	if useFZF {
		pr, err := selectPullRequestFZF(ctx, prs)
		if err == nil {
			return pr, nil
		}
		if errors.Is(err, errSelectionAborted) {
			return PullRequest{}, err
		}
		fmt.Fprintf(os.Stderr, "warning: fzf selection failed, falling back to basic selector: %v\n", err)
	}
	return selectPullRequestManual(prs)
}

func selectPullRequestFZF(ctx context.Context, prs []PullRequest) (PullRequest, error) {
	if len(prs) == 0 {
		return PullRequest{}, errors.New("no pull requests to select")
	}
	var input bytes.Buffer
	for _, pr := range prs {
		fmt.Fprintf(&input, "%d\t#%d %s | branch: %s | author: %s | updated: %s\n",
			pr.Number, pr.Number, oneLine(truncate(pr.Title, 120)), pr.HeadRef, pr.Author, pr.UpdatedAgo)
	}
	cmd := exec.CommandContext(ctx, "fzf",
		"--with-nth=2..",
		"--prompt", "PR> ",
		"--header", "Type to filter, Enter to select, ESC to cancel",
		"--tiebreak=index",
	)
	cmd.Stdin = bytes.NewReader(input.Bytes())
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			if exitErr.ExitCode() == 130 {
				return PullRequest{}, errSelectionAborted
			}
		}
		return PullRequest{}, err
	}
	line := strings.TrimSpace(out.String())
	if line == "" {
		return PullRequest{}, errSelectionAborted
	}
	parts := strings.SplitN(line, "\t", 2)
	if len(parts) == 0 {
		return PullRequest{}, errSelectionAborted
	}
	num, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return PullRequest{}, fmt.Errorf("parse selection %q: %w", line, err)
	}
	if pr, ok := findPullRequest(prs, num); ok {
		return pr, nil
	}
	return PullRequest{}, fmt.Errorf("selected PR #%d not found", num)
}

func selectPullRequestManual(prs []PullRequest) (PullRequest, error) {
	prompter := newPrompter()
	filter := ""
	for {
		matches := filterPullRequests(prs, filter)
		fmt.Printf("\n--- Pull requests %s ---\n", describeFilter(filter))
		if len(matches) == 0 {
			fmt.Println("No matches. Type a new search term or 'q' to quit.")
		} else {
			printPullRequests(matches)
		}
		input, err := prompter.ask(buildPRPrompt(filter, len(matches)))
		if err != nil {
			return PullRequest{}, err
		}
		if strings.EqualFold(input, "q") {
			return PullRequest{}, errSelectionAborted
		}
		if input == "" {
			if len(matches) == 1 {
				return matches[0], nil
			}
			fmt.Println("Please enter an index, '#<pr-number>', or new filter text.")
			continue
		}
		if strings.HasPrefix(input, "#") {
			num, err := strconv.Atoi(strings.TrimPrefix(input, "#"))
			if err != nil {
				fmt.Println("Invalid PR number.")
				continue
			}
			if pr, ok := findPullRequest(prs, num); ok {
				return pr, nil
			}
			fmt.Printf("PR #%d is not in the fetched list.\n", num)
			continue
		}
		if idx, err := strconv.Atoi(input); err == nil {
			if idx >= 1 && idx <= len(matches) {
				return matches[idx-1], nil
			}
			fmt.Printf("Index must be between 1 and %d.\n", len(matches))
			continue
		}
		filter = input
	}
}

func describeFilter(filter string) string {
	if strings.TrimSpace(filter) == "" {
		return "(no filter)"
	}
	return fmt.Sprintf("matching '%s'", filter)
}

func buildPRPrompt(filter string, matchCount int) string {
	base := "Enter index (1-based)"
	if matchCount == 0 {
		base = "Type new filter"
	}
	return fmt.Sprintf("%s, '#<pr>' to jump, or text to filter [%s]: ", base, filter)
}

func filterPullRequests(prs []PullRequest, filter string) []PullRequest {
	filter = strings.ToLower(strings.TrimSpace(filter))
	if filter == "" {
		return append([]PullRequest(nil), prs...)
	}
	matches := make([]PullRequest, 0, len(prs))
	for _, pr := range prs {
		fields := []string{
			strconv.Itoa(pr.Number),
			pr.Title,
			pr.HeadRef,
			pr.Author,
		}
		for _, field := range fields {
			if strings.Contains(strings.ToLower(field), filter) {
				matches = append(matches, pr)
				break
			}
		}
	}
	return matches
}

func printPullRequests(prs []PullRequest) {
	limit := min(len(prs), 15)
	for i := 0; i < limit; i++ {
		pr := prs[i]
		fmt.Printf("[%2d] #%d %s\n    branch: %s | author: %s | updated: %s\n",
			i+1, pr.Number, truncate(pr.Title, 70), pr.HeadRef, pr.Author, pr.UpdatedAgo)
	}
	if len(prs) > limit {
		fmt.Printf("... %d more\n", len(prs)-limit)
	}
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func findPullRequest(prs []PullRequest, number int) (PullRequest, bool) {
	for _, pr := range prs {
		if pr.Number == number {
			return pr, true
		}
	}
	return PullRequest{}, false
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

type ghCheck struct {
	Name        string     `json:"name"`
	State       string     `json:"state"`
	Bucket      string     `json:"bucket"`
	Link        string     `json:"link"`
	Workflow    ghWorkflow `json:"workflow"`
	CompletedAt *time.Time `json:"completedAt"`
}

type ghWorkflow struct {
	Name string `json:"name"`
}

func (w *ghWorkflow) UnmarshalJSON(data []byte) error {
	if w == nil {
		return fmt.Errorf("ghWorkflow: nil receiver")
	}
	if len(data) == 0 || string(data) == "null" {
		*w = ghWorkflow{}
		return nil
	}
	switch data[0] {
	case '"':
		var name string
		if err := json.Unmarshal(data, &name); err != nil {
			return err
		}
		w.Name = name
		return nil
	case '[':
		var entries []string
		if err := json.Unmarshal(data, &entries); err != nil {
			return err
		}
		if len(entries) > 0 {
			w.Name = entries[0]
		} else {
			w.Name = ""
		}
		return nil
	case '{':
		type alias ghWorkflow
		var tmp alias
		if err := json.Unmarshal(data, &tmp); err != nil {
			return err
		}
		*w = ghWorkflow(tmp)
		return nil
	default:
		// Fallback to string coercion.
		var name string
		if err := json.Unmarshal(data, &name); err != nil {
			return err
		}
		w.Name = name
		return nil
	}
}

func fetchChecks(ctx context.Context, dir string, number int) ([]ghCheck, error) {
	args := []string{"pr", "checks", strconv.Itoa(number), "--json", "name,state,bucket,link,workflow,completedAt"}
	out, err := runCommand(ctx, dir, "gh", args...)
	if err != nil {
		return nil, err
	}
	var checks []ghCheck
	if err := json.Unmarshal(out, &checks); err != nil {
		return nil, fmt.Errorf("parse gh pr checks output: %w", err)
	}
	return checks, nil
}

type BuildCheck struct {
	CheckName string
	BuildID   string
	Link      string
	Finished  *time.Time
	Profile   string
}

func collectFailingBuilds(checks []ghCheck, cfg Config) []BuildCheck {
	var builds []BuildCheck
	for _, c := range checks {
		if c.Bucket != "fail" {
			continue
		}
		if !isCodeBuildCheck(c) {
			continue
		}
		id, err := parseBuildID(c.Link)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not parse build ID from %s: %v\n", c.Link, err)
			continue
		}
		builds = append(builds, BuildCheck{
			CheckName: c.Name,
			BuildID:   id,
			Link:      c.Link,
			Finished:  c.CompletedAt,
			Profile:   cfg.profileForCheck(c.Name),
		})
	}
	sort.Slice(builds, func(i, j int) bool {
		ti, tj := builds[i].finishedTimestamp(), builds[j].finishedTimestamp()
		if ti.Equal(tj) {
			return builds[i].CheckName < builds[j].CheckName
		}
		return ti.After(tj)
	})
	return builds
}

func (b BuildCheck) finishedTimestamp() time.Time {
	if b.Finished != nil {
		return *b.Finished
	}
	return time.Time{}
}

func isCodeBuildCheck(c ghCheck) bool {
	fields := []string{c.Name, c.Link}
	if c.Workflow.Name != "" {
		fields = append(fields, c.Workflow.Name)
	}
	for _, f := range fields {
		if strings.Contains(strings.ToLower(f), "codebuild") {
			return true
		}
	}
	return false
}

var buildRegex = regexp.MustCompile(`([A-Za-z0-9_-]+:[A-Za-z0-9-]{6,})`)

func parseBuildID(link string) (string, error) {
	if link == "" {
		return "", errors.New("empty link")
	}
	tried := []string{link}
	if u, err := url.Parse(link); err == nil {
		if frag := u.Fragment; frag != "" {
			if decoded, err := url.PathUnescape(frag); err == nil {
				tried = append(tried, decoded)
			}
		}
		if path := u.Path; path != "" {
			if decoded, err := url.PathUnescape(path); err == nil {
				tried = append(tried, decoded)
			}
		}
	}
	for _, candidate := range tried {
		if id := findBuildID(candidate); id != "" {
			return id, nil
		}
	}
	return "", fmt.Errorf("no build id found")
}

func findBuildID(s string) string {
	matches := buildRegex.FindAllString(s, -1)
	for _, m := range matches {
		if strings.Count(m, ":") == 1 {
			return m
		}
	}
	return ""
}

func selectBuild(builds []BuildCheck) (BuildCheck, error) {
	if len(builds) == 1 {
		return builds[0], nil
	}
	prompter := newPrompter()
	for {
		fmt.Println("\nFailing AWS CodeBuild jobs:")
		for i, b := range builds {
			desc := b.BuildID
			if b.Profile != "" {
				desc += fmt.Sprintf(" [profile %s]", b.Profile)
			}
			fmt.Printf("[%d] %s (%s)\n    %s\n", i+1, desc, b.CheckName, b.Link)
		}
		input, err := prompter.ask("Select a build by index or 'q' to quit: ")
		if err != nil {
			return BuildCheck{}, err
		}
		if strings.EqualFold(input, "q") {
			return BuildCheck{}, errSelectionAborted
		}
		idx, err := strconv.Atoi(input)
		if err != nil {
			fmt.Println("Please enter a valid integer index.")
			continue
		}
		if idx >= 1 && idx <= len(builds) {
			return builds[idx-1], nil
		}
		fmt.Printf("Index must be between 1 and %d.\n", len(builds))
	}
}

func profileEnv(profile string) map[string]string {
	if profile == "" {
		return nil
	}
	return map[string]string{"AWS_PROFILE": profile}
}

func runCB(ctx context.Context, dir, cbPath string, extraEnv map[string]string, args ...string) error {
	cmd := exec.CommandContext(ctx, cbPath, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	if env := commandEnv(extraEnv); env != nil {
		cmd.Env = env
	}
	fmt.Printf("\n$ %s %s\n", cbPath, strings.Join(args, " "))
	if profile := extraEnv["AWS_PROFILE"]; profile != "" {
		fmt.Printf("(using AWS_PROFILE=%s)\n", profile)
	}
	return cmd.Run()
}

func commandEnv(extra map[string]string) []string {
	if len(extra) == 0 {
		return nil
	}
	base := os.Environ()
	merged := make(map[string]string, len(base)+len(extra))
	for _, kv := range base {
		parts := strings.SplitN(kv, "=", 2)
		val := ""
		if len(parts) == 2 {
			val = parts[1]
		}
		merged[parts[0]] = val
	}
	for k, v := range extra {
		merged[k] = v
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	return out
}

func hasCommand(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func confirmRerun(buildID string) (bool, error) {
	prompter := newPrompter()
	for {
		input, err := prompter.ask(fmt.Sprintf("Rerun build %s? [y/N]: ", buildID))
		if err != nil {
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			return false, err
		}
		if input == "" {
			return false, nil
		}
		switch strings.ToLower(input) {
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			fmt.Println("Please answer 'y' or 'n'.")
		}
	}
}

func runCommand(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %v\n%s", name, strings.Join(args, " "), err, string(out))
	}
	return out, nil
}

type prompter struct {
	reader *bufio.Reader
}

func newPrompter() *prompter {
	return &prompter{reader: bufio.NewReader(os.Stdin)}
}

func (p *prompter) ask(prompt string) (string, error) {
	fmt.Print(prompt)
	line, err := p.reader.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && len(line) > 0 {
			return strings.TrimSpace(line), nil
		}
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func printCodeBuildStatuses(checks []ghCheck, cfg Config) {
	codeBuilds := make([]ghCheck, 0)
	for _, c := range checks {
		if isCodeBuildCheck(c) {
			codeBuilds = append(codeBuilds, c)
		}
	}
	if len(codeBuilds) == 0 {
		fmt.Println("No AWS CodeBuild checks found in this PR.")
		return
	}
	fmt.Println("\nAWS CodeBuild check statuses:")
	for _, c := range codeBuilds {
		bucket := c.Bucket
		if bucket == "" {
			bucket = strings.ToLower(c.State)
		}
		fmt.Printf("- %s: %s", c.Name, strings.ToUpper(c.State))
		if bucket != "" {
			fmt.Printf(" (%s)", bucket)
		}
		if profile := cfg.profileForCheck(c.Name); profile != "" {
			fmt.Printf(" [profile %s]", profile)
		}
		fmt.Println()
		if c.Link != "" {
			fmt.Printf("  %s\n", c.Link)
		}
	}
}
