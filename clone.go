package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/gechr/clog"
	"github.com/gechr/clog/field/elapsed"
	"github.com/gechr/clog/fx"
	"github.com/gechr/clog/fx/bar"
	"github.com/gechr/clog/fx/bar/widget"
	"github.com/gechr/clog/style"
	"github.com/gechr/clog/theme"
	"github.com/gechr/x/human"
	xos "github.com/gechr/x/os"
	xstrings "github.com/gechr/x/strings"
)

const (
	minOverallProgressRepos = 5
	shortCommitLength       = 8
)

// jjNoSignArgs skips signing the working-copy commit jj creates during
// init/import. Avoids hammering gpg-agent's secmem under parallel clones.
var jjNoSignArgs = []string{"--config", `signing.behavior="drop"`}

// dryRunColor is set by main.go once the color mode is resolved.
var dryRunColor = false

func dryRunSep() string {
	if dryRunColor {
		// \x1b[2m = faint on, \x1b[22m = faint off (does not reset color)
		return " \x1b[2m&&\x1b[22m "
	}
	return " && "
}

type cloneTask struct {
	cloner *Cloner
	result *fx.TaskResult
}

type fetchTask struct {
	fetcher *Fetcher
	result  *fx.TaskResult
}

type Fetcher struct {
	BinGit  string
	BinJJ   string
	Dest    string
	Force   bool
	Label   string
	Pull    bool
	RepoURL string
	Slug    string
	VCS     string

	Done bool
	Err  error
}

func NewFetcher(target CloneTarget, pull, force bool) *Fetcher {
	return &Fetcher{
		BinGit:  target.BinGit,
		BinJJ:   target.BinJJ,
		Dest:    target.Dest,
		Force:   force,
		Label:   target.Label,
		Pull:    pull,
		RepoURL: target.RepoURL,
		Slug:    target.Slug,
		VCS:     target.VCS,
	}
}

type Cloner struct {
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
	PRLabel      string
	PRHeadRef    string
	PullRequest  string
	RepoURL      string
	SingleBranch bool
	Slug         string
	Source       string
	Tag          string
	VCS          string

	original os.FileInfo
	Done     bool
	Err      error
}

func NewCloner(target CloneTarget) *Cloner {
	return &Cloner{
		BinGit:       target.BinGit,
		BinJJ:        target.BinJJ,
		Branch:       target.Branch,
		Commit:       target.Commit,
		CustomDest:   target.CustomDest,
		Depth:        target.Depth,
		Dest:         target.Dest,
		Filter:       target.Filter,
		Label:        target.Label,
		Recursive:    target.Recursive,
		ShallowSubs:  target.ShallowSubs,
		Sparse:       target.Sparse,
		Mirror:       target.Mirror,
		PRLabel:      target.PRLabel,
		PRHeadRef:    target.PRHeadRef,
		PullRequest:  target.PullRequest,
		RepoURL:      target.RepoURL,
		SingleBranch: target.SingleBranch,
		Slug:         target.Slug,
		Source:       target.Source,
		Tag:          target.Tag,
		VCS:          target.VCS,
	}
}

type cloneCallback struct {
	mu sync.Mutex

	lastProgress  int
	progress      cloneProgress
	sawProgress   bool
	transferStats *atomic.Pointer[transferStats] // immutable snapshots shared with the widget
	update        *clog.Update
}

func (c *cloneCallback) send() {
	if c.update == nil {
		return
	}
	c.update.Send()
}

func (c *cloneCallback) Progress(p *gitProgress) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.progress.Git = *p
	if c.transferStats != nil {
		if p.Transferring {
			c.transferStats.Store(new(p.Transfer))
		} else {
			c.transferStats.Store(nil)
		}
	}
	c.sendProgressLocked()
}

func (c *cloneCallback) LFSProgress(p *lfsProgress) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.progress.LFS.record(p)
	c.sendProgressLocked()
}

func (c *cloneCallback) watchRemote(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { c.awaitRemote(ctx) })
	return func() {
		cancel()
		wg.Wait()
		if c.transferStats != nil {
			c.transferStats.Store(nil)
		}
	}
}

// awaitRemote shows how long the remote has kept git silent. Enumerating a
// large pack can take minutes during which git reports nothing at all, leaving
// a bar that is hidden until the first counted phase and no sign of life.
func (c *cloneCallback) awaitRemote(ctx context.Context) {
	timer := time.NewTimer(remoteSilenceDelay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.sawProgress || c.update == nil {
		return
	}
	c.update.Msg("Waiting for remote").
		Elapsed("elapsed", remoteSilenceDelay, elapsed.WithGradientMax(remoteSilenceMax))
	c.send()
}

func (c *cloneCallback) sendProgressLocked() {
	c.sawProgress = true
	current, total := c.progress.DisplayState(c.lastProgress)
	c.lastProgress = current

	u := c.update.Msg(c.progress.Message()).
		SetTotal(total).
		SetProgress(current)
	if count := c.progress.EnumeratedObjects(); count > 0 {
		u.Str("total", human.FormatNumberCompact(int64(count)))
	}
	c.send()
}

func (c *cloneCallback) LocalSideband(string, *sidebandTerminator)  {}
func (c *cloneCallback) RemoteSideband(string, *sidebandTerminator) {}

const (
	remoteSilenceDelay = 5 * time.Second
	remoteSilenceMax   = 60 * time.Second
	transferStatsDelay = 10 * time.Second
)

// Resolve once before concurrent bars start, using the same theme environment
// and background detection as clog's field colours.
var cloneBarStyle = sync.OnceValue(func() bar.Config {
	config := bar.Thin
	if clog.Default().Output().ColorsDisabled() {
		return config
	}

	pair, err := theme.FromEnv()
	if err != nil || pair == nil {
		pair = theme.DefaultPair()
	}
	background := pair.Auto().Background
	config.ProgressGradient = style.PercentGradientFor(background)
	if background == theme.BackgroundLight {
		config.StyleEmpty = new(lipgloss.NewStyle().Foreground(lipgloss.Color("#c4c4c4")))
	}
	return config
})

func cloneBarOptions(verbose bool, stats *atomic.Pointer[transferStats]) []bar.Option {
	config := cloneBarStyle()
	percentWidget := widget.Percent(
		widget.WithMinimumPercent(1),
		widget.WithProgressGradient(config.ProgressGradient...),
	)
	dim := new(lipgloss.NewStyle().Faint(true))
	rightWidget := widget.Widgets(
		percentWidget,
		transferStatsWidget(stats, dim, verbose),
	)

	return []bar.Option{
		bar.WithConfig(config),
		bar.WithPendingMode(bar.PendingHide),
		bar.WithWidgetLeft(widget.None()),
		bar.WithWidgetRight(rightWidget),
		bar.WithMaxWidth(15), //nolint:mnd // bar width
		bar.WithPlacement(bar.PlaceAligned),
	}
}

func transferStatsWidget(
	stats *atomic.Pointer[transferStats],
	style *lipgloss.Style,
	verbose bool,
) bar.Widget {
	return func(s bar.State) string {
		if !verbose && s.Elapsed < transferStatsDelay {
			return ""
		}
		p := stats.Load()
		if p == nil || (p.Bytes == 0 && p.Speed == 0) {
			return ""
		}
		var parts []string
		if p.Bytes > 0 {
			parts = append(parts, human.FormatIECBytes(p.Bytes))
		}
		if p.Speed > 0 {
			parts = append(parts, human.FormatIECBytes(p.Speed)+"/s")
		}
		if len(parts) == 0 {
			return ""
		}
		text := "(" + strings.Join(parts, ", ") + ")"
		if style != nil {
			return style.Render(text)
		}
		return text
	}
}

func showOverallProgress(repoCount int) bool {
	return repoCount >= minOverallProgressRepos
}

func groupFooterLabel(cloners []*Cloner, fetchers []*Fetcher) (string, string) {
	hasClones := len(cloners) > 0
	hasFetches := len(fetchers) > 0
	switch {
	case hasClones && hasFetches:
		return "Syncing", "Synced"
	case hasFetches:
		return "Fetching", "Fetched"
	default:
		return "Cloning", "Cloned"
	}
}

func aggregateSpeed(stats []atomic.Pointer[transferStats]) float64 {
	var speed float64
	for i := range stats {
		if p := stats[i].Load(); p != nil {
			speed += p.Speed
		}
	}
	return speed
}

func groupOptions(
	parallelism int,
	transfers []atomic.Pointer[transferStats],
	height float64,
	activeLabel, doneLabel string,
) []fx.GroupOption {
	options := []fx.GroupOption{
		fx.WithParallelism(parallelism),
		fx.WithHideDone(),
		fx.WithMaxHeightPercent(height),
	}
	if showOverallProgress(len(transfers)) {
		options = append(options, fx.WithFooter(
			clog.Spinner(activeLabel),
			func(done, total int, u *clog.Update) {
				msg := activeLabel
				if done == total {
					msg = doneLabel
				} else if speed := aggregateSpeed(transfers); speed > 0 {
					msg += " (" + human.FormatIECBytes(speed) + "/s)"
				}
				u.Msg(msg).Fraction("progress", done, total).Send()
			},
		))
	}

	return options
}

func cloneLinks(cloners []*Cloner) []clog.Link {
	links := make([]clog.Link, len(cloners))
	for i, c := range cloners {
		link := clog.Link{Text: c.LinkText(), URL: c.LinkURL()}
		links[i] = link
	}
	return links
}

func addCloneRefLinks(e *clog.Event, cloners []*Cloner) *clog.Event {
	refs := make(map[string][]clog.Link)
	for _, c := range cloners {
		if key := c.RefKey(); key != "" {
			refs[key] = append(refs[key], clog.Link{Text: c.RefText(), URL: c.RefURL()})
		}
	}
	for _, key := range []string{"pr", "commit", "tag", "branch"} {
		links := refs[key]
		switch len(links) {
		case 0:
		case 1:
			e = e.Link(key, links[0].URL, links[0].Text)
		default:
			e = e.Links(refPlural(key), links)
		}
	}
	return e
}

func refPlural(key string) string {
	if key == "branch" {
		return "branches"
	}
	return key + "s"
}

func (c *Cloner) LinkKey() string {
	return "repository"
}

func (c *Cloner) LinkText() string {
	if c.Label == "" {
		return c.Slug
	}
	return c.Label
}

func (c *Cloner) LinkURL() string {
	return c.RepoURL
}

func (c *Cloner) RefKey() string {
	switch {
	case c.PRLabel != "":
		return "pr"
	case c.Commit != "":
		return "commit"
	case c.Tag != "":
		return "tag"
	case c.Branch != "":
		return "branch"
	default:
		return ""
	}
}

func (c *Cloner) RefText() string {
	switch c.RefKey() {
	case "pr":
		return c.PRLabel
	case "commit":
		return xstrings.Truncate(c.Commit, shortCommitLength, "")
	case "tag":
		return c.Tag
	case "branch":
		return c.Branch
	default:
		return ""
	}
}

func (c *Cloner) RefURL() string {
	if c.RepoURL == "" {
		return ""
	}
	base := strings.TrimRight(c.RepoURL, pathSep)
	switch c.RefKey() {
	case "pr":
		return base + "/pull/" + url.PathEscape(c.PRLabel)
	case "commit":
		return base + "/commit/" + url.PathEscape(c.Commit)
	case "tag":
		return base + "/releases/tag/" + url.PathEscape(c.Tag)
	case "branch":
		return base + "/tree/" + url.PathEscape(c.Branch)
	default:
		return ""
	}
}

func (c *Cloner) showsDestination(baseDir string) bool {
	return baseDir != "" || c.CustomDest
}

func logCloneFailed(failed []*Cloner) {
	links := cloneLinks(failed)
	if len(links) == 1 {
		e := clog.Error().Link(failed[0].LinkKey(), links[0].URL, links[0].Text)
		e = addCloneRefLinks(e, failed)
		if failed[0].Err != nil {
			e = e.Str("reason", failed[0].Err.Error())
		}
		e.Msg("Clone failed")
		return
	}
	e := clog.Error().
		Links("repositories", links).
		Int("total", len(links))
	e = addCloneRefLinks(e, failed)
	for _, c := range failed {
		if c.Err != nil {
			e = e.Str(c.Label, c.Err.Error())
		}
	}
	e.Msg("Clone failed")
}

func logCloneResult(baseDir string, all, failed []*Cloner) {
	if len(failed) > 0 {
		logCloneFailed(failed)
	}

	if len(all) > len(failed) {
		failedSet := make(map[*Cloner]struct{}, len(failed))
		for _, c := range failed {
			failedSet[c] = struct{}{}
		}
		succeeded := make([]*Cloner, 0, len(all)-len(failed))
		for _, c := range all {
			if _, ok := failedSet[c]; !ok {
				succeeded = append(succeeded, c)
			}
		}
		logCloneSucceeded(baseDir, succeeded)
	}
}

func logCloneSucceeded(baseDir string, succeeded []*Cloner) {
	links := cloneLinks(succeeded)
	if len(links) == 1 {
		e := clog.Success().Link(succeeded[0].LinkKey(), links[0].URL, links[0].Text)
		e = addCloneRefLinks(e, succeeded)
		if baseDir != "" {
			e = e.Path("directory", succeeded[0].Dest)
		}
		e.Msg("Cloned")
	} else {
		e := clog.Success().
			Links("repositories", links)
		e = addCloneRefLinks(e, succeeded)
		if baseDir != "" {
			e = e.Path("directory", baseDir)
		}
		e.Int("total", len(links)).Msg("Cloned")
	}
}

func fetchLinks(fetchers []*Fetcher) []clog.Link {
	links := make([]clog.Link, len(fetchers))
	for i, f := range fetchers {
		links[i] = clog.Link{Text: f.Label, URL: f.RepoURL}
	}
	return links
}

func logFetchFailed(failed []*Fetcher) {
	links := fetchLinks(failed)
	if len(links) == 1 {
		e := clog.Error().Link("repository", links[0].URL, links[0].Text)
		if failed[0].Err != nil {
			e = e.Str("reason", failed[0].Err.Error())
		}
		e.Msg("Fetch failed")
		return
	}
	e := clog.Error().
		Links("repositories", links).
		Int("total", len(links))
	for _, f := range failed {
		if f.Err != nil {
			e = e.Str(f.Label, f.Err.Error())
		}
	}
	e.Msg("Fetch failed")
}

func logFetchResult(all, failed []*Fetcher) {
	if len(failed) > 0 {
		logFetchFailed(failed)
	}

	if len(all) > len(failed) {
		failedSet := make(map[*Fetcher]struct{}, len(failed))
		for _, f := range failed {
			failedSet[f] = struct{}{}
		}
		succeeded := make([]*Fetcher, 0, len(all)-len(failed))
		for _, f := range all {
			if _, ok := failedSet[f]; !ok {
				succeeded = append(succeeded, f)
			}
		}
		links := fetchLinks(succeeded)
		if len(links) == 1 {
			clog.Success().Link("repository", links[0].URL, links[0].Text).Msg("Fetched")
		} else {
			clog.Success().
				Links("repositories", links).
				Int("total", len(links)).
				Msg("Fetched")
		}
	}
}

func executeClones(ctx context.Context, cli *CLI, baseDir string, targets []CloneTarget) error {
	cloners, fetchers, err := prepareCloners(targets, prepareCloneOpts{
		Notice:     !cli.Quiet,
		DryRun:     cli.DryRun,
		Force:      cli.Force,
		Fetch:      cli.Fetch || cli.Pull,
		Pull:       cli.Pull,
		RespectVCS: cli.explicitVCS,
	})
	if err != nil {
		return err
	}
	if len(cloners) == 0 && len(fetchers) == 0 {
		return nil
	}

	if cli.DryRun {
		for _, cloner := range cloners {
			clog.Dry().Msg(cloner.DryRunCommand())
		}
		for _, fetcher := range fetchers {
			clog.Dry().Msg(fetcher.DryRunCommand())
		}
		return nil
	}

	activeLabel, doneLabel := groupFooterLabel(cloners, fetchers)
	clog.SetProgramStatus(clog.ProgramStatus{
		State:   clog.ProgramStateWorking,
		App:     "clone",
		Message: activeLabel + " repositories",
	})
	cli.doneStatus = doneLabel + " repositories"

	var execErr error
	if cli.Quiet {
		execErr = executeQuiet(ctx, baseDir, cloners, fetchers, cli.Parallelism)
	} else {
		execErr = executeWithProgress(
			ctx,
			baseDir,
			cloners,
			fetchers,
			cli.Parallelism,
			cli.Height,
			cli.Verbose,
		)
	}

	return execErr
}

type prepareCloneOpts struct {
	Notice     bool
	DryRun     bool
	Force      bool
	Fetch      bool
	Pull       bool
	RespectVCS bool
}

func prepareCloners(
	targets []CloneTarget,
	opts prepareCloneOpts,
) ([]*Cloner, []*Fetcher, error) {
	cloners := make([]*Cloner, 0, len(targets))
	var fetchers []*Fetcher
	var skipped []CloneTarget
	if opts.Force && !opts.Fetch {
		if err := checkReplacementPaths(targets); err != nil {
			return nil, nil, err
		}
	}
	for _, target := range targets {
		if !opts.DryRun {
			if err := ensureCloneParent(target.Dest); err != nil {
				return nil, nil, err
			}
		}
		exists, err := xos.Exists(target.Dest)
		if err != nil {
			return nil, nil, err
		}
		if exists && opts.Fetch {
			if !opts.RespectVCS {
				target.VCS = detectVCS(target.Dest, target.VCS)
			}
			if target.VCS == vcsJJ && target.BinJJ == "" {
				return nil, nil, fmt.Errorf(
					"'jj' must be installed to update jj-colocated clone %s (run 'brew install jj', or pass --git to drive it with git)",
					target.Dest,
				)
			}
			fetchers = append(fetchers, NewFetcher(target, opts.Pull, opts.Pull && opts.Force))
			continue
		}
		if exists && !opts.Force {
			skipped = append(skipped, target)
			continue
		}
		cloner := NewCloner(target)
		if exists {
			cloner.original, err = os.Lstat(target.Dest)
			if err != nil {
				return nil, nil, err
			}
			if !cloner.original.IsDir() || !isReplaceable(target.Dest) {
				return nil, nil, fmt.Errorf(
					"refusing to overwrite %s: not a clone (remove it yourself if you meant to replace it)",
					target.Dest,
				)
			}
		}
		cloners = append(cloners, cloner)
	}
	if opts.Notice && len(skipped) > 0 {
		links := make([]clog.Link, len(skipped))
		clones := make([]*Cloner, len(skipped))
		for i, t := range skipped {
			links[i] = clog.Link{Text: t.Label, URL: t.RepoURL}
			clones[i] = NewCloner(t)
		}
		if len(links) == 1 {
			e := clog.Notice().Link("repository", links[0].URL, links[0].Text)
			addCloneRefLinks(e, clones).Msg("Skipping")
		} else {
			e := clog.Notice().Links("repositories", links)
			addCloneRefLinks(e, clones).Msg("Skipping")
		}
	}
	return cloners, fetchers, nil
}

func executeQuiet(
	ctx context.Context,
	baseDir string,
	cloners []*Cloner,
	fetchers []*Fetcher,
	parallelism int,
) error {
	if parallelism < 1 {
		parallelism = 1
	}

	sem := make(chan struct{}, parallelism)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failedClones []*Cloner
	var failedFetches []*Fetcher
	var errs []error

	for _, cloner := range cloners {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()

			if err := cloner.Run(ctx, nil, nil); err != nil {
				cloner.Err = err
				mu.Lock()
				failedClones = append(failedClones, cloner)
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}

	for _, fetcher := range fetchers {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()

			if err := fetcher.Run(ctx, nil, nil); err != nil {
				fetcher.Err = err
				mu.Lock()
				failedFetches = append(failedFetches, fetcher)
				errs = append(errs, err)
				mu.Unlock()
			}
		})
	}

	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	logCloneResult(baseDir, cloners, failedClones)
	logFetchResult(fetchers, failedFetches)
	if len(errs) > 0 {
		return errors.Join(append(errs, errSilent)...)
	}
	return nil
}

func executeWithProgress(
	ctx context.Context,
	baseDir string,
	cloners []*Cloner,
	fetchers []*Fetcher,
	parallelism int,
	height float64,
	verbose bool,
) error {
	transfers := make([]atomic.Pointer[transferStats], len(cloners)+len(fetchers))
	activeLabel, doneLabel := groupFooterLabel(cloners, fetchers)
	group := clog.Group(
		ctx,
		groupOptions(parallelism, transfers, height, activeLabel, doneLabel)...)

	cloneTasks := make([]cloneTask, 0, len(cloners))
	for i, cloner := range cloners {
		stats := &transfers[i]
		b := clog.Bar(
			"Cloning",
			1,
			cloneBarOptions(verbose, stats)...).
			Symbol("·").
			Spinner().
			Link(cloner.LinkKey(), cloner.LinkURL(), cloner.LinkText())
		if key := cloner.RefKey(); key != "" {
			b = b.Link(key, cloner.RefURL(), cloner.RefText())
		}
		if cloner.showsDestination(baseDir) {
			b = b.Path("destination", cloner.Dest)
		}
		result := group.Add(b).Progress(func(ctx context.Context, update *clog.Update) error {
			return cloner.Run(ctx, update, stats)
		})
		cloneTasks = append(cloneTasks, cloneTask{
			cloner: cloner,
			result: result,
		})
	}

	fTasks := make([]fetchTask, 0, len(fetchers))
	for i, fetcher := range fetchers {
		stats := &transfers[len(cloners)+i]
		b := clog.Bar(
			"Fetching",
			1,
			cloneBarOptions(verbose, stats)...).
			Symbol("·").
			Spinner().
			Link("repository", fetcher.RepoURL, fetcher.Label)
		result := group.Add(b).Progress(func(ctx context.Context, update *clog.Update) error {
			return fetcher.Run(ctx, update, stats)
		})
		fTasks = append(fTasks, fetchTask{
			fetcher: fetcher,
			result:  result,
		})
	}

	waitErr := group.Wait().Silent()

	if ctx.Err() != nil {
		return ctx.Err()
	}

	var failedClones []*Cloner
	var failedFetches []*Fetcher
	var errs []error
	for _, task := range cloneTasks {
		if err := task.result.Silent(); err != nil {
			task.cloner.Err = err
			failedClones = append(failedClones, task.cloner)
			errs = append(errs, err)
		}
	}
	for _, task := range fTasks {
		if err := task.result.Silent(); err != nil {
			task.fetcher.Err = err
			failedFetches = append(failedFetches, task.fetcher)
			errs = append(errs, err)
		}
	}
	if waitErr != nil && len(errs) == 0 {
		errs = append(errs, waitErr)
	}

	logCloneResult(baseDir, cloners, failedClones)
	logFetchResult(fetchers, failedFetches)
	if len(errs) > 0 {
		return errors.Join(append(errs, errSilent)...)
	}
	return nil
}

func (c *Cloner) Run(
	ctx context.Context,
	update *clog.Update,
	stats *atomic.Pointer[transferStats],
) error {
	if update != nil {
		update.SetTotal(1).SetProgress(0).Send()
	}

	if err := c.stageClone(ctx, update, stats); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if update != nil {
			update.Msg("Clone failed").
				SetSymbol("✘").
				SetLevel(clog.LevelError).
				Str("reason", err.Error()).
				Send()
		}
		return err
	}

	c.Done = true
	if update != nil {
		update.SetTotal(1).SetProgress(1).Send()
		update.Msg("Cloned").
			SetSymbol("✔︎").
			SetLevel(clog.LevelSuccess).
			SetTotal(1).
			SetProgress(1).
			Send()
	}
	return nil
}

func (c *Cloner) clone(
	ctx context.Context,
	update *clog.Update,
	stats *atomic.Pointer[transferStats],
) error {
	if c.VCS == vcsJJ {
		if err := c.runJJClone(ctx, update, stats); err != nil {
			return err
		}
	} else if err := c.runGitClone(ctx, update, stats); err != nil {
		return err
	}

	if c.PullRequest != "" && c.PRHeadRef != "" {
		if update != nil {
			update.Msg("Checking out PR").Send()
		}
		return c.checkoutPR(ctx)
	}
	if c.Commit != "" {
		if update != nil {
			update.Msg("Checking out commit").Send()
		}
		return c.checkoutCommit(ctx)
	}
	return nil
}

func (c *Cloner) refFetchArgs(ref string) []string {
	args := []string{"fetch", "origin", ref, "--no-tags"}
	if c.Depth > 0 {
		args = append(args, "--depth="+strconv.Itoa(c.Depth))
	}
	return args
}

func (c *Cloner) checkoutPR(ctx context.Context) error {
	prRef := fmt.Sprintf("refs/pull/%s/head:%s", c.PullRequest, c.PRHeadRef)

	if err := runCommandInDir(
		ctx,
		c.Dest,
		c.BinGit,
		append(c.refFetchArgs(prRef), "--quiet"),
	); err != nil {
		return fmt.Errorf("fetching PR #%s: %w", c.PullRequest, err)
	}

	if c.VCS == vcsJJ {
		importArgs := append([]string{}, jjNoSignArgs...)
		importArgs = append(importArgs, "git", "import")
		if err := runCommandInDir(ctx, c.Dest, c.BinJJ, importArgs); err != nil {
			return fmt.Errorf("importing git refs: %w", err)
		}
		newArgs := append([]string{}, jjNoSignArgs...)
		newArgs = append(newArgs, "new", c.PRHeadRef, "--quiet")
		return runCommandInDir(ctx, c.Dest, c.BinJJ, newArgs)
	}

	return runCommandInDir(ctx, c.Dest, c.BinGit, []string{"checkout", c.PRHeadRef, "--quiet"})
}

func (c *Cloner) checkoutCommit(ctx context.Context) error {
	if err := runCommandInDir(
		ctx,
		c.Dest,
		c.BinGit,
		append(c.refFetchArgs(c.Commit), "--quiet"),
	); err != nil {
		return fmt.Errorf("fetching commit %s: %w", c.Commit, err)
	}

	if c.VCS == vcsJJ {
		importArgs := append([]string{}, jjNoSignArgs...)
		importArgs = append(importArgs, "git", "import")
		if err := runCommandInDir(ctx, c.Dest, c.BinJJ, importArgs); err != nil {
			return fmt.Errorf("importing git refs: %w", err)
		}
		newArgs := append([]string{}, jjNoSignArgs...)
		newArgs = append(newArgs, "new", c.Commit, "--quiet")
		return runCommandInDir(ctx, c.Dest, c.BinJJ, newArgs)
	}

	return runCommandInDir(ctx, c.Dest, c.BinGit, []string{
		"checkout", c.Commit, "--quiet",
	})
}

func (c *Cloner) runJJClone(
	ctx context.Context,
	update *clog.Update,
	stats *atomic.Pointer[transferStats],
) error {
	if err := c.runGitClone(ctx, update, stats); err != nil {
		return err
	}
	if update != nil {
		update.Msg("Initializing jj").Send()
	}
	return runCommandInDir(ctx, c.Dest, c.BinJJ, c.jjInitArgs())
}

func (c *Cloner) runGitClone(
	ctx context.Context,
	update *clog.Update,
	stats *atomic.Pointer[transferStats],
) error {
	args := c.gitCloneArgs(update != nil)
	if update == nil {
		return runCommandInDir(ctx, "", c.BinGit, args)
	}

	//nolint:gosec // resolved via LookPath
	cmd := exec.CommandContext(ctx, c.BinGit, args...)
	cmd.Stdout = io.Discard

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	progressFile, err := os.CreateTemp("", "clone-lfs-progress-*")
	if err != nil {
		return err
	}
	progressPath := progressFile.Name()
	if closeErr := progressFile.Close(); closeErr != nil {
		_ = os.Remove(progressPath)
		return closeErr
	}
	defer os.Remove(progressPath)

	cmd.Env = append(os.Environ(), "GIT_LFS_PROGRESS="+progressPath)

	if err := cmd.Start(); err != nil {
		return err
	}

	cb := &cloneCallback{update: update, transferStats: stats}
	cb.progress.noCheckout = c.Mirror
	defer cb.watchRemote(ctx)()

	lfsCtx, cancelLFS := context.WithCancel(ctx)
	defer cancelLFS()

	lfsErrCh := make(chan error, 1)
	go func() {
		lfsErrCh <- relayLFSProgress(lfsCtx, progressPath, cb.LFSProgress)
	}()

	stderrText, parseErr := relayGitProgress(stderr, cb)
	waitErr := cmd.Wait()
	cancelLFS()

	lfsErr := <-lfsErrCh
	switch {
	case parseErr != nil:
		return parseErr
	case lfsErr != nil:
		return lfsErr
	}
	if waitErr != nil {
		return formatCloneError(waitErr, stderrText)
	}
	return nil
}

func (c *Cloner) gitCloneArgs(includeProgress bool) []string {
	args := []string{"clone"}
	if includeProgress {
		args = append(args, "--progress")
	}
	if c.SingleBranch {
		args = append(args, "--single-branch")
	}
	if c.Depth > 0 {
		args = append(args, "--depth="+strconv.Itoa(c.Depth))
	}
	if c.Filter != "" {
		args = append(args, "--filter="+c.Filter)
	}
	if c.Recursive {
		args = append(args, "--recurse-submodules")
		if c.ShallowSubs {
			args = append(args, "--shallow-submodules")
		}
	}
	if c.Sparse {
		args = append(args, "--sparse")
	}
	if c.Branch != "" {
		args = append(args, "--branch", c.Branch)
	}
	if c.Mirror {
		args = append(args, "--mirror")
	}
	args = append(args, c.Source, c.Dest)
	return args
}

func (c *Cloner) jjInitArgs() []string {
	args := append([]string{}, jjNoSignArgs...)
	return append(args, "git", "init", "--color=never", "--colocate", ".")
}

func (c *Cloner) DryRunCommand() string {
	lines := []string{formatCommand(c.BinGit, c.gitCloneArgs(false), true)}

	if c.VCS == vcsJJ {
		jjArgs := c.jjInitArgs()
		jjArgs[len(jjArgs)-1] = c.Dest
		lines = append(lines, formatCommand(c.BinJJ, jjArgs, true))
	}

	if c.PullRequest != "" && c.PRHeadRef != "" {
		prRef := fmt.Sprintf("refs/pull/%s/head:%s", c.PullRequest, c.PRHeadRef)
		lines = append(
			lines,
			formatCommand(c.BinGit, append([]string{"-C", c.Dest}, c.refFetchArgs(prRef)...), true),
		)
		if c.VCS == vcsJJ {
			importArgs := append([]string{}, jjNoSignArgs...)
			importArgs = append(importArgs, "-R", c.Dest, "git", "import")
			lines = append(lines, formatCommand(c.BinJJ, importArgs, true))
			newArgs := append([]string{}, jjNoSignArgs...)
			newArgs = append(newArgs, "-R", c.Dest, "new", c.PRHeadRef)
			lines = append(lines, formatCommand(c.BinJJ, newArgs, true))
		} else {
			lines = append(
				lines,
				formatCommand(c.BinGit, []string{"-C", c.Dest, "checkout", c.PRHeadRef}, true),
			)
		}
	}

	if c.Commit != "" {
		lines = append(
			lines,
			formatCommand(
				c.BinGit,
				append([]string{"-C", c.Dest}, c.refFetchArgs(c.Commit)...),
				true,
			),
		)
		if c.VCS == vcsJJ {
			importArgs := append([]string{}, jjNoSignArgs...)
			importArgs = append(importArgs, "-R", c.Dest, "git", "import")
			lines = append(lines, formatCommand(c.BinJJ, importArgs, true))
			newArgs := append([]string{}, jjNoSignArgs...)
			newArgs = append(newArgs, "-R", c.Dest, "new", c.Commit)
			lines = append(lines, formatCommand(c.BinJJ, newArgs, true))
		} else {
			lines = append(lines, formatCommand(c.BinGit, []string{
				"-C", c.Dest, "checkout", c.Commit,
			}, true))
		}
	}

	return strings.Join(lines, dryRunSep())
}

func (f *Fetcher) Run(
	ctx context.Context,
	update *clog.Update,
	stats *atomic.Pointer[transferStats],
) error {
	if update != nil {
		update.SetTotal(1).SetProgress(0).Send()
	}

	var err error
	switch f.VCS {
	case vcsJJ:
		err = f.runJJFetch(ctx, update, stats)
	default:
		err = f.runGitFetch(ctx, update, stats)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if update != nil {
			update.Msg("Fetch failed").
				SetSymbol("✘").
				SetLevel(clog.LevelError).
				Str("reason", err.Error()).
				Send()
		}
		return err
	}

	f.Done = true
	if update != nil {
		update.SetTotal(1).SetProgress(1).Send()
		update.Msg("Fetched").
			SetSymbol("✔︎").
			SetLevel(clog.LevelSuccess).
			SetTotal(1).
			SetProgress(1).
			Send()
	}
	return nil
}

func (f *Fetcher) runGitFetch(
	ctx context.Context,
	update *clog.Update,
	stats *atomic.Pointer[transferStats],
) error {
	args := f.gitFetchArgs(update != nil)
	if update == nil {
		return runCommandInDir(ctx, "", f.BinGit, args)
	}

	//nolint:gosec // resolved via LookPath
	cmd := exec.CommandContext(ctx, f.BinGit, args...)
	cmd.Stdout = io.Discard

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	if err := cmd.Start(); err != nil {
		return err
	}

	cb := &cloneCallback{update: update, transferStats: stats}
	cb.progress.noCheckout = !f.Pull || f.VCS == vcsJJ
	defer cb.watchRemote(ctx)()

	stderrText, parseErr := relayGitProgress(stderr, cb)
	waitErr := cmd.Wait()
	if parseErr != nil {
		return parseErr
	}
	if waitErr != nil {
		return formatCloneError(waitErr, stderrText)
	}
	return nil
}

func (f *Fetcher) runJJFetch(
	ctx context.Context,
	update *clog.Update,
	stats *atomic.Pointer[transferStats],
) error {
	if err := f.runGitFetch(ctx, update, stats); err != nil {
		return err
	}
	if update != nil {
		update.Msg("Importing Git refs").Send()
	}
	return runCommandInDir(ctx, "", f.BinJJ, f.jjImportArgs())
}

func (f *Fetcher) gitFetchArgs(includeProgress bool) []string {
	args := []string{"-C", f.Dest, "fetch"}
	if f.Pull && f.VCS != vcsJJ {
		args = []string{"-C", f.Dest, "pull", "--rebase"}
		if f.Force {
			args = append(args, "--force")
		}
	}
	if includeProgress {
		args = append(args, "--progress")
	}
	return args
}

func (f *Fetcher) jjImportArgs() []string {
	args := append([]string{}, jjNoSignArgs...)
	return append(args, "-R", f.Dest, "git", "import", "--quiet")
}

func (f *Fetcher) DryRunCommand() string {
	lines := []string{formatCommand(f.BinGit, f.gitFetchArgs(false), true)}
	if f.VCS == vcsJJ {
		lines = append(lines, formatCommand(f.BinJJ, f.jjImportArgs(), true))
	}
	return strings.Join(lines, dryRunSep())
}

func ensureCloneParent(dest string) error {
	parent := filepath.Dir(dest)
	if parent == "." || parent == "" {
		return nil
	}
	return os.MkdirAll(parent, 0o755)
}

// isReplaceable reports whether --force may recursively remove dest. Only a
// checkout - a working copy, a bare/mirror repository - or an empty directory
// qualifies. --force is documented as overwriting existing *clones*, but dest
// is user-supplied through the =<dir> grammar, so without this guard a typo
// like `clone owner/repo=~/Documents --force` would delete an unrelated tree.
// Anything else is refused and left for the user to remove deliberately.
func isReplaceable(dest string) bool {
	for _, path := range []string{".git", filepath.Join(".jj", "repo")} {
		if info, err := os.Lstat(filepath.Join(dest, path)); err == nil && !info.IsDir() {
			return false
		}
	}
	gitDir := filepath.Join(dest, ".git")
	if detectVCS(dest, "") == "" {
		if !isBareRepo(dest) {
			return isEmptyDir(dest)
		}
		gitDir = dest
	}
	entries, err := os.ReadDir(filepath.Join(gitDir, "worktrees"))
	return os.IsNotExist(err) || (err == nil && len(entries) == 0)
}

// isBareRepo reports whether dir is a bare repository. Mirror clones carry no
// .git marker for detectVCS to find - dir *is* the git directory - so they are
// identified by the layout git puts there instead.
func isBareRepo(dir string) bool {
	for _, name := range []string{"HEAD", "objects", "refs"} {
		if ok, _ := xos.Exists(filepath.Join(dir, name)); !ok {
			return false
		}
	}
	return true
}

// isEmptyDir reports whether path is a directory holding no entries. A file or
// an unreadable path is not empty for this purpose: the caller refuses those
// rather than deleting them.
func isEmptyDir(path string) bool {
	entries, err := os.ReadDir(path)
	return err == nil && len(entries) == 0
}

func formatCloneError(err error, stderrText string) error {
	if msg := knownError(stderrText); msg != "" {
		return errors.New(msg)
	}
	details := xstrings.CompactLines(stderrText, " | ")
	if details != "" {
		return errors.New(details)
	}
	return err
}

func knownError(text string) string {
	lower := strings.ToLower(text)
	switch {
	case xstrings.ContainsAny(
		lower,
		"repository not found",
		"could not read from remote repository",
	):
		return "repository not found or insufficient permissions"
	case strings.Contains(lower, "could not resolve host"):
		return "could not resolve host"
	case strings.Contains(lower, "connection refused"):
		return "connection refused"
	case strings.Contains(lower, "permission denied"):
		return "permission denied"
	default:
		return ""
	}
}
