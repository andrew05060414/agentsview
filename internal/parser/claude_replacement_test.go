package parser

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeProjectReplacementReadsOnlyRoots(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	writeSourceFile(t, filepath.Join(root, "first", "unrelated.jsonl"), "{}")
	target := filepath.Join(other, "second", "moved.jsonl")
	writeSourceFile(t, target, "{}")
	p := &claudeProvider{sources: newClaudeSourceSet([]string{root, other})}
	var reads []string
	ctx := withStreamingDirectoryReader(t.Context(), func(ctx context.Context, dir string, yield func(os.DirEntry) error) error {
		reads = append(reads, dir)
		return streamDirectoryEntriesDirect(ctx, dir, yield)
	})
	path, ok, err := p.ProjectTranscriptReplacement(ctx, "moved")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, target, path)
	assert.ElementsMatch(t, []string{root, other}, reads)
	_, ok, err = p.ProjectTranscriptReplacement(ctx, "agent-sub")
	require.NoError(t, err)
	assert.False(t, ok)
	blocked := withStreamingDirectoryReader(ctx, func(context.Context, string, func(os.DirEntry) error) error { return os.ErrPermission })
	_, _, err = p.ProjectTranscriptReplacement(blocked, "gone")
	require.ErrorIs(t, err, os.ErrPermission)
}
