package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gechr/clog"
	"github.com/stretchr/testify/require"
)

func TestNewCloner(t *testing.T) {
	t.Parallel()

	cloner := NewCloner(CloneTarget{
		Slug:         "owner/repo",
		Source:       "https://github.com/owner/repo.git",
		Dest:         "repo",
		VCS:          vcsGit,
		Depth:        1,
		SingleBranch: true,
	})
	require.NotNil(t, cloner)
	require.Equal(t, "https://github.com/owner/repo.git", cloner.Source)
	require.Equal(t, "owner/repo", cloner.Slug)
	require.Equal(t, "repo", cloner.Dest)
	require.True(t, cloner.SingleBranch)
}

func TestClonerGitCloneArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		cloner *Cloner
		want   []string
	}{
		{
			name: "default",
			cloner: NewCloner(CloneTarget{
				Slug:   "owner/repo",
				Source: "https://github.com/owner/repo.git",
				Dest:   "repo",
				VCS:    vcsGit,
			}),
			want: []string{
				"clone",
				"--progress",
				"https://github.com/owner/repo.git",
				"repo",
			},
		},
		{
			name: "quick",
			cloner: NewCloner(CloneTarget{
				Slug:         "owner/repo",
				Source:       "https://github.com/owner/repo.git",
				Dest:         "repo",
				VCS:          vcsGit,
				Depth:        1,
				SingleBranch: true,
			}),
			want: []string{
				"clone",
				"--progress",
				"--single-branch",
				"--depth=1",
				"https://github.com/owner/repo.git",
				"repo",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, test.want, test.cloner.gitCloneArgs(true))
		})
	}
}

func TestClonerJJInitArgs(t *testing.T) {
	t.Parallel()

	cloner := NewCloner(CloneTarget{
		Slug:   "owner/repo",
		Source: "git@github.com:owner/repo.git",
		Dest:   "repo",
		VCS:    vcsJJ,
		Depth:  1,
		Branch: "main",
	})
	want := []string{
		"--config",
		`signing.behavior="drop"`,
		"git",
		"init",
		"--color=never",
		"--colocate",
		".",
	}
	require.Equal(t, want, cloner.jjInitArgs())
}

func TestCloneCallbackProgress(t *testing.T) {
	t.Parallel()

	var stats atomic.Pointer[transferStats]
	group := clog.Group(t.Context())
	var snapshot *transferStats
	var first, second int
	task := group.Add(clog.Bar("Cloning", 1)).
		Progress(func(_ context.Context, update *clog.Update) error {
			cb := cloneCallback{update: update, transferStats: &stats}
			var p gitProgress
			p.apply("Receiving objects: 80% (80/100), 1.00 MiB | 2.00 MiB/s")
			cb.Progress(&p)
			snapshot = stats.Load()
			first = cb.lastProgress

			// The parser reuses p and Git may revise the total upward.
			p.apply("Receiving objects: 1% (81/10000), 3.00 MiB | 4.00 MiB/s")
			cb.Progress(&p)
			second = cb.lastProgress
			return nil
		})
	require.NoError(t, group.Wait().Silent())
	require.NoError(t, task.Silent())
	require.Equal(t, first, second)
	require.NotNil(t, snapshot)
	require.Equal(t, readTransferStats("(80/100), 1.00 MiB | 2.00 MiB/s"), *snapshot)
	require.Equal(t, readTransferStats("(81/10000), 3.00 MiB | 4.00 MiB/s"), *stats.Load())
}

func TestCloneCallbackAwaitRemoteStopsOnCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	cb := &cloneCallback{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		cb.awaitRemote(ctx)
	}()

	select {
	case <-done:
	case <-time.After(remoteSilenceDelay):
		t.Fatal("awaitRemote ignored a cancelled context")
	}
}

func TestShowOverallProgress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		repoCount int
		want      bool
	}{
		{
			name:      "zero repos",
			repoCount: 0,
			want:      false,
		},
		{
			name:      "one repo",
			repoCount: 1,
			want:      false,
		},
		{
			name:      "four repos",
			repoCount: 4,
			want:      false,
		},
		{
			name:      "five repos",
			repoCount: 5,
			want:      true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, test.want, showOverallProgress(test.repoCount))
		})
	}
}

func TestClonerLinkUsesPRIdentity(t *testing.T) {
	t.Parallel()

	cloner := NewCloner(CloneTarget{
		Label:   "owner/repo",
		Slug:    "owner/repo",
		RepoURL: "https://github.com/owner/repo",
		PRLabel: "21",
	})

	require.Equal(t, "repository", cloner.LinkKey())
	require.Equal(t, "owner/repo", cloner.LinkText())
	require.Equal(t, "https://github.com/owner/repo", cloner.LinkURL())
	require.Equal(t, "pr", cloner.RefKey())
	require.Equal(t, "21", cloner.RefText())
	require.Equal(t, "https://github.com/owner/repo/pull/21", cloner.RefURL())
}

func TestClonerLinkUsesRepositoryIdentity(t *testing.T) {
	t.Parallel()

	cloner := NewCloner(CloneTarget{
		Label:   "repo",
		Slug:    "owner/repo",
		RepoURL: "https://github.com/owner/repo",
	})

	require.Equal(t, "repository", cloner.LinkKey())
	require.Equal(t, "repo", cloner.LinkText())
	require.Equal(t, "https://github.com/owner/repo", cloner.LinkURL())
	require.Empty(t, cloner.RefKey())
	require.Empty(t, cloner.RefText())
	require.Empty(t, cloner.RefURL())
}

func TestClonerShowsDestination(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		baseDir string
		custom  bool
		want    bool
	}{
		{name: "default"},
		{name: "custom", custom: true, want: true},
		{name: "base directory", baseDir: "/tmp/clone-123", want: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cloner := NewCloner(CloneTarget{CustomDest: test.custom})
			require.Equal(t, test.want, cloner.showsDestination(test.baseDir))
		})
	}
}

func TestClonerRefLinks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cloner  *Cloner
		wantKey string
		wantURL string
	}{
		{
			name: "commit",
			cloner: NewCloner(CloneTarget{
				Commit:  "83c74cc3e85aeaa4b63de7dc529909791de67206",
				RepoURL: "https://github.com/owner/repo",
			}),
			wantKey: "commit",
			wantURL: "https://github.com/owner/repo/commit/83c74cc3e85aeaa4b63de7dc529909791de67206",
		},
		{
			name: "tag",
			cloner: NewCloner(CloneTarget{
				Branch:  "release/v1.2.3",
				Tag:     "release/v1.2.3",
				RepoURL: "https://github.com/owner/repo",
			}),
			wantKey: "tag",
			wantURL: "https://github.com/owner/repo/releases/tag/release%2Fv1.2.3",
		},
		{
			name: "branch",
			cloner: NewCloner(CloneTarget{
				Branch:  "feature/logging",
				RepoURL: "https://github.com/owner/repo",
			}),
			wantKey: "branch",
			wantURL: "https://github.com/owner/repo/tree/feature%2Flogging",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, test.wantKey, test.cloner.RefKey())
			wantText := test.cloner.Branch
			if test.cloner.Commit != "" {
				wantText = "83c74cc3"
			}
			require.Equal(t, wantText, test.cloner.RefText())
			require.Equal(t, test.wantURL, test.cloner.RefURL())
		})
	}
}

func TestClonerDryRunCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		cloner *Cloner
		want   string
	}{
		{
			name: "git",
			cloner: NewCloner(CloneTarget{
				BinGit: "git",
				Slug:   "owner/repo",
				Source: "git@github.com:owner/repo.git",
				Dest:   "repo",
				VCS:    vcsGit,
			}),
			want: "git clone git@github.com:owner/repo.git repo",
		},
		{
			name: "jj two-step",
			cloner: NewCloner(CloneTarget{
				BinGit: "git",
				BinJJ:  "jj",
				Slug:   "owner/repo",
				Source: "git@github.com:owner/repo.git",
				Dest:   "repo",
				VCS:    vcsJJ,
			}),
			want: "git clone git@github.com:owner/repo.git repo" + dryRunSep() + "" +
				`jj --config 'signing.behavior="drop"' git init --color=never --colocate repo`,
		},
		{
			name: "git with PR",
			cloner: &Cloner{
				BinGit:      "git",
				Slug:        "owner/repo",
				Source:      "git@github.com:owner/repo.git",
				Dest:        "repo",
				VCS:         vcsGit,
				PullRequest: "21",
				PRHeadRef:   "feature-branch",
			},
			want: "git clone git@github.com:owner/repo.git repo" + dryRunSep() + "" +
				"git -C repo fetch origin refs/pull/21/head:feature-branch --no-tags" + dryRunSep() + "" +
				"git -C repo checkout feature-branch",
		},
		{
			name: "git with commit",
			cloner: &Cloner{
				BinGit: "git",
				Commit: "83c74cc3e85aeaa4b63de7dc529909791de67206",
				Source: "git@github.com:owner/repo.git",
				Dest:   "repo",
				VCS:    vcsGit,
			},
			want: "git clone git@github.com:owner/repo.git repo" + dryRunSep() + "" +
				"git -C repo fetch origin 83c74cc3e85aeaa4b63de7dc529909791de67206 --no-tags" + dryRunSep() + "" +
				"git -C repo checkout 83c74cc3e85aeaa4b63de7dc529909791de67206",
		},
		{
			name: "jj with PR",
			cloner: &Cloner{
				BinGit:      "git",
				BinJJ:       "jj",
				Slug:        "owner/repo",
				Source:      "git@github.com:owner/repo.git",
				Dest:        "repo",
				VCS:         vcsJJ,
				PullRequest: "21",
				PRHeadRef:   "feature-branch",
			},
			want: "git clone git@github.com:owner/repo.git repo" + dryRunSep() + "" +
				`jj --config 'signing.behavior="drop"' git init --color=never --colocate repo` + dryRunSep() + "" +
				"git -C repo fetch origin refs/pull/21/head:feature-branch --no-tags" + dryRunSep() + "" +
				`jj --config 'signing.behavior="drop"' -R repo git import` + dryRunSep() + "" +
				`jj --config 'signing.behavior="drop"' -R repo new feature-branch`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, test.want, test.cloner.DryRunCommand())
		})
	}
}

func TestNewFetcher(t *testing.T) {
	t.Parallel()

	fetcher := NewFetcher(CloneTarget{
		BinGit:  "git",
		BinJJ:   "jj",
		Slug:    "owner/repo",
		Dest:    "repo",
		Label:   "owner/repo",
		RepoURL: "https://github.com/owner/repo",
		VCS:     vcsGit,
	}, false, false)
	require.NotNil(t, fetcher)
	require.Equal(t, "git", fetcher.BinGit)
	require.Equal(t, "jj", fetcher.BinJJ)
	require.Equal(t, "owner/repo", fetcher.Slug)
	require.Equal(t, "repo", fetcher.Dest)
	require.Equal(t, vcsGit, fetcher.VCS)
}

func TestFetcherGitFetchArgs(t *testing.T) {
	t.Parallel()

	fetcher := &Fetcher{BinGit: "git", Dest: "repo", VCS: vcsGit}

	require.Equal(t, []string{"-C", "repo", "fetch", "--progress"}, fetcher.gitFetchArgs(true))
	require.Equal(t, []string{"-C", "repo", "fetch"}, fetcher.gitFetchArgs(false))
}

func TestFetcherGitPullArgs(t *testing.T) {
	t.Parallel()

	fetcher := &Fetcher{BinGit: "git", Dest: "repo", VCS: vcsGit, Pull: true}
	require.Equal(
		t,
		[]string{"-C", "repo", "pull", "--rebase", "--progress"},
		fetcher.gitFetchArgs(true),
	)
	require.Equal(t, []string{"-C", "repo", "pull", "--rebase"}, fetcher.gitFetchArgs(false))
}

func TestFetcherGitPullForceArgs(t *testing.T) {
	t.Parallel()

	fetcher := &Fetcher{BinGit: "git", Dest: "repo", VCS: vcsGit, Pull: true, Force: true}
	require.Equal(
		t,
		[]string{"-C", "repo", "pull", "--rebase", "--force"},
		fetcher.gitFetchArgs(false),
	)
}

func TestFetcherJJPullStillUsesFetch(t *testing.T) {
	t.Parallel()

	// For jj-colocated repos, --pull collapses to --fetch behavior.
	fetcher := &Fetcher{BinGit: "git", Dest: "repo", VCS: vcsJJ, Pull: true, Force: true}
	require.Equal(t, []string{"-C", "repo", "fetch"}, fetcher.gitFetchArgs(false))
}

func TestFetcherDryRunCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		fetcher *Fetcher
		want    string
	}{
		{
			name:    "git",
			fetcher: &Fetcher{BinGit: "git", Dest: "repo", VCS: vcsGit},
			want:    "git -C repo fetch",
		},
		{
			name:    "jj",
			fetcher: &Fetcher{BinGit: "git", BinJJ: "jj", Dest: "repo", VCS: vcsJJ},
			want: "git -C repo fetch" + dryRunSep() +
				`jj --config 'signing.behavior="drop"' -R repo git import --quiet`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, test.want, test.fetcher.DryRunCommand())
		})
	}
}

func TestPrepareClonersWithFetch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	targets := []CloneTarget{
		{
			BinGit: "git",
			Slug:   "owner/existing",
			Label:  "owner/existing",
			Dest:   dir, // exists
			VCS:    vcsGit,
		},
		{
			BinGit: "git",
			Slug:   "owner/new-repo",
			Label:  "owner/new-repo",
			Dest:   dir + "/nonexistent",
			VCS:    vcsGit,
		},
	}

	cloners, fetchers, err := prepareCloners(targets, prepareCloneOpts{Fetch: true})
	require.NoError(t, err)
	require.Len(t, cloners, 1)
	require.Equal(t, "owner/new-repo", cloners[0].Slug)
	require.Len(t, fetchers, 1)
	require.Equal(t, "owner/existing", fetchers[0].Slug)
}

func TestGroupFooterLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		cloners    []*Cloner
		fetchers   []*Fetcher
		wantActive string
		wantDone   string
	}{
		{
			name:       "clones only",
			cloners:    []*Cloner{{}},
			wantActive: "Cloning",
			wantDone:   "Cloned",
		},
		{
			name:       "fetches only",
			fetchers:   []*Fetcher{{}},
			wantActive: "Fetching",
			wantDone:   "Fetched",
		},
		{
			name:       "mixed",
			cloners:    []*Cloner{{}},
			fetchers:   []*Fetcher{{}},
			wantActive: "Syncing",
			wantDone:   "Synced",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			active, done := groupFooterLabel(test.cloners, test.fetchers)
			require.Equal(t, test.wantActive, active)
			require.Equal(t, test.wantDone, done)
		})
	}
}

func TestPrepareClonersWithoutFetch(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	targets := []CloneTarget{
		{
			BinGit: "git",
			Slug:   "owner/existing",
			Label:  "owner/existing",
			Dest:   dir, // exists
			VCS:    vcsGit,
		},
		{
			BinGit: "git",
			Slug:   "owner/new-repo",
			Label:  "owner/new-repo",
			Dest:   dir + "/nonexistent",
			VCS:    vcsGit,
		},
	}

	cloners, fetchers, err := prepareCloners(targets, prepareCloneOpts{})
	require.NoError(t, err)
	require.Len(t, cloners, 1)
	require.Equal(t, "owner/new-repo", cloners[0].Slug)
	require.Empty(t, fetchers)
}

// mkBareRepo lays out the parts of a bare repository that identify it, which
// is how a --mirror clone is recognized: it has no .git marker to find.
func mkBareRepo(t *testing.T, dir string) string {
	t.Helper()

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "objects"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "refs"), 0o755))
	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644),
	)
	return dir
}

func TestIsReplaceable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		setup func(t *testing.T, dir string) string
		want  bool
	}{
		{
			name: "git checkout",
			setup: func(t *testing.T, dir string) string {
				t.Helper()
				require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))
				return dir
			},
			want: true,
		},
		{
			name: "jj checkout",
			setup: func(t *testing.T, dir string) string {
				t.Helper()
				require.NoError(t, os.MkdirAll(filepath.Join(dir, ".jj"), 0o755))
				return dir
			},
			want: true,
		},
		{
			name:  "bare mirror clone",
			setup: func(t *testing.T, dir string) string { t.Helper(); return mkBareRepo(t, dir) },
			want:  true,
		},
		{
			name:  "empty directory",
			setup: func(t *testing.T, dir string) string { t.Helper(); return dir },
			want:  true,
		},
		{
			name: "directory holding unrelated files",
			setup: func(t *testing.T, dir string) string {
				t.Helper()
				require.NoError(
					t,
					os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hi"), 0o644),
				)
				return dir
			},
			want: false,
		},
		{
			name: "a file, not a directory",
			setup: func(t *testing.T, dir string) string {
				t.Helper()
				path := filepath.Join(dir, "file")
				require.NoError(t, os.WriteFile(path, []byte("hi"), 0o644))
				return path
			},
			want: false,
		},
		{
			name: "missing path",
			setup: func(t *testing.T, dir string) string {
				t.Helper()
				return filepath.Join(dir, "nonexistent")
			},
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, test.want, isReplaceable(test.setup(t, t.TempDir())))
		})
	}
}

func TestExecuteClonesDryRunForce(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755))
	keep := filepath.Join(dir, "notes.txt")
	require.NoError(t, os.WriteFile(keep, []byte("local changes"), 0o644))
	mirror := mkBareRepo(t, t.TempDir())
	parent := filepath.Join(t.TempDir(), "missing")

	targets := []CloneTarget{
		{BinGit: "git", Source: "owner/repo", Dest: dir, VCS: vcsGit},
		{BinGit: "git", Source: "owner/mirror", Dest: mirror, Mirror: true, VCS: vcsGit},
		{BinGit: "git", Source: "owner/new", Dest: filepath.Join(parent, "new"), VCS: vcsGit},
	}

	err := executeClones(t.Context(), &CLI{DryRun: true, Force: true}, "", targets)
	require.NoError(t, err)
	require.DirExists(t, filepath.Join(dir, ".git"))
	require.FileExists(t, keep)
	require.FileExists(t, filepath.Join(mirror, "HEAD"))
	require.NoDirExists(t, parent)
}

func TestExecuteClonesForceRefusesNonClone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	keep := filepath.Join(dir, "notes.txt")
	require.NoError(t, os.WriteFile(keep, []byte("important"), 0o644))

	targets := []CloneTarget{
		{BinGit: "git", Slug: "owner/repo", Label: "owner/repo", Dest: dir, VCS: vcsGit},
	}

	for _, dryRun := range []bool{false, true} {
		err := executeClones(t.Context(), &CLI{Force: true, DryRun: dryRun}, "", targets)
		require.EqualError(
			t,
			err,
			"refusing to overwrite "+dir+": not a clone (remove it yourself if you meant to replace it)",
		)
		require.FileExists(t, keep, "the refused directory must be left untouched")
	}
}

func TestPrepareClonersForceReplacesClone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o755))

	targets := []CloneTarget{
		{BinGit: "git", Slug: "owner/repo", Label: "owner/repo", Dest: dir, VCS: vcsGit},
	}

	cloners, _, err := prepareCloners(targets, prepareCloneOpts{Force: true})
	require.NoError(t, err)
	require.Len(t, cloners, 1)
	require.DirExists(t, filepath.Join(dir, ".git"))
	require.NotNil(t, cloners[0].original)
}

func TestPrepareClonersForceReplacesMirror(t *testing.T) {
	t.Parallel()

	dir := mkBareRepo(t, t.TempDir())

	targets := []CloneTarget{
		{
			BinGit: "git",
			Slug:   "owner/repo",
			Label:  "owner/repo",
			Dest:   dir,
			Mirror: true,
			VCS:    vcsGit,
		},
	}

	cloners, _, err := prepareCloners(targets, prepareCloneOpts{Force: true})
	require.NoError(t, err)
	require.Len(t, cloners, 1)
	require.FileExists(t, filepath.Join(dir, "HEAD"))
	require.NotNil(t, cloners[0].original)
}

func TestForcePreservesOriginal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dest := filepath.Join(root, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(dest, ".git"), 0o755))
	keep := filepath.Join(dest, "notes.txt")
	require.NoError(t, os.WriteFile(keep, []byte("local"), 0o644))
	first := CloneTarget{Dest: dest, BinGit: filepath.Join(root, "missing"), Source: "sample"}
	cli := &CLI{Force: true, Quiet: true, Parallelism: 1}
	plain := filepath.Join(root, "plain")
	require.NoError(t, os.WriteFile(plain, []byte("keep"), 0o644))
	for _, other := range []string{plain, filepath.Join(dest, "nested")} {
		_, _, err := prepareCloners(
			[]CloneTarget{first, {Dest: other}},
			prepareCloneOpts{Force: true},
		)
		require.Error(t, err)
		require.FileExists(t, keep)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, executeClones(ctx, cli, root, []CloneTarget{first}), context.Canceled)
	require.FileExists(t, keep)
	require.Error(t, executeClones(t.Context(), cli, root, []CloneTarget{first}))
	require.FileExists(t, keep)
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 2)
}

func TestForceInstallsFinishedClone(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := filepath.Join(root, "source")
	dest := filepath.Join(root, "repo")
	require.NoError(t, runCommandInDir(t.Context(), root, "git", []string{"init", "--bare", src}))
	require.NoError(t, os.MkdirAll(filepath.Join(dest, ".git"), 0o755))
	keep := filepath.Join(dest, "notes.txt")
	require.NoError(t, os.WriteFile(keep, []byte("local"), 0o644))
	target := CloneTarget{
		Dest:   dest,
		BinGit: "git",
		Source: src,
		VCS:    vcsJJ,
		BinJJ:  filepath.Join(root, "missing"),
	}
	opts := prepareCloneOpts{Force: true}
	cloners, _, err := prepareCloners([]CloneTarget{target}, opts)
	require.NoError(t, err)
	require.Error(t, cloners[0].Run(t.Context(), nil, nil))
	require.FileExists(t, keep)

	target.VCS = vcsGit
	cloners, _, err = prepareCloners([]CloneTarget{target}, opts)
	require.NoError(t, err)
	require.NoError(t, cloners[0].Run(t.Context(), nil, nil))
	require.NoFileExists(t, keep)
	require.FileExists(t, filepath.Join(dest, ".git", "HEAD"))
}

func TestAggregateSpeed(t *testing.T) {
	t.Parallel()
	transfers := make([]atomic.Pointer[transferStats], 3)
	transfers[0].Store(&transferStats{Speed: 120})
	transfers[2].Store(&transferStats{Speed: 80})
	require.InDelta(t, 200, aggregateSpeed(transfers), 0.001)
	transfers[0].Store(nil)
	require.InDelta(t, 80, aggregateSpeed(transfers), 0.001)
	transfers[2].Store(nil)
	require.Zero(t, aggregateSpeed(transfers))
}

func TestShallowRefFetch(t *testing.T) {
	t.Parallel()
	for _, c := range []*Cloner{
		{BinGit: "git", Source: "origin", Dest: "repo", PullRequest: "4", PRHeadRef: "topic", Depth: 1, SingleBranch: true},
		{BinGit: "git", Source: "origin", Dest: "repo", Commit: "abcdef12", Depth: 3},
	} {
		flag := "--depth=" + strconv.Itoa(c.Depth)
		require.Equal(
			t,
			[]string{"fetch", "origin", "ref", "--no-tags", flag},
			c.refFetchArgs("ref"),
		)
		require.Equal(t, 2, strings.Count(c.DryRunCommand(), flag))
	}
}
