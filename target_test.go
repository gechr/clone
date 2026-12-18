package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gechr/forge"
	xslices "github.com/gechr/x/slices"
	"github.com/stretchr/testify/require"
)

const testDefaultOwner = "octo"

type fakeRepoLister struct {
	repos  map[string][]repoInfo
	prs    map[string]prInfo
	viewer map[viewerSource][]repoInfo
}

func (f fakeRepoLister) ListViewerRepos(
	_ context.Context,
	source viewerSource,
	opts repoListOptions,
) ([]repoInfo, error) {
	var filtered []repoInfo
	for _, repo := range f.viewer[source] {
		if len(opts.Languages) > 0 && !matchesAnyFold(opts.Languages, repo.Language) {
			continue
		}
		if opts.Stars.present() && !opts.Stars.matches(repo.Stars) {
			continue
		}
		filtered = append(filtered, repo)
	}
	return filtered, nil
}

func (f fakeRepoLister) ListOwnerRepos(
	_ context.Context,
	owner string,
	opts repoListOptions,
) ([]repoInfo, error) {
	var filtered []repoInfo
	for _, repo := range f.repos[owner] {
		if opts.Visibility != "" && opts.Visibility != "all" && repo.Visibility != opts.Visibility {
			continue
		}
		if len(opts.Languages) > 0 && !matchesAnyFold(opts.Languages, repo.Language) {
			continue
		}
		if len(opts.TopicFilters) > 0 && !matchesTopicFilters(opts.TopicFilters, repo.Topics...) {
			continue
		}
		if opts.Stars.present() && !opts.Stars.matches(repo.Stars) {
			continue
		}
		filtered = append(filtered, repo)
	}
	return filtered, nil
}

func (f fakeRepoLister) ResolvePR(
	_ context.Context,
	owner, repo string,
	number int,
) (prInfo, error) {
	key := fmt.Sprintf("%s/%s#%d", owner, repo, number)
	if info, ok := f.prs[key]; ok {
		return info, nil
	}
	return prInfo{}, fmt.Errorf("PR not found: %s", key)
}

func TestParseRepoRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  repoRequest
	}{
		{
			input: "repo",
			want:  repoRequest{Owner: testDefaultOwner, Name: "repo"},
		},
		{
			input: "owner/repo",
			want:  repoRequest{ExplicitOwner: true, Owner: "owner", Name: "repo"},
		},
		{
			input: "owner/repo=worktree",
			want: repoRequest{
				ExplicitOwner: true,
				Owner:         "owner",
				Name:          "repo",
				Dir:           "worktree",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			t.Parallel()

			got, err := parseRepoRequest(test.input, testDefaultOwner)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

func TestParseRepoRequestPRShorthand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		input string
		want  repoRequest
	}{
		{
			input: "repo#42",
			want:  repoRequest{Owner: testDefaultOwner, Name: "repo", PullRequest: "42"},
		},
		{
			input: "owner/repo#21",
			want: repoRequest{
				ExplicitOwner: true,
				Owner:         "owner",
				Name:          "repo",
				PullRequest:   "21",
			},
		},
		{
			input: "owner/repo#21=worktree",
			want: repoRequest{
				ExplicitOwner: true,
				Owner:         "owner",
				Name:          "repo",
				PullRequest:   "21",
				Dir:           "worktree",
			},
		},
		{
			input: "https://github.com/owner/repo/pull/21",
			want: repoRequest{
				ExplicitOwner: true,
				Host:          "github.com",
				Owner:         "owner",
				Name:          "repo",
				PullRequest:   "21",
				Source:        "https://github.com/owner/repo.git",
			},
		},
		{
			input: "github.com/owner/repo#21",
			want: repoRequest{
				ExplicitOwner: true,
				Host:          "github.com",
				Owner:         "owner",
				Name:          "repo",
				PullRequest:   "21",
				Source:        "https://github.com/owner/repo.git",
			},
		},
		{
			input: "git@github.com:owner/repo.git",
			want: repoRequest{
				ExplicitOwner: true,
				Host:          "github.com",
				Owner:         "owner",
				Name:          "repo",
				Source:        "git@github.com:owner/repo.git",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			t.Parallel()

			got, err := parseRepoRequest(test.input, testDefaultOwner)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

func TestResolveDestName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		dir    string
		mirror bool
		want   string
	}{
		{name: "no dir", dir: "", mirror: false, want: "repo"},
		{name: "no dir, mirror", dir: "", mirror: true, want: "repo.git"},
		{name: "explicit dest, used as-is", dir: "worktree", mirror: false, want: "worktree"},
		{name: "trailing slash, clone into dir", dir: "tmp/", mirror: false, want: "tmp/repo"},
		{name: "trailing slash, mirror", dir: "tmp/", mirror: true, want: "tmp/repo.git"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := resolveDestName(test.dir, "repo", test.mirror)
			require.Equal(t, test.want, got)
		})
	}
}

func TestResolveDestinationOwnerDir(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cli     CLI
		baseDir string
		req     repoRequest
		want    string
	}{
		{
			name: "pull request",
			cli:  CLI{OwnerDir: true},
			req:  repoRequest{Owner: "sample", Name: "tool", PullRequest: "7"},
			want: "sample/tool#7",
		},
		{
			name: "explicit pull request path",
			cli:  CLI{OwnerDir: true},
			req:  repoRequest{Owner: "sample", Name: "tool", PullRequest: "7", Dir: "review"},
			want: "review",
		},
		{
			name: "owner and repository",
			cli:  CLI{OwnerDir: true},
			req:  repoRequest{Owner: "gechr", Name: "clone"},
			want: "gechr/clone",
		},
		{
			name:    "inside base directory",
			cli:     CLI{OwnerDir: true},
			baseDir: "projects",
			req:     repoRequest{Owner: "gechr", Name: "clone"},
			want:    "projects/gechr/clone",
		},
		{
			name: "mirror",
			cli:  CLI{OwnerDir: true, Mirror: true},
			req:  repoRequest{Owner: "gechr", Name: "clone"},
			want: "gechr/clone.git",
		},
		{
			name: "explicit destination overrides owner directory",
			cli:  CLI{OwnerDir: true},
			req:  repoRequest{Owner: "gechr", Name: "clone", Dir: "local"},
			want: "local",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got := resolveDestination(&test.cli, test.baseDir, test.req)
			require.Equal(t, test.want, got)
		})
	}
}

func TestParseRepoRequestRejectsOverlongRepoName(t *testing.T) {
	t.Parallel()

	name := strings.Repeat("a", maxRepoNameBytes+1)

	_, err := parseRepoRequest("owner/"+name, testDefaultOwner)
	require.EqualError(t, err, fmt.Sprintf("invalid repository %q", "owner/"+name))
}

func TestResolveCloneTargetsPR(t *testing.T) {
	t.Parallel()

	const ref = "feature/branch"
	for _, test := range []struct {
		name     string
		state    string
		fork     bool
		multiple bool
		direct   bool
	}{
		{name: "open", state: "OPEN", direct: true},
		{name: "fork", state: "OPEN", fork: true},
		{name: "closed", state: "CLOSED"},
		{name: "merged", state: "MERGED"},
		{name: "multiple", state: "OPEN", multiple: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cli := &CLI{
				Repos:      []string{"owner/repo#21"},
				Method:     methodSSH,
				VCS:        vcsGit,
				Visibility: keywordAll,
				binGit:     "git",
			}
			if test.multiple {
				cli.Repos = append(cli.Repos, "owner/repo#22")
			}
			info := prInfo{HeadRefName: ref, IsCrossRepository: test.fork, State: test.state}
			targets, _, err := resolveCloneTargets(t.Context(), cli, fakeRepoLister{
				prs: map[string]prInfo{"owner/repo#21": info, "owner/repo#22": info},
			})
			require.NoError(t, err)
			require.Len(t, targets, len(cli.Repos))
			cloner := NewCloner(targets[0])
			require.Equal(t, "21", cloner.PullRequest)
			require.Equal(t, "repo#21", cloner.Dest)
			require.Equal(t, "pr", cloner.RefKey())
			require.Equal(t, "21", cloner.RefText())
			if test.direct {
				require.Equal(t, ref, cloner.Branch)
				require.Empty(t, cloner.PRHeadRef)
				require.Equal(
					t,
					"git clone --branch feature/branch git@github.com:owner/repo.git 'repo#21'",
					cloner.DryRunCommand(),
				)
			} else {
				require.Empty(t, cloner.Branch)
				require.Equal(t, ref, cloner.PRHeadRef)
			}
		})
	}
}

func TestResolveCloneTargetsPRBranchConflict(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:      testDefaultOwner,
		Repos:      []string{"owner/repo#21"},
		Branch:     "main",
		Method:     methodSSH,
		VCS:        vcsGit,
		Visibility: "all",
	}

	_, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.Error(t, err)
}

func TestResolveCloneTargetsReleaseTag(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Repos:      []string{"https://github.com/owner/repo/releases/tag/v1.2.3"},
		Method:     methodSSH,
		VCS:        vcsGit,
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "v1.2.3", targets[0].Branch)
	require.Equal(t, "v1.2.3", targets[0].Tag)
	require.Equal(t, "https://github.com/owner/repo.git", targets[0].Source)
}

func TestResolveCloneTargetsReleaseTagBranchConflict(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Repos:      []string{"https://github.com/owner/repo/releases/tag/v1.2.3"},
		Branch:     "main",
		Method:     methodSSH,
		VCS:        vcsGit,
		Visibility: "all",
	}

	_, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.EqualError(t, err, "--branch cannot be combined with a ref URL")
}

func TestResolveCloneTargetsCommit(t *testing.T) {
	t.Parallel()

	const commit = "83c74cc3e85aeaa4b63de7dc529909791de67206"
	cli := &CLI{
		Repos:      []string{"https://github.com/owner/repo/commit/" + commit},
		Method:     methodSSH,
		VCS:        vcsGit,
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Empty(t, targets[0].Branch)
	require.Equal(t, commit, targets[0].Commit)
	require.Equal(t, "https://github.com/owner/repo.git", targets[0].Source)
}

func TestResolveCloneTargetsCommitConflicts(t *testing.T) {
	t.Parallel()

	const repo = "https://github.com/owner/repo/commit/83c74cc3e85aeaa4b63de7dc529909791de67206"
	tests := []struct {
		name string
		cli  *CLI
		want string
	}{
		{
			name: "branch",
			cli: &CLI{
				Repos: []string{
					repo,
				},
				Branch:     "main",
				Method:     methodSSH,
				VCS:        vcsGit,
				Visibility: "all",
			},
			want: "--branch cannot be combined with a ref URL",
		},
		{
			name: "mirror",
			cli: &CLI{
				Repos: []string{
					repo,
				},
				Mirror:     true,
				Method:     methodSSH,
				VCS:        vcsGit,
				Visibility: "all",
			},
			want: "--mirror is not supported with commit URLs",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			_, _, err := resolveCloneTargets(context.Background(), test.cli, fakeRepoLister{})
			require.EqualError(t, err, test.want)
		})
	}
}

func TestResolveCloneTargetsRejectsNonPositivePRNumbers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		repo string
		pr   string
	}{
		{name: "zero", repo: "owner/repo#0", pr: "0"},
		{name: "negative", repo: "owner/repo#-1", pr: "-1"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cli := &CLI{
				Owner:      testDefaultOwner,
				Repos:      []string{test.repo},
				Method:     methodSSH,
				VCS:        vcsGit,
				Visibility: "all",
			}

			_, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
			require.EqualError(t, err, fmt.Sprintf("invalid PR number %q for owner/repo", test.pr))
		})
	}
}

func TestResolveCloneTargetsAllAndFilters(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:  testDefaultOwner,
		Repos:  []string{"all"},
		Method: methodSSH,
		VCS:    vcsGit,
		Topics: []string{"go"},
		TopicFilters: [][]string{
			{"go"},
		},
		Visibility: "all",
	}

	targets, baseDir, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{
		repos: map[string][]repoInfo{
			testDefaultOwner: {
				{Owner: testDefaultOwner, Name: "alpha", Topics: []string{"go"}},
				{Owner: testDefaultOwner, Name: "beta", Topics: []string{"rust"}},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, baseDir)
	require.Len(t, targets, 1)
	require.Equal(t, testDefaultOwner+"/alpha", targets[0].Slug)
	require.Equal(t, "git@github.com:"+testDefaultOwner+"/alpha.git", targets[0].Source)
}

func TestResolveCloneTargetsImplicitAllForTopicFilters(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:  testDefaultOwner,
		Method: methodSSH,
		VCS:    vcsGit,
		Topics: []string{"go"},
		TopicFilters: [][]string{
			{"go"},
		},
		Visibility: "all",
	}

	targets, baseDir, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{
		repos: map[string][]repoInfo{
			testDefaultOwner: {
				{Owner: testDefaultOwner, Name: "alpha", Topics: []string{"go"}},
				{Owner: testDefaultOwner, Name: "beta", Topics: []string{"rust"}},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, baseDir)
	require.Len(t, targets, 1)
	require.Equal(t, testDefaultOwner+"/alpha", targets[0].Slug)
}

func TestResolveCloneTargetsImplicitAllForLanguageFilters(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:      testDefaultOwner,
		Method:     methodSSH,
		VCS:        vcsGit,
		Languages:  []string{"Go"},
		Visibility: "all",
	}

	targets, baseDir, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{
		repos: map[string][]repoInfo{
			testDefaultOwner: {
				{Owner: testDefaultOwner, Name: "alpha", Language: "Go"},
				{Owner: testDefaultOwner, Name: "beta", Language: "Rust"},
			},
		},
	})
	require.NoError(t, err)
	require.Empty(t, baseDir)
	require.Len(t, targets, 1)
	require.Equal(t, testDefaultOwner+"/alpha", targets[0].Slug)
}

func TestResolveCloneTargetsLanguageFiltersOR(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:      testDefaultOwner,
		Repos:      []string{"all"},
		Method:     methodSSH,
		VCS:        vcsGit,
		Languages:  []string{"Go", "CLI"},
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{
		repos: map[string][]repoInfo{
			testDefaultOwner: {
				{Owner: testDefaultOwner, Name: "alpha", Language: "Go"},
				{Owner: testDefaultOwner, Name: "beta", Language: "CLI"},
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, targets, 2)
}

func TestResolveCloneTargetsDetectsDestinationClash(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:  testDefaultOwner,
		Repos:  []string{"foo/repo", "bar/repo"},
		VCS:    vcsGit,
		Method: methodSSH,
	}

	_, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.Error(t, err)
}

func TestResolveCloneTargetsOwnerDirAvoidsDestinationClash(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:      testDefaultOwner,
		Repos:      []string{"foo/repo", "bar/repo"},
		VCS:        vcsGit,
		Method:     methodSSH,
		OwnerDir:   true,
		Visibility: keywordAll,
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 2)
	require.Equal(t, "foo/repo", targets[0].Dest)
	require.Equal(t, "bar/repo", targets[1].Dest)
}

func TestResolveCloneTargetsTopicFiltersAND(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:  testDefaultOwner,
		Repos:  []string{"all"},
		Method: methodSSH,
		VCS:    vcsGit,
		Topics: []string{"go", "cli"},
		TopicFilters: [][]string{
			{"go"},
			{"cli"},
		},
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{
		repos: map[string][]repoInfo{
			testDefaultOwner: {
				{Owner: testDefaultOwner, Name: "alpha", Topics: []string{"go", "cli"}},
				{Owner: testDefaultOwner, Name: "beta", Topics: []string{"go"}},
				{Owner: testDefaultOwner, Name: "gamma", Topics: []string{"cli"}},
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, testDefaultOwner+"/alpha", targets[0].Slug)
}

func TestResolveCloneTargetsTopicFiltersOR(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:  testDefaultOwner,
		Repos:  []string{"all"},
		Method: methodSSH,
		VCS:    vcsGit,
		Topics: []string{"go/rust"},
		TopicFilters: [][]string{
			{"go", "rust"},
		},
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{
		repos: map[string][]repoInfo{
			testDefaultOwner: {
				{Owner: testDefaultOwner, Name: "alpha", Topics: []string{"go"}},
				{Owner: testDefaultOwner, Name: "beta", Topics: []string{"rust"}},
				{Owner: testDefaultOwner, Name: "gamma", Topics: []string{"python"}},
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, targets, 2)
}

func withFakeOwnerLookup(t *testing.T, login string) {
	t.Helper()
	orig := ghOwnerLookup
	ghOwnerLookup = func() (string, error) { return login, nil }
	t.Cleanup(func() { ghOwnerLookup = orig })
}

func TestResolveCloneTargetsAtMeOwnerFlag(t *testing.T) {
	withFakeOwnerLookup(t, testDefaultOwner)

	cli := &CLI{
		Owner:      "@me",
		Repos:      []string{"alpha"},
		Method:     methodSSH,
		VCS:        vcsGit,
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, testDefaultOwner+"/alpha", targets[0].Slug)
}

func TestResolveCloneTargetsAtMeInRepoArg(t *testing.T) {
	withFakeOwnerLookup(t, testDefaultOwner)

	cli := &CLI{
		Repos:      []string{"@me/alpha"},
		Method:     methodSSH,
		VCS:        vcsGit,
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, testDefaultOwner+"/alpha", targets[0].Slug)
}

func TestResolveCloneTargetsAtMeCaseInsensitive(t *testing.T) {
	withFakeOwnerLookup(t, testDefaultOwner)

	cli := &CLI{
		Owner:      "@Me",
		Repos:      []string{"alpha"},
		Method:     methodSSH,
		VCS:        vcsGit,
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, testDefaultOwner+"/alpha", targets[0].Slug)
}

func TestResolveCloneTargetsAtMeAliasSkipsLookup(t *testing.T) {
	t.Setenv("CLONE_OWNER_ALIASES", "@me=alpha")
	orig := ghOwnerLookup
	ghOwnerLookup = func() (string, error) {
		t.Fatal("ghOwnerLookup called despite @me alias being set")
		return "", nil
	}
	t.Cleanup(func() { ghOwnerLookup = orig })

	cli := &CLI{
		Owner:      "@me",
		Repos:      []string{"repo"},
		Method:     methodSSH,
		VCS:        vcsGit,
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "alpha/repo", targets[0].Slug)
}

func TestResolveCloneTargetsAliasInOwnerFlag(t *testing.T) {
	t.Setenv("CLONE_OWNER_ALIASES", "a=alpha")

	cli := &CLI{
		Owner:      "a",
		Repos:      []string{"repo"},
		Method:     methodSSH,
		VCS:        vcsGit,
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "alpha/repo", targets[0].Slug)
}

func TestResolveCloneTargetsAliasInRepoArg(t *testing.T) {
	t.Setenv("CLONE_OWNER_ALIASES", "a=alpha")

	cli := &CLI{
		Repos:      []string{"a/repo"},
		Method:     methodSSH,
		VCS:        vcsGit,
		Visibility: "all",
	}

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "alpha/repo", targets[0].Slug)
}

func TestFormatTopicFilters(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		filters [][]string
		want    string
	}{
		{
			name:    "and",
			filters: [][]string{{"backend"}, {"cli"}},
			want:    "backend AND cli",
		},
		{
			name:    "or",
			filters: [][]string{{"backend", "cli"}},
			want:    "backend OR cli",
		},
		{
			name:    "mixed",
			filters: [][]string{{"backend", "platform"}, {"api"}},
			want:    "(backend OR platform) AND api",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, test.want, formatTopicFilters(test.filters))
		})
	}
}

func TestPluralize(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		singular string
		filters  [][]string
		want     string
	}{
		{
			name:     "single value",
			singular: "language",
			filters:  [][]string{{"go"}},
			want:     "language",
		},
		{
			name:     "multiple in one group",
			singular: "language",
			filters:  [][]string{{"go", "python"}},
			want:     "languages",
		},
		{
			name:     "multiple groups",
			singular: "topic",
			filters:  [][]string{{"foo"}, {"bar"}},
			want:     "topics",
		},
		{
			name:     "empty",
			singular: "topic",
			want:     "topic",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, test.want, pluralize(test.singular, test.filters))
		})
	}
}

func TestResolveCloneTargetsStarsFilter(t *testing.T) {
	t.Parallel()

	repos := []repoInfo{
		{Owner: testDefaultOwner, Name: "none", Stars: 0},
		{Owner: testDefaultOwner, Name: "tiny", Stars: 2},
		{Owner: testDefaultOwner, Name: "medium", Stars: 20},
		{Owner: testDefaultOwner, Name: "huge", Stars: 2000},
	}

	tests := []struct {
		name string
		expr string
		want []string
	}{
		{name: "at least 10", expr: ">=10", want: []string{"huge", "medium"}},
		{name: "at most 10", expr: "<=10", want: []string{"none", "tiny"}},
		{name: "less than one", expr: "<1", want: []string{"none"}},
		{name: "zero", expr: "=0", want: []string{"none"}},
		{name: "at most zero", expr: "<=0", want: []string{"none"}},
		{name: "only zero", expr: "0..0", want: []string{"none"}},
		{name: "range", expr: "10..100", want: []string{"medium"}},
		{name: "dash range", expr: "10-100", want: []string{"medium"}},
		{name: "bare N is at least N", expr: "1000", want: []string{"huge"}},
		{name: "exact", expr: "=20", want: []string{"medium"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cli := &CLI{
				Owner:       testDefaultOwner,
				Repos:       []string{"all"},
				Method:      methodSSH,
				VCS:         vcsGit,
				Visibility:  keywordAll,
				Parallelism: defaultParallelism,
				Stars:       test.expr,
			}
			require.NoError(t, cli.Validate())

			targets, _, err := resolveCloneTargets(
				context.Background(),
				cli,
				fakeRepoLister{repos: map[string][]repoInfo{testDefaultOwner: repos}},
			)
			require.NoError(t, err)

			got := xslices.Map(targets, func(target CloneTarget) string {
				return target.Repo
			})
			require.Equal(t, test.want, got)
		})
	}
}

func TestCLIValidateRejectsInvalidStars(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Repos:       []string{"owner/repo"},
		Stars:       "abc",
		Visibility:  keywordAll,
		Parallelism: defaultParallelism,
	}

	require.EqualError(t, cli.Validate(), `--stars: invalid range "abc"`)
}

func TestResolveCloneTargetsForgeBareRepoUsesForgeHost(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:       "alice",
		Repos:       []string{"repo"},
		Method:      methodSSH,
		VCS:         vcsGit,
		Visibility:  keywordAll,
		Parallelism: defaultParallelism,
		Forge:       forge.ForgeGitLab,
	}
	require.NoError(t, cli.Validate())

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(t, "git@gitlab.com:alice/repo.git", targets[0].Source)
	require.Equal(t, "https://gitlab.com/alice/repo", targets[0].RepoURL)
}

func TestResolveCloneTargetsForgeHTTPSMethod(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:       "alice",
		Repos:       []string{"repo"},
		Method:      methodHTTPS,
		VCS:         vcsGit,
		Visibility:  keywordAll,
		Parallelism: defaultParallelism,
		Forge:       forge.ForgeCodeberg,
	}
	require.NoError(t, cli.Validate())

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Equal(t, "https://codeberg.org/alice/repo.git", targets[0].Source)
}

func TestResolveCloneTargetsForgeSourcehutNoGitSuffix(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:       "~alice",
		Repos:       []string{"repo"},
		Method:      methodSSH,
		VCS:         vcsGit,
		Visibility:  keywordAll,
		Parallelism: defaultParallelism,
		Forge:       forge.ForgeSourcehut,
	}
	require.NoError(t, cli.Validate())

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Equal(t, "git@git.sr.ht:~alice/repo", targets[0].Source)
}

func TestResolveCloneTargetsForgeCustomHost(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:       "alice",
		Repos:       []string{"repo"},
		Method:      methodSSH,
		VCS:         vcsGit,
		Visibility:  keywordAll,
		Parallelism: defaultParallelism,
		Forge:       "git.example.com",
	}
	require.NoError(t, cli.Validate())

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Equal(t, "git@git.example.com:alice/repo.git", targets[0].Source)
	require.Equal(t, "https://git.example.com/alice/repo", targets[0].RepoURL)
}

func TestResolveCloneTargetsForgeURLArgOverridesForge(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Repos:       []string{"https://github.com/owner/repo"},
		Method:      methodSSH,
		VCS:         vcsGit,
		Visibility:  keywordAll,
		Parallelism: defaultParallelism,
		Forge:       forge.ForgeGitLab,
	}
	require.NoError(t, cli.Validate())

	targets, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Equal(t, "https://github.com/owner/repo.git", targets[0].Source)
	require.Equal(t, "https://github.com/owner/repo", targets[0].RepoURL)
}

func TestResolveCloneTargetsForgeRejectsAll(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:       "alice",
		Repos:       []string{"all"},
		Method:      methodSSH,
		VCS:         vcsGit,
		Visibility:  keywordAll,
		Parallelism: defaultParallelism,
		Forge:       forge.ForgeGitLab,
	}
	require.NoError(t, cli.Validate())

	_, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.EqualError(t, err, `"all" is only currently supported for GitHub hosts`)
}

func TestResolveCloneTargetsForgeRejectsPR(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:       "alice",
		Repos:       []string{"owner/repo#21"},
		Method:      methodSSH,
		VCS:         vcsGit,
		Visibility:  keywordAll,
		Parallelism: defaultParallelism,
		Forge:       forge.ForgeGitLab,
	}
	require.NoError(t, cli.Validate())

	_, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.EqualError(t, err, "PR references are only currently supported for GitHub hosts")
}

func TestResolveCloneTargetsForgeRejectsAtMe(t *testing.T) {
	t.Parallel()

	cli := &CLI{
		Owner:       "@me",
		Repos:       []string{"repo"},
		Method:      methodSSH,
		VCS:         vcsGit,
		Visibility:  keywordAll,
		Parallelism: defaultParallelism,
		Forge:       forge.ForgeGitLab,
	}
	require.NoError(t, cli.Validate())

	_, _, err := resolveCloneTargets(context.Background(), cli, fakeRepoLister{})
	require.EqualError(t, err, "@me is only currently supported for GitHub hosts")
}

func TestDedupeRequestsByForge(t *testing.T) {
	t.Parallel()
	repos := []repoRequest{
		{Owner: "sample", Name: "tool"},
		{
			Owner:         "sample",
			Name:          "tool",
			Host:          forge.HostGitHub,
			ExplicitOwner: true,
			Source:        "https://github.com/sample/tool.git",
		},
		{Owner: "sample", Name: "tool", Host: "git.example.org"},
	}
	require.Equal(t, []repoRequest{repos[0], repos[2]}, dedupeRequests(repos, forge.HostGitHub))
}

type parallelLister struct {
	fakeRepoLister

	started atomic.Int32
	release chan struct{}
}

func (l *parallelLister) wait(ctx context.Context) error {
	if l.started.Add(1) == 2 {
		close(l.release)
	}
	select {
	case <-l.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *parallelLister) ListOwnerRepos(
	ctx context.Context,
	owner string,
	_ repoListOptions,
) ([]repoInfo, error) {
	if err := l.wait(ctx); err != nil {
		return nil, err
	}
	return []repoInfo{{Owner: owner, Name: "tool"}}, nil
}

func (l *parallelLister) ResolvePR(ctx context.Context, _, _ string, number int) (prInfo, error) {
	if err := l.wait(ctx); err != nil {
		return prInfo{}, err
	}
	return prInfo{HeadRefName: fmt.Sprintf("topic-%d", number)}, nil
}

func TestParallelLookups(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		repos []string
		want  []string
	}{
		{"owners", []string{"second/all", "first/all"}, []string{"second/tool", "first/tool"}},
		{"pull requests", []string{"team/tool#3", "team/tool#1"}, []string{"team/tool#3", "team/tool#1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			cli := &CLI{Repos: tc.repos, OwnerDir: true, Parallelism: 2, Visibility: keywordAll}
			lister := &parallelLister{release: make(chan struct{})}
			var calls atomic.Int32
			lazy := lazyRepoLister(sync.OnceValues(func() (repoLister, error) {
				calls.Add(1)
				return lister, nil
			}))
			targets, _, err := resolveCloneTargets(ctx, cli, lazy)
			require.NoError(t, err)
			require.Equal(t, int32(1), calls.Load())
			require.Equal(t, tc.want, xslices.Map(targets, func(target CloneTarget) string {
				return filepath.ToSlash(target.Dest)
			}))
		})
	}
}

func TestGitHubRepositoryCase(t *testing.T) {
	t.Parallel()
	for _, filtered := range []bool{false, true} {
		cli := &CLI{
			Repos:      []string{"Team/Widget", "team/widget", "TEAM/other"},
			Visibility: keywordAll,
		}
		if filtered {
			cli.Languages = []string{"Go"}
		}
		lister := fakeRepoLister{repos: map[string][]repoInfo{
			"Team": {{Name: "widget", Language: "Go"}, {Name: "Other", Language: "Go"}},
		}}
		targets, _, err := resolveCloneTargets(t.Context(), cli, lister)
		require.NoError(t, err)
		require.Len(t, targets, 2)
		require.Equal(t, "Team/Widget", targets[0].Slug)
		require.Equal(t, "TEAM/other", targets[1].Slug)
	}

	requests := []repoRequest{
		{Owner: "Team", Name: "Widget", Branch: "feature"},
		{Owner: "team", Name: "widget", Branch: "Feature"},
		{Owner: "team", Name: "widget", Branch: "feature", Dir: "copy"},
	}
	require.Equal(t, requests, dedupeRequests(requests, forge.HostGitHub))
}
