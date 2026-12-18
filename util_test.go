package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFormatCommandDryContractsHome(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	require.NoError(t, err)

	args := []string{"-C", filepath.Join(home, "code/repo"), "fetch"}

	require.Equal(
		t,
		"/opt/homebrew/bin/git -C ~/code/repo fetch",
		formatCommand("/opt/homebrew/bin/git", args, true),
	)
	require.Equal(
		t,
		"/opt/homebrew/bin/git -C "+filepath.Join(home, "code/repo")+" fetch",
		formatCommand("/opt/homebrew/bin/git", args, false),
	)
}

func TestParseRangeFilter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want rangeFilter
	}{
		{name: "bare N means at least N", in: "5", want: rangeFilter{min: 5}},
		{name: "gte", in: ">=5", want: rangeFilter{min: 5}},
		{name: "gt converts to min+1", in: ">5", want: rangeFilter{min: 6}},
		{name: "lte", in: "<=5", want: rangeFilter{max: new(5)}},
		{name: "lt converts to max-1", in: "<5", want: rangeFilter{max: new(4)}},
		{name: "equals", in: "=5", want: rangeFilter{min: 5, max: new(5)}},
		{name: "dotdot range", in: "5..50", want: rangeFilter{min: 5, max: new(50)}},
		{name: "dash range", in: "5-50", want: rangeFilter{min: 5, max: new(50)}},
		{name: "zero lower bound", in: "0..10", want: rangeFilter{min: 0, max: new(10)}},
		{name: "whitespace trimmed", in: "  >=5  ", want: rangeFilter{min: 5}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseRangeFilter(test.in)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

func TestParseRangeFilterRejectsInvalid(t *testing.T) {
	t.Parallel()

	inputs := []string{
		"",
		"abc",
		">abc",
		">=",
		"-5",
		"5-2",
		"5..2",
		"<0",
		"..5",
		"5..",
	}
	for _, in := range inputs {
		_, err := parseRangeFilter(in)
		require.Error(t, err, "parseRangeFilter(%q) should fail", in)
	}
}

func TestRangeFilterMatches(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		filter rangeFilter
		checks map[int]bool
	}{
		{
			name:   "zero value matches everything",
			filter: rangeFilter{},
			checks: map[int]bool{0: true, 5: true, 1000: true},
		},
		{
			name:   "min only",
			filter: rangeFilter{min: 5},
			checks: map[int]bool{4: false, 5: true, 100: true},
		},
		{
			name:   "max only",
			filter: rangeFilter{max: new(5)},
			checks: map[int]bool{0: true, 5: true, 6: false},
		},
		{
			name:   "inclusive range",
			filter: rangeFilter{min: 5, max: new(10)},
			checks: map[int]bool{4: false, 5: true, 10: true, 11: false},
		},
		{
			name:   "exact",
			filter: rangeFilter{min: 7, max: new(7)},
			checks: map[int]bool{6: false, 7: true, 8: false},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			for n, want := range test.checks {
				require.Equalf(
					t,
					want,
					test.filter.matches(n),
					"matches(%d) = %v, want %v",
					n,
					test.filter.matches(n),
					want,
				)
			}
		})
	}
}

func TestFormatCommand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		bin  string
		args []string
		want string
	}{
		{name: "no args", bin: "git", want: "git"},
		{name: "simple args", bin: "git", args: []string{"status"}, want: "git status"},
		{
			name: "quotes spaces",
			bin:  "git",
			args: []string{"-C", "/tmp/my repo", "fetch"},
			want: "git -C '/tmp/my repo' fetch",
		},
		{
			name: "quotes single quotes",
			bin:  "echo",
			args: []string{"it's"},
			want: `echo 'it'"'"'s'`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, test.want, formatCommand(test.bin, test.args, false))
		})
	}
}

func TestRunCommandInDir(t *testing.T) {
	t.Parallel()

	t.Run("success", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, runCommandInDir(context.Background(), "", "true", nil))
	})

	t.Run("failure surfaces stderr", func(t *testing.T) {
		t.Parallel()

		err := runCommandInDir(
			context.Background(),
			"",
			"sh",
			[]string{"-c", "echo boom >&2; exit 1"},
		)
		require.EqualError(t, err, "boom")
	})

	t.Run("runs in dir", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "marker"), []byte("x"), 0o600))
		// `ls marker` succeeds only if cwd is dir.
		require.NoError(t, runCommandInDir(context.Background(), dir, "ls", []string{"marker"}))
	})
}

func TestDetectVCS(t *testing.T) {
	t.Parallel()

	t.Run("jj wins over git for colocated repos", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755))
		require.NoError(t, os.Mkdir(filepath.Join(dir, ".jj"), 0o755))
		require.Equal(t, vcsJJ, detectVCS(dir, vcsGit))
	})

	t.Run("plain git", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, ".git"), 0o755))
		require.Equal(t, vcsGit, detectVCS(dir, vcsJJ))
	})

	t.Run("plain jj", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		require.NoError(t, os.Mkdir(filepath.Join(dir, ".jj"), 0o755))
		require.Equal(t, vcsJJ, detectVCS(dir, vcsGit))
	})

	t.Run("neither marker falls back", func(t *testing.T) {
		t.Parallel()

		require.Equal(t, vcsGit, detectVCS(t.TempDir(), vcsGit))
		require.Equal(t, vcsJJ, detectVCS(t.TempDir(), vcsJJ))
	})
}
