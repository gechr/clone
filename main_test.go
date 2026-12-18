package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/alecthomas/kong"
	"github.com/gechr/clog"
	"github.com/gechr/conductor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompletionStatus(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name    string
		err     error
		done    string
		state   clog.ProgramState
		message string
	}{
		{name: "success", state: clog.ProgramStateDone, message: "Complete"},
		{name: "success with label", done: "Cloned repositories", state: clog.ProgramStateDone, message: "Cloned repositories"},
		{name: "failure ignores label", err: errSilent, done: "Cloned repositories", state: clog.ProgramStateError, message: "Failed"},
		{name: "failure", err: errSilent, state: clog.ProgramStateError, message: "Failed"},
		{name: "usage", err: &userError{exitCode: exitCodeUsage}, state: clog.ProgramStateError, message: "Failed"},
		{name: "canceled", err: context.Canceled, state: clog.ProgramStateIdle, message: "Cancelled"},
		{name: "interrupted", err: errInterrupted, state: clog.ProgramStateIdle, message: "Cancelled"},
		{name: "signal", err: &userError{exitCode: exitCodeSignal}, state: clog.ProgramStateIdle, message: "Cancelled"},
		{name: "wrapped signal", err: fmt.Errorf("operation: %w", &userError{exitCode: exitCodeSignal}), state: clog.ProgramStateIdle, message: "Cancelled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, clog.ProgramStatus{
				State: tt.state, App: "clone", Message: tt.message,
			}, completionStatus(tt.err, tt.done))
		})
	}
}

func TestIsCanceled(t *testing.T) {
	t.Parallel()

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	assert.True(t, isCanceled(canceled, errSilent))
	assert.True(t, isCanceled(t.Context(), fmt.Errorf("list: %w", context.Canceled)))
	assert.False(t, isCanceled(t.Context(), errSilent))
}

// TestMain replaces ghOwnerLookup with a fail-fast stub so any test that
// reaches the GitHub owner lookup path without explicitly stubbing it fails
// instantly instead of hanging on a real network call.
func TestMain(m *testing.M) {
	ghOwnerLookup = func() (string, error) {
		return "", fmt.Errorf(
			"ghOwnerLookup called without a stub - tests must not hit the network",
		)
	}
	os.Exit(m.Run())
}

// buildParser and parseArgs mirror the production wiring (conductor builds
// the parser; CLI.Run applies afterParse) as a plain-kong test harness.
func buildParser(cli *CLI) *kong.Kong {
	parser := kong.Must(cli, kong.Name("clone"), kong.UsageOnError())
	setMethodDefault(parser)
	return parser
}

func parseArgs(parser *kong.Kong, args []string) error {
	kctx, err := parser.Parse(args)
	if err != nil {
		return err
	}
	cli, ok := reflect.TypeAssert[*CLI](parser.Model.Target.Addr())
	if !ok {
		return fmt.Errorf("parser target is not *CLI")
	}
	return cli.afterParse(kctx)
}

func TestBuildParserActivityFilters(t *testing.T) {
	t.Setenv("CLONE_OWNER", "")
	t.Setenv("CLONE_FORGE", "")
	for _, flag := range []string{"--pushed", "--updated"} {
		var cli CLI
		require.NoError(t, parseArgs(buildParser(&cli), []string{flag, "1y2w3d4h"}))
		const age = (365+2*7+3)*24*time.Hour + 4*time.Hour
		require.Equal(t, age, cli.Pushed.age+cli.Updated.age)
		require.True(t, requiresRepoQuery(&cli, []repoRequest{{Name: "repo"}}))

		for _, value := range []string{"", "0", "-1d", "1d1w", "bad", "><1d", "<="} {
			var invalid CLI
			require.Error(
				t,
				parseArgs(buildParser(&invalid), []string{flag + "=" + value, "owner/repo"}),
			)
		}
		var other CLI
		require.EqualError(
			t,
			parseArgs(buildParser(&other), []string{"--forge=gitlab", flag, "2w", "owner/repo"}),
			flag+" is only currently supported for GitHub hosts",
		)
	}
}

func TestAgeFilter(t *testing.T) {
	t.Parallel()
	now := time.Now()
	boundary := now.Add(-24 * time.Hour)
	for _, test := range []struct {
		expr                string
		newer, equal, older bool
	}{
		{"1d", true, true, false},
		{"<1d", true, false, false},
		{"<=1d", true, true, false},
		{">1d", false, false, true},
		{">=1d", false, true, true},
	} {
		var f ageFilter
		require.NoError(t, f.UnmarshalText([]byte(test.expr)))
		require.Equal(t, test.newer, f.matches(now, boundary.Add(time.Second)), test.expr)
		require.Equal(t, test.equal, f.matches(now, boundary), test.expr)
		require.Equal(t, test.older, f.matches(now, boundary.Add(-time.Second)), test.expr)
		require.False(t, f.matches(now, time.Time{}))
	}
	require.True(t, ageFilter{}.matches(now, time.Time{}))
}

func TestPartialClone(t *testing.T) {
	t.Setenv("CLONE_OWNER_DIR", "false")
	t.Setenv("CLONE_FORGE", "")
	var cli CLI
	require.NoError(t, parseArgs(buildParser(&cli), []string{
		"--git", "--method=ssh", "--filter=blob:none", "--branch=main", "owner/repo",
	}))
	cli.binGit = "git"
	targets, _, err := resolveCloneTargets(t.Context(), &cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	cloner := NewCloner(targets[0])
	require.Equal(
		t,
		"git clone --filter=blob:none --branch main git@github.com:owner/repo.git repo",
		cloner.DryRunCommand(),
	)
	require.Equal(t, []string{
		"clone",
		"--progress",
		"--filter=blob:none",
		"--branch",
		"main",
		"git@github.com:owner/repo.git",
		"repo",
	}, cloner.gitCloneArgs(true))
}

func TestPartialCloneRejectsJJ(t *testing.T) {
	t.Setenv("CLONE_VCS", "jj")
	for _, args := range [][]string{
		{"--jj", "--filter=blob:none", "owner/repo"},
		{"--vcs=jj", "--filter=tree:0", "owner/repo"},
		{"--filter=blob:none", "owner/repo"},
	} {
		var cli CLI
		require.EqualError(t, parseArgs(buildParser(&cli), args),
			"--filter is not supported with jj (use --git)")
	}
	var git CLI
	require.NoError(
		t,
		parseArgs(buildParser(&git), []string{"--git", "--filter=blob:none", "owner/repo"}),
	)
}

func TestBuildParserQuick(t *testing.T) {
	t.Parallel()

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"-Q", "owner/repo"})
	require.NoError(t, err)

	cli.Normalize()
	assert.Equal(t, 1, cli.Depth)
	assert.True(t, cli.Quick)
	assert.Equal(t, []string{"owner/repo"}, cli.Repos)
}

func TestBuildParserSkipLFS(t *testing.T) {
	t.Parallel()

	for _, flag := range []string{"-L", "--skip-lfs"} {
		var cli CLI
		parser := buildParser(&cli)
		err := parseArgs(parser, []string{flag, "owner/repo"})
		require.NoError(t, err)

		assert.True(t, cli.SkipLFS, flag)
	}
}

func TestRecursiveSparseClone(t *testing.T) {
	t.Setenv("CLONE_OWNER_DIR", "false")
	t.Setenv("CLONE_FORGE", "")
	var cli CLI
	require.NoError(t, parseArgs(buildParser(&cli), []string{
		"--git", "--method=ssh", "--recursive", "--sparse", "owner/repo",
	}))
	cli.binGit = "git"
	targets, _, err := resolveCloneTargets(t.Context(), &cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(
		t,
		"git clone --recurse-submodules --sparse git@github.com:owner/repo.git repo",
		NewCloner(targets[0]).DryRunCommand(),
	)
}

func TestQuickRecursiveShallowSubmodules(t *testing.T) {
	t.Setenv("CLONE_OWNER_DIR", "false")
	t.Setenv("CLONE_FORGE", "")
	t.Setenv("CLONE_VCS", "")
	var cli CLI
	require.NoError(t, parseArgs(buildParser(&cli), []string{
		"--method=ssh", "--quick", "--recursive", "owner/repo",
	}))
	cli.binGit = "git"
	targets, _, err := resolveCloneTargets(t.Context(), &cli, fakeRepoLister{})
	require.NoError(t, err)
	require.Len(t, targets, 1)
	require.Equal(
		t,
		"git clone --single-branch --depth=1 --recurse-submodules --shallow-submodules "+
			"git@github.com:owner/repo.git repo",
		NewCloner(targets[0]).DryRunCommand(),
	)
}

func TestRecursiveSparseValidation(t *testing.T) {
	t.Setenv("CLONE_VCS", "")
	tests := []struct {
		args []string
		want string
	}{
		{
			args: []string{"--recursive", "--mirror", "owner/repo"},
			want: "--recursive and --mirror can't be used together",
		},
		{
			args: []string{"--sparse", "--mirror", "owner/repo"},
			want: "--sparse and --mirror can't be used together",
		},
		{
			args: []string{"--jj", "--sparse", "owner/repo"},
			want: "--sparse is not supported with jj (use --git)",
		},
	}
	for _, test := range tests {
		var cli CLI
		require.EqualError(t, parseArgs(buildParser(&cli), test.args), test.want, test.args)
	}
}

func TestBuildParserOwnerDir(t *testing.T) {
	t.Parallel()

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"-D", "gechr/clone"})
	require.NoError(t, err)

	assert.True(t, cli.OwnerDir)
	assert.Equal(t, []string{"gechr/clone"}, cli.Repos)
}

func TestBuildParserOwnerDirEnv(t *testing.T) {
	t.Setenv("CLONE_OWNER_DIR", "1")

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"gechr/clone"})
	require.NoError(t, err)

	assert.True(t, cli.OwnerDir)
}

func TestBuildParserRejectsQuickWithDepth(t *testing.T) {
	t.Parallel()

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"--quick", "--depth=5", "owner/repo"})
	require.EqualError(t, err, "--depth and --quick can't be used together")
}

func TestBuildParserAcceptsMirrorWithForce(t *testing.T) {
	t.Parallel()

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"--mirror", "--force", "--git", "owner/repo"})
	require.NoError(t, err)

	assert.True(t, cli.Mirror)
	assert.True(t, cli.Force)
}

func TestBuildParserRejectsFetchWithForce(t *testing.T) {
	t.Parallel()

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"--fetch", "--force", "owner/repo"})
	require.EqualError(t, err, "--fetch and --force can't be used together")
}

func TestBuildParserRejectsFetchWithMirror(t *testing.T) {
	t.Parallel()

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"--fetch", "--mirror", "owner/repo"})
	require.EqualError(t, err, "--mirror and --fetch can't be used together")
}

func TestBuildParserAttachedShortFlags(t *testing.T) {
	t.Parallel()

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"--depth=10", "-P5", "owner/repo"})
	require.NoError(t, err)

	assert.Equal(t, 10, cli.Depth)
	assert.Equal(t, 5, cli.Parallelism)
}

func TestBuildParserFlagAliases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		args  []string
		check func(t *testing.T, cli *CLI)
	}{
		{
			name: "bookmark",
			args: []string{"--bookmark=main", "repo"},
			check: func(t *testing.T, cli *CLI) {
				t.Helper()
				assert.Equal(t, "main", cli.Branch)
			},
		},
		{
			name: "org",
			args: []string{"--org=owner", "repo"},
			check: func(t *testing.T, cli *CLI) {
				t.Helper()
				assert.Equal(t, "owner", cli.Owner)
			},
		},
		{
			name: "organization",
			args: []string{"--organization", "owner", "repo"},
			check: func(t *testing.T, cli *CLI) {
				t.Helper()
				assert.Equal(t, "owner", cli.Owner)
			},
		},
		{
			name: "archive",
			args: []string{"--archive", "all"},
			check: func(t *testing.T, cli *CLI) {
				t.Helper()
				assert.True(t, cli.Archived)
			},
		},
		{
			name: "archives",
			args: []string{"--archives", "all"},
			check: func(t *testing.T, cli *CLI) {
				t.Helper()
				assert.True(t, cli.Archived)
			},
		},
		{
			name: "fork",
			args: []string{"--fork", "all"},
			check: func(t *testing.T, cli *CLI) {
				t.Helper()
				assert.True(t, cli.Forked)
			},
		},
		{
			name: "forks",
			args: []string{"--forks", "all"},
			check: func(t *testing.T, cli *CLI) {
				t.Helper()
				assert.True(t, cli.Forked)
			},
		},
		{
			name: "dry-run",
			args: []string{"--dry-run", "repo"},
			check: func(t *testing.T, cli *CLI) {
				t.Helper()
				assert.True(t, cli.DryRun)
			},
		},
		{
			name: "dir",
			args: []string{"--dir=/tmp", "repo"},
			check: func(t *testing.T, cli *CLI) {
				t.Helper()
				assert.Equal(t, "/tmp", cli.Directory)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			var cli CLI
			parser := buildParser(&cli)
			err := parseArgs(parser, test.args)
			require.NoError(t, err)
			test.check(t, &cli)
		})
	}
}

func TestBuildParserMethodHTTP(t *testing.T) {
	t.Parallel()

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"--method=http", "repo"})
	require.NoError(t, err)

	cli.Normalize()
	assert.Equal(t, methodHTTPS, cli.Method)
}

func TestBuildParserVCSEnum(t *testing.T) {
	t.Parallel()

	var cli CLI
	parser := buildParser(&cli)
	var vcsFlag *kong.Flag
	for _, flag := range parser.Model.Flags {
		if flag.Name == "vcs" {
			vcsFlag = flag
			break
		}
	}
	require.NotNil(t, vcsFlag)
	assert.Equal(t, "git,jj", vcsFlag.Enum)

	var kerr *kong.ParseError
	err := parseArgs(parser, []string{"--vcs=svn", "repo"})
	require.ErrorAs(t, err, &kerr)
	assert.Equal(t, `--vcs must be one of "git","jj" but got "svn"`, err.Error())
}

func TestParseArgsUsesEnvVCSWhenUnset(t *testing.T) {
	t.Setenv(envCloneVCS, vcsJJ)

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"repo"})
	require.NoError(t, err)
	assert.Equal(t, vcsJJ, cli.VCS)
}

func TestParseArgsExplicitVCSOverridesEnv(t *testing.T) {
	t.Setenv(envCloneVCS, vcsJJ)

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"--vcs=git", "repo"})
	require.NoError(t, err)
	assert.Equal(t, vcsGit, cli.VCS)
}

func TestParseArgsExplicitAliasOverridesEnv(t *testing.T) {
	t.Setenv(envCloneVCS, vcsGit)

	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"--jj", "repo"})
	require.NoError(t, err)
	assert.Equal(t, vcsJJ, cli.VCS)
}

func TestParseArgsRejectsExplicitAliasWithExplicitVCS(t *testing.T) {
	var cli CLI
	parser := buildParser(&cli)
	err := parseArgs(parser, []string{"--vcs=git", "--jj", "repo"})
	require.EqualError(t, err, "--jj and --vcs can't be used together")
}

func TestConfigureClogWritesErrorsToStderr(t *testing.T) {
	originalStdout := os.Stdout
	originalStderr := os.Stderr
	originalLogger := clog.Default()

	stdoutR, stdoutW, err := os.Pipe()
	require.NoError(t, err)
	stderrR, stderrW, err := os.Pipe()
	require.NoError(t, err)

	os.Stdout = stdoutW
	os.Stderr = stderrW
	clog.SetDefault(clog.New(clog.Stdout(clog.ColorNever)))

	t.Cleanup(func() {
		os.Stdout = originalStdout
		os.Stderr = originalStderr
		clog.SetDefault(originalLogger)
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
	})

	// Stderr routing comes from conductor's defaults; clone's configureClog
	// layers on top, mirroring the production conductor.New order.
	conductor.LogDefaults()
	configureClog()
	clog.SetColorMode(clog.ColorNever)
	clog.Error().Msg("boom")

	require.NoError(t, stdoutW.Close())
	require.NoError(t, stderrW.Close())

	stdout, err := io.ReadAll(stdoutR)
	require.NoError(t, err)
	stderr, err := io.ReadAll(stderrR)
	require.NoError(t, err)

	assert.Empty(t, stdout)
	assert.Equal(t, "✘ boom\n", string(stderr))
}
