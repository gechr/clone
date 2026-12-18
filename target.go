package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gechr/clog"
	"github.com/gechr/clog/fx"
	"github.com/gechr/forge"
	xmaps "github.com/gechr/x/maps"
	xslices "github.com/gechr/x/slices"
	xsync "github.com/gechr/x/sync"
)

type repoRequest struct {
	Branch        string
	Commit        string
	Dir           string
	ExplicitOwner bool
	Host          string
	Name          string
	Owner         string
	PRHeadRef     string
	PullRequest   string
	Source        string
	Tag           string
}

type CloneTarget struct {
	BinGit       string
	BinJJ        string
	Branch       string
	Commit       string
	CustomDest   bool
	Depth        int
	Dest         string
	Filter       string
	Label        string
	Recursive    bool
	ShallowSubs  bool
	Sparse       bool
	Mirror       bool
	Owner        string
	PRLabel      string
	PRHeadRef    string
	PullRequest  string
	Repo         string
	RepoURL      string
	SingleBranch bool
	Slug         string
	Source       string
	Tag          string
	VCS          string
}

// expandMultiPR rewrites `<repo>#N,M,P-Q` tokens into separate entries per
// PR number. Single-PR references are passed through unchanged; same-repo
// dest collisions across entries get resolved later in resolveCloneTargets.
func expandMultiPR(repos []string) ([]string, error) {
	out := make([]string, 0, len(repos))
	for _, arg := range repos {
		repoText, dir, hasDir := strings.Cut(arg, "=")
		before, prPart, hasPR := strings.Cut(repoText, "#")
		if !hasPR || !isMultiPR(prPart) {
			out = append(out, arg)
			continue
		}
		if hasDir {
			return nil, fmt.Errorf("%q: =%s cannot be combined with multi-PR reference", arg, dir)
		}
		nums, err := forge.ExpandPRList(prPart)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", arg, err)
		}
		for _, num := range nums {
			out = append(out, fmt.Sprintf("%s#%d", before, num))
		}
	}
	return out, nil
}

// isMultiPR returns true when prPart uses `,` or `-` as a list/range
// separator between numbers. A leading `-` (e.g. `#-1`) is *not* multi-PR -
// it falls through to normal parsing which rejects negative numbers.
func isMultiPR(prPart string) bool {
	if prPart == "" || !isDigit(rune(prPart[0])) {
		return false
	}
	return strings.ContainsAny(prPart, ",-")
}

func parseRepoRequest(input, defaultOwner string) (repoRequest, error) {
	raw := strings.TrimSpace(input)
	if raw == "" {
		return repoRequest{}, fmt.Errorf("repository argument cannot be empty")
	}

	// The =<dir> destination suffix is clone's grammar, not the library's -
	// strip it before parsing the reference.
	repoText := raw
	dir := ""
	if left, right, ok := strings.Cut(raw, "="); ok {
		if right == "" {
			return repoRequest{}, fmt.Errorf("missing directory in %q", raw)
		}
		repoText = left
		dir = right
	}

	if req, ok := parseRepoURL(repoText); ok {
		req.Dir = dir
		return req, nil
	}

	ref, err := forge.ParseShorthand(repoText, forge.WithDefaultOwner(defaultOwner))
	if err != nil {
		return repoRequest{}, fmt.Errorf("invalid repository %q", raw)
	}
	// The library's @rev shorthand has no clone semantics yet - reject it
	// rather than silently dropping the revision.
	if ref.Rev != "" || ref.Commit != "" {
		return repoRequest{}, fmt.Errorf("invalid repository %q", raw)
	}
	if ref.Name == keywordAll && dir != "" {
		return repoRequest{}, fmt.Errorf("%q cannot be combined with =<dir>", raw)
	}
	if ref.Name == keywordAll && ref.PullRequest != "" {
		return repoRequest{}, fmt.Errorf("%q cannot be combined with PR references", keywordAll)
	}

	return repoRequest{
		ExplicitOwner: ref.ExplicitOwner,
		Owner:         ref.Owner,
		Name:          ref.Name,
		Dir:           dir,
		PullRequest:   ref.PullRequest,
	}, nil
}

func parseRepoURL(repoText string) (repoRequest, bool) {
	ref, ok := forge.ParseURL(repoText)
	if !ok {
		return repoRequest{}, false
	}
	return repoRequest{
		Branch:        ref.Branch,
		Commit:        ref.Commit,
		ExplicitOwner: ref.ExplicitOwner,
		Host:          ref.Host,
		Name:          ref.Name,
		Owner:         ref.Owner,
		PullRequest:   ref.PullRequest,
		Source:        ref.CloneURL,
		Tag:           ref.Tag,
	}, true
}

// requestRef adapts a repoRequest's coordinates to a forge.Ref for URL
// construction.
func requestRef(req repoRequest) forge.Ref {
	return forge.Ref{Host: req.Host, Owner: req.Owner, Name: req.Name}
}

// resolveDestName computes the destination directory name for a repo
// request. A trailing slash on dir means "clone into this directory" rather
// than "use this exact path" - the repo name is appended, the same
// distinction rsync makes between `dir` and `dir/`. This lets a pre-created
// empty directory (e.g. from `mktemp -d`) be used as a container rather than
// being mistaken for an already-cloned destination.
func resolveDestName(dir, name string, mirror bool) string {
	repoDirName := name
	if mirror {
		repoDirName += dotGit
	}
	switch {
	case dir == "":
		return repoDirName
	case strings.HasSuffix(dir, pathSep) || strings.HasSuffix(dir, string(filepath.Separator)):
		return filepath.Join(dir, repoDirName)
	default:
		return dir
	}
}

// resolveDestination computes a target's complete local path. OwnerDir only
// affects the default destination; an explicit =<dir> remains an exact
// per-repository override.
func resolveDestination(cli *CLI, baseDir string, req repoRequest) string {
	name := req.Name
	if req.PullRequest != "" && req.Dir == "" {
		name += "#" + req.PullRequest
	}
	destName := resolveDestName(req.Dir, name, cli.Mirror)
	if cli.OwnerDir && req.Dir == "" {
		destName = filepath.Join(req.Owner, destName)
	}
	if baseDir != "" {
		return filepath.Join(baseDir, destName)
	}
	return destName
}

const maxRepoNameBytes = 255 // common filesystem NAME_MAX for a single path component

func ensureDefaultOwner(defaultOwner string, nonGitHub bool) (string, error) {
	if defaultOwner != "" {
		return defaultOwner, nil
	}
	if nonGitHub {
		return "", fmt.Errorf("owner must be specified explicitly for non-GitHub forges")
	}
	return resolveDefaultOwner()
}

func (cli *CLI) repoListOptions() repoListOptions {
	return repoListOptions{
		IncludeArchived: cli.Archived,
		IncludeForked:   cli.Forked,
		Languages:       cli.Languages,
		Now:             time.Now(),
		Pushed:          cli.Pushed,
		Stars:           cli.StarsFilter,
		TopicFilters:    cli.TopicFilters,
		Updated:         cli.Updated,
		Visibility:      cli.Visibility,
	}
}

func resolveViewerTargets(
	ctx context.Context,
	cli *CLI,
	lister repoLister,
) ([]CloneTarget, string, error) {
	if len(cli.Repos) > 0 {
		return nil, "", fmt.Errorf(
			"--starred/--watching cannot be combined with explicit repositories",
		)
	}

	var sources []viewerSource
	if cli.Starred {
		sources = append(sources, viewerStarred)
	}
	if cli.Watching {
		sources = append(sources, viewerWatching)
	}

	envCfg, cfgErr := loadEnvConfig()
	if cfgErr != nil {
		return nil, "", cfgErr
	}

	baseDir, err := resolveBaseDirectory(cli, envCfg.TempDir)
	if err != nil {
		return nil, "", err
	}

	if cli.forge.Host == "" {
		cli.forge, _ = forge.Resolve("")
	}

	opts := cli.repoListOptions()
	var viewerRepos []repoInfo
	s := viewerSpinner(cli)
	listErr := s.Wait(ctx, func(_ context.Context) error {
		seen := make(map[string]struct{})
		for _, source := range sources {
			fetched, fetchErr := lister.ListViewerRepos(ctx, source, opts)
			if fetchErr != nil {
				return fetchErr
			}
			for _, repo := range fetched {
				key := repo.Owner + "/" + repo.Name
				if _, ok := seen[key]; ok {
					continue
				}
				seen[key] = struct{}{}
				viewerRepos = append(viewerRepos, repo)
			}
		}
		if len(viewerRepos) == 0 {
			return &userError{msg: "No repositories matched"}
		}
		return nil
	}).
		OnSuccessLevel(clog.LevelSuccess).
		Msg("Fetched")
	if listErr != nil {
		return nil, baseDir, errSilent
	}

	requests := xslices.Map(viewerRepos, func(repo repoInfo) repoRequest {
		return repoRequest{
			ExplicitOwner: true,
			Host:          cli.forge.Host,
			Owner:         repo.Owner,
			Name:          repo.Name,
		}
	})

	requests, err = applyNameFilters(requests, cli)
	if err != nil {
		return nil, baseDir, err
	}
	requests = dedupeRequests(requests, cli.forge.Host)
	if len(requests) == 0 {
		return nil, baseDir, &userError{msg: "Filter returned no repositories"}
	}

	targets, err := buildTargetsFromRequests(cli, baseDir, requests)
	if err != nil {
		return nil, baseDir, err
	}
	return targets, baseDir, nil
}

// buildTargetsFromRequests converts fully-resolved repoRequests into CloneTargets.
func buildTargetsFromRequests(
	cli *CLI,
	baseDir string,
	requests []repoRequest,
) ([]CloneTarget, error) {
	targets := make([]CloneTarget, 0, len(requests))
	for _, req := range requests {
		slug := req.Owner + "/" + req.Name
		if req.Host == "" {
			req.Host = cli.forge.Host
		}
		label := req.Name
		if req.ExplicitOwner {
			label = slug
		}
		targets = append(targets, CloneTarget{
			BinGit:       cli.binGit,
			BinJJ:        cli.binJJ,
			Branch:       requestBranch(req, cli.Branch),
			Commit:       req.Commit,
			CustomDest:   req.Dir != "" || req.PullRequest != "" || cli.OwnerDir,
			Depth:        cli.Depth,
			Dest:         resolveDestination(cli, baseDir, req),
			Filter:       cli.Filter,
			Label:        label,
			Recursive:    cli.Recursive,
			ShallowSubs:  cli.Quick,
			Sparse:       cli.Sparse,
			Mirror:       cli.Mirror,
			Owner:        req.Owner,
			PRLabel:      req.PullRequest,
			PRHeadRef:    req.PRHeadRef,
			PullRequest:  req.PullRequest,
			Repo:         req.Name,
			RepoURL:      requestRef(req).WebURL(),
			SingleBranch: cli.Quick,
			Slug:         slug,
			Source:       resolveCloneSource(cli.Method, req, cli.forge),
			Tag:          req.Tag,
			VCS:          cli.VCS,
		})
	}
	if err := detectDestinationClashes(targets); err != nil {
		return nil, err
	}
	return targets, nil
}

func viewerSpinner(cli *CLI) *fx.Builder {
	s := clog.Spinner("Fetching")
	if f := formatTopicFilters(cli.LanguageFilters); f != "" {
		s = s.Str(pluralize("language", cli.LanguageFilters), f)
	}
	if f := formatTopicFilters(cli.TopicFilters); f != "" {
		s = s.Str(pluralize("topic", cli.TopicFilters), f)
	}
	if cli.Pushed.raw != "" {
		s = s.Str("pushed", cli.Pushed.raw)
	}
	if cli.Updated.raw != "" {
		s = s.Str("updated", cli.Updated.raw)
	}
	if f := formatRangeFilter(cli.StarsFilter); f != "" {
		s = s.Str(keyStars, f)
	}
	if cli.Starred {
		s = s.Bool("starred", true)
	}
	if cli.Watching {
		s = s.Bool("watching", true)
	}
	return s
}

func resolveCloneTargets(
	ctx context.Context,
	cli *CLI,
	lister repoLister,
) ([]CloneTarget, string, error) {
	if cli.Starred || cli.Watching {
		return resolveViewerTargets(ctx, cli, lister)
	}

	repos, err := expandMultiPR(cli.Repos)
	if err != nil {
		return nil, "", err
	}
	if len(repos) == 0 &&
		(len(cli.Languages) > 0 || len(cli.Topics) > 0 || cli.Pushed.raw != "" || cli.Updated.raw != "" ||
			cli.StarsFilter.present() || cli.Owner != "") {
		repos = []string{keywordAll}
	}

	envCfg, cfgErr := loadEnvConfig()
	if cfgErr != nil {
		return nil, "", cfgErr
	}

	if cli.forge.Host == "" {
		cli.forge, _ = forge.Resolve("")
	}
	nonGitHub := cli.forge.Host != forge.HostGitHub

	defaultOwner := resolveOwnerAlias(strings.TrimSpace(cli.Owner), envCfg.OwnerAliases)
	if strings.EqualFold(defaultOwner, atMe) {
		if nonGitHub {
			return nil, "", fmt.Errorf("@me is only currently supported for GitHub hosts")
		}
		var resolved string
		resolved, err = ghOwnerLookup()
		if err != nil {
			return nil, "", err
		}
		defaultOwner = resolved
	}

	requests := make([]repoRequest, 0, len(repos))
	for _, arg := range repos {
		arg = resolveRepoAlias(arg, envCfg.RepoAliases)
		var req repoRequest
		req, err = parseRepoRequest(arg, defaultOwner)
		if err != nil {
			return nil, "", err
		}
		req.Owner = resolveOwnerAlias(req.Owner, envCfg.OwnerAliases)
		if strings.EqualFold(req.Owner, atMe) {
			if nonGitHub {
				return nil, "", fmt.Errorf(
					"@me is only currently supported for GitHub hosts",
				)
			}
			req.Owner, err = ghOwnerLookup()
			if err != nil {
				return nil, "", err
			}
		}
		if req.Owner == "" {
			defaultOwner, err = ensureDefaultOwner(defaultOwner, nonGitHub)
			if err != nil {
				return nil, "", err
			}
			req.Owner = defaultOwner
		}
		if req.Name == keywordAll && nonGitHub {
			return nil, "", fmt.Errorf(
				"%q is only currently supported for GitHub hosts",
				keywordAll,
			)
		}
		if req.PullRequest != "" && nonGitHub {
			return nil, "", fmt.Errorf(
				"PR references are only currently supported for GitHub hosts",
			)
		}
		requests = append(requests, req)
	}

	hasPR := false
	for _, req := range requests {
		if req.PullRequest != "" {
			hasPR = true
			break
		}
	}
	if hasPR && cli.Branch != "" {
		return nil, "", fmt.Errorf("--branch and PR references are mutually exclusive")
	}
	for _, req := range requests {
		if (req.Branch != "" || req.Tag != "" || req.Commit != "") && cli.Branch != "" {
			return nil, "", fmt.Errorf(
				"--branch cannot be combined with a ref URL",
			)
		}
	}
	if hasPR && cli.Mirror {
		return nil, "", fmt.Errorf("--mirror is not supported with PR references")
	}
	for _, req := range requests {
		if req.Commit != "" && cli.Mirror {
			return nil, "", fmt.Errorf("--mirror is not supported with commit URLs")
		}
	}

	baseDir, err := resolveBaseDirectory(cli, envCfg.TempDir)
	if err != nil {
		return nil, "", err
	}

	needQuery := requiresRepoQuery(cli, requests)
	repoIndex := make(map[string]map[string]repoInfo)
	if needQuery {
		opts := cli.repoListOptions()
		owners := requestedOwners(requests)
		batches := make([][]repoInfo, len(owners))
		listErr := fetchSpinner(owners, cli).Wait(ctx, func(ctx context.Context) error {
			ctx, cancel := context.WithCancelCause(ctx)
			defer cancel(nil)
			xsync.Parallel(cli.Parallelism, len(owners), func(i int) {
				if ctx.Err() != nil {
					return
				}
				repos, listErr := lister.ListOwnerRepos(ctx, owners[i], opts)
				if listErr != nil {
					cancel(listErr)
					return
				}
				if len(repos) == 0 {
					cancel(&userError{msg: "No repositories matched for " + owners[i]})
					return
				}
				batches[i] = repos
			})
			return context.Cause(ctx)
		}).OnSuccessLevel(clog.LevelSuccess).Msg("Fetched")
		if listErr != nil {
			return nil, baseDir, errSilent
		}
		for i, owner := range owners {
			index := make(map[string]repoInfo, len(batches[i]))
			for _, repo := range batches[i] {
				index[strings.ToLower(repo.Name)] = repo
			}
			repoIndex[strings.ToLower(owner)] = index
		}
	}

	selected := make([]repoRequest, 0, len(requests))
	for _, req := range requests {
		if needQuery {
			index := repoIndex[strings.ToLower(req.Owner)]
			if req.Name == keywordAll {
				for _, name := range xmaps.KeysNatural(index) {
					selected = append(
						selected,
						repoRequest{Owner: req.Owner, Name: index[name].Name},
					)
				}
				continue
			}
			if _, ok := index[strings.ToLower(req.Name)]; !ok {
				continue
			}
		}
		selected = append(selected, req)
	}

	selected, err = applyNameFilters(selected, cli)
	if err != nil {
		return nil, baseDir, err
	}

	selected = dedupeRequests(selected, cli.forge.Host)
	if len(selected) == 0 {
		return nil, baseDir, &userError{msg: "Filter returned no repositories"}
	}
	if !hasPR {
		targets, buildErr := buildTargetsFromRequests(cli, baseDir, selected)
		return targets, baseDir, buildErr
	}

	type prLookup struct {
		index  int
		number int
		info   prInfo
		err    error
	}
	var lookups []prLookup
	for i, req := range selected {
		if req.PullRequest == "" {
			continue
		}
		number, numErr := strconv.Atoi(req.PullRequest)
		if numErr != nil || number <= 0 {
			return nil, baseDir, fmt.Errorf(
				"invalid PR number %q for %s/%s",
				req.PullRequest,
				req.Owner,
				req.Name,
			)
		}
		lookups = append(lookups, prLookup{index: i, number: number})
	}
	xsync.Parallel(cli.Parallelism, len(lookups), func(i int) {
		if ctx.Err() != nil {
			return
		}
		lookup := &lookups[i]
		req := selected[lookup.index]
		lookup.info, lookup.err = lister.ResolvePR(ctx, req.Owner, req.Name, lookup.number)
	})
	if ctx.Err() != nil {
		return nil, baseDir, ctx.Err()
	}
	// Apply results and warnings in the original argument order.
	kept := selected[:0]
	for _, req := range selected {
		if req.PullRequest == "" {
			kept = append(kept, req)
			continue
		}
		info, resolveErr := lookups[0].info, lookups[0].err
		lookups = lookups[1:]
		if resolveErr != nil {
			reason := resolveErr.Error()
			if inner := errors.Unwrap(resolveErr); inner != nil {
				reason = inner.Error()
			}
			clog.Warn().
				Str("repository", req.Owner+pathSep+req.Name).
				Str("pr", req.PullRequest).
				Str("reason", reason).
				Msg("Skipping")
			continue
		}
		if len(selected) == 1 && info.State == "OPEN" && !info.IsCrossRepository {
			req.Branch = info.HeadRefName
		} else {
			req.PRHeadRef = info.HeadRefName
		}
		kept = append(kept, req)
	}
	selected = kept
	if len(selected) == 0 {
		return nil, baseDir, &userError{msg: "No pull requests resolved"}
	}

	targets, err := buildTargetsFromRequests(cli, baseDir, selected)
	return targets, baseDir, err
}

func resolveBaseDirectory(cli *CLI, tempDir string) (string, error) {
	switch {
	case cli.Temp:
		return os.MkdirTemp(tempDir, "clone-*")
	case cli.Directory != "":
		return filepath.Clean(cli.Directory), nil
	default:
		return "", nil
	}
}

func requiresRepoQuery(cli *CLI, requests []repoRequest) bool {
	if len(cli.Languages) > 0 || len(cli.Topics) > 0 || cli.Visibility != keywordAll ||
		cli.Pushed.raw != "" || cli.Updated.raw != "" ||
		cli.Archived ||
		cli.Forked ||
		cli.StarsFilter.present() {
		return true
	}
	for _, req := range requests {
		if req.Name == keywordAll {
			return true
		}
	}
	return false
}

func requestedOwners(requests []repoRequest) []string {
	owners := xslices.UniqueFold(xslices.Map(requests, func(req repoRequest) string {
		return req.Owner
	}))
	xslices.SortNatural(owners)
	return owners
}

func applyNameFilters(requests []repoRequest, cli *CLI) ([]repoRequest, error) {
	includePatterns, err := compileRegexps(cli.IncludePatterns)
	if err != nil {
		return nil, err
	}
	excludePatterns, err := compileRegexps(cli.ExcludePatterns)
	if err != nil {
		return nil, err
	}

	filtered := make([]repoRequest, 0, len(requests))
	for _, req := range requests {
		if xslices.ContainsFold(cli.Excludes, req.Name) ||
			matchesAnyRegexp(excludePatterns, req.Name) {
			continue
		}

		if len(cli.Includes) > 0 || len(includePatterns) > 0 {
			if !xslices.ContainsFold(cli.Includes, req.Name) &&
				!matchesAnyRegexp(includePatterns, req.Name) {
				continue
			}
		}

		filtered = append(filtered, req)
	}
	return filtered, nil
}

func compileRegexps(patterns []string) ([]*regexp.Regexp, error) {
	compiled := make([]*regexp.Regexp, 0, len(patterns))
	for _, pattern := range patterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, fmt.Errorf("invalid regex %q: %w", pattern, err)
		}
		compiled = append(compiled, re)
	}
	return compiled, nil
}

func matchesAnyRegexp(patterns []*regexp.Regexp, value string) bool {
	for _, pattern := range patterns {
		if pattern.MatchString(value) {
			return true
		}
	}
	return false
}

func formatTopicFilters(filters [][]string) string {
	parts := make([]string, 0, len(filters))
	for _, group := range filters {
		part := formatOR(group)
		if len(group) > 1 && len(filters) > 1 {
			part = "(" + part + ")"
		}
		parts = append(parts, part)
	}
	return formatAND(parts)
}

func fetchSpinner(owners []string, cli *CLI) *fx.Builder {
	s := clog.Spinner("Fetching")
	if len(owners) == 1 {
		s = s.Link(keyOwner, "https://github.com/"+owners[0], owners[0])
	} else {
		s = s.Str("owners", strings.Join(owners, ", "))
	}
	if f := formatTopicFilters(cli.LanguageFilters); f != "" {
		s = s.Str(pluralize("language", cli.LanguageFilters), f)
	}
	if f := formatTopicFilters(cli.TopicFilters); f != "" {
		s = s.Str(pluralize("topic", cli.TopicFilters), f)
	}
	if cli.Pushed.raw != "" {
		s = s.Str("pushed", cli.Pushed.raw)
	}
	if cli.Updated.raw != "" {
		s = s.Str("updated", cli.Updated.raw)
	}
	if f := formatRangeFilter(cli.StarsFilter); f != "" {
		s = s.Str(keyStars, f)
	}
	return s
}

// formatRangeFilter renders a rangeFilter as a concise, human-readable string.
func formatRangeFilter(r rangeFilter) string {
	switch {
	case !r.present():
		return ""
	case r.min > 0 && r.max != nil && r.min == *r.max:
		return fmt.Sprintf("%d", r.min)
	case r.min > 0 && r.max != nil:
		return fmt.Sprintf("%d..%d", r.min, *r.max)
	case r.min > 0:
		return fmt.Sprintf(">=%d", r.min)
	default:
		return fmt.Sprintf("<=%d", *r.max)
	}
}

func pluralize(singular string, filters [][]string) string {
	n := 0
	for _, group := range filters {
		n += len(group)
	}
	if n > 1 {
		return singular + "s"
	}
	return singular
}

func formatAND(values []string) string {
	return strings.Join(values, " AND ")
}

func formatOR(values []string) string {
	return strings.Join(values, " OR ")
}

func dedupeRequests(requests []repoRequest, defaultHost string) []repoRequest {
	return xslices.UniqueFunc(requests, func(req repoRequest) repoRequest {
		if req.Host == "" {
			req.Host = defaultHost
		}
		req.Host = strings.ToLower(req.Host)
		if req.Host == forge.HostGitHub {
			req.Owner = strings.ToLower(req.Owner)
			req.Name = strings.ToLower(req.Name)
		}
		// Different transports and implicit owners can identify the same repository.
		req.Source = ""
		req.ExplicitOwner = false
		return req
	})
}

func requestBranch(req repoRequest, fallback string) string {
	if req.Tag != "" {
		return req.Tag
	}
	if req.Branch != "" {
		return req.Branch
	}
	return fallback
}

func detectDestinationClashes(targets []CloneTarget) error {
	type entry struct {
		slug    string
		repoURL string
	}
	order := make([]string, 0)
	groups := make(map[string][]entry)
	for _, target := range targets {
		if _, ok := groups[target.Dest]; !ok {
			order = append(order, target.Dest)
		}
		groups[target.Dest] = append(groups[target.Dest], entry{
			slug:    target.Slug,
			repoURL: target.RepoURL,
		})
	}
	var clashes int
	for _, dest := range order {
		entries := groups[dest]
		if len(entries) < 2 { //nolint:mnd // a clash requires at least 2
			continue
		}
		links := make([]clog.Link, len(entries))
		for i, e := range entries {
			links[i] = clog.Link{URL: e.repoURL, Text: e.slug}
		}
		clog.Error().
			Links("repositories", links).
			Path("destination", dest).
			Msg("Destination clash")
		clashes++
	}
	if clashes > 0 {
		return errSilent
	}
	return nil
}

func resolveCloneSource(method string, req repoRequest, f forge.Forge) string {
	if req.Source != "" {
		return req.Source
	}
	ref := requestRef(req)
	ref.Host = f.Host
	if method == methodHTTPS {
		return ref.HTTPSURL()
	}
	return ref.SSHURL()
}
