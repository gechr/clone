package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGraphQLActivityFilters(t *testing.T) {
	t.Setenv("CLONE_OWNER", "")
	t.Setenv("CLONE_FORGE", "")
	withFakeOwnerLookup(t, "sample")
	recent := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	old := time.Now().Add(-30 * 24 * time.Hour).UTC().Format(time.RFC3339)
	for _, source := range []string{"owner", "starred", "watching"} {
		t.Run(source, func(t *testing.T) {
			args := []string{"--pushed=>2w", "--updated=<1d"}
			if source != "owner" {
				args = append(args, "--"+source)
			}
			var cli CLI
			require.NoError(t, parseArgs(buildParser(&cli), args))
			lister := &graphQLRepoLister{
				query: func(_ context.Context, query string, _ map[string]any, out any) error {
					if strings.Contains(query, "repositoryTopics") {
						return fmt.Errorf("unneeded topic selection")
					}
					if !strings.Contains(query, "pushedAt") ||
						!strings.Contains(query, "updatedAt") {
						return fmt.Errorf("missing activity fields")
					}
					connection := map[string]any{"nodes": []map[string]any{
						{"name": "active", "pushedAt": recent, "updatedAt": recent},
						{"name": "metadata", "pushedAt": old, "updatedAt": recent},
						{"name": "stale", "pushedAt": old, "updatedAt": old},
					}}
					data, err := json.Marshal(map[string]any{
						"repositoryOwner": map[string]any{"repositories": connection},
						"viewer": map[string]any{
							"starredRepositories": connection,
							"watching":            connection,
						},
					})
					if err != nil {
						return err
					}
					return json.Unmarshal(data, out)
				},
			}
			targets, _, err := resolveCloneTargets(t.Context(), &cli, lister)
			require.NoError(t, err)
			require.Len(t, targets, 1)
			require.Equal(t, "metadata", targets[0].Repo)
		})
	}
}

func TestGraphQLTopicSelection(t *testing.T) {
	t.Parallel()
	lister := &graphQLRepoLister{
		query: func(_ context.Context, query string, _ map[string]any, _ any) error {
			require.Equal(t, 1, strings.Count(query, "repositoryTopics(first: 100)"))
			return context.Canceled
		},
	}
	opts := repoListOptions{TopicFilters: [][]string{{"docs"}}}
	_, err := lister.ListOwnerRepos(t.Context(), "sample", opts)
	require.ErrorIs(t, err, context.Canceled)
	_, err = lister.ListViewerRepos(t.Context(), viewerWatching, opts)
	require.ErrorIs(t, err, context.Canceled)
}
