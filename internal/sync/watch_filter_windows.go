package sync

import (
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
)

// readStream calls this only for pure writes. Keep lifecycle, mixed and
// overflow events intact. Decide only for explicitly owned directories:
// a recursive ancestor or an unknown co-owner can require extra sidecars.
func windowsWriteFilter(roots []WatchRoot) func(string) bool {
	indexOnly := antigravityIndexWriteFilter(roots)
	homes := make(map[string]bool)
	var trees []string
	for i, r := range roots {
		if !r.Exists || len(r.Scopes) == 0 {
			continue
		}
		dir := strings.ToLower(filepath.Clean(r.Path))
		agent := parser.AgentType(r.Scopes[0].Agent)
		if agent != parser.AgentCodex && agent != parser.AgentClaude {
			continue
		}
		eligible := true
		for _, s := range r.Scopes {
			if s.Agent != string(agent) || s.SyncDir == "" || (r.Recursive && !strings.EqualFold(filepath.Clean(s.SyncDir), dir)) {
				eligible = false
				break
			}
		}
		for j, other := range roots {
			if i == j {
				continue
			}
			otherDir := strings.ToLower(filepath.Clean(other.Path))
			if dir == otherDir || other.Recursive && samePathOrDescendant(dir, otherDir) ||
				r.Recursive && samePathOrDescendant(otherDir, dir) {
				eligible = false
				break
			}
		}
		if !eligible {
			continue
		}
		if r.Recursive {
			trees = append(trees, dir)
		} else if agent == parser.AgentCodex {
			homes[dir] = true
		}
	}
	if indexOnly == nil && len(homes) == 0 && len(trees) == 0 {
		return nil
	}
	return func(path string) bool {
		if indexOnly != nil && indexOnly(path) {
			return true
		}
		// A Codex home normally has recursive child roots. Direct children
		// alone are metadata writes, never descendants of those roots.
		path = strings.ToLower(filepath.Clean(path))
		name := filepath.Base(path)
		// Raw capture also watches tool-results, including arbitrary extensions.
		if strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst") ||
			strings.HasSuffix(name, ".meta.json") || strings.Contains(path, `\tool-results\`) ||
			strings.HasSuffix(name, "-wal") || strings.HasSuffix(name, "-shm") ||
			strings.HasSuffix(name, ".db") || strings.HasSuffix(name, ".sqlite") {
			return false
		}
		if homes[filepath.Dir(path)] {
			return true
		}
		for _, dir := range trees {
			if path != dir && samePathOrDescendant(path, dir) {
				return true
			}
		}
		return false
	}
}
