package sync

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// Index observed copies before duplicate ranking. Hints are independent of
// commit/coverage: even a partial scan can suggest a file to stat, but never
// prove absence. Bound the staging buffer like the discovery spool.
type transcriptInventory struct {
	page   []db.TranscriptFile
	failed bool
}

func (inv *transcriptInventory) observe(ctx context.Context, e *Engine, c reconciliationCandidate) {
	if inv.failed || e.ephemeral || e.pathRewriter != nil || (c.Provider != parser.AgentClaude && c.Provider != parser.AgentCodex) {
		return
	}
	if c.Identity != reconciliationReplacementIdentity(c.Provider, c.Path) {
		return
	}
	inv.page = append(inv.page, db.TranscriptFile{Agent: string(c.Provider), Identity: c.Identity, Path: c.Path})
	if len(inv.page) == reconciliationPageSize {
		inv.flush(ctx, e)
	}
}

func (inv *transcriptInventory) flush(ctx context.Context, e *Engine) {
	if len(inv.page) == 0 {
		return
	}
	if err := e.db.RememberTranscriptFiles(ctx, inv.page); err != nil {
		inv.failed = true
		log.Printf("sync: transcript hints unavailable: %v", err)
	}
	inv.page = inv.page[:0]
}

type projectReplacementFinder interface {
	ProjectTranscriptReplacement(context.Context, string) (string, bool, error)
}

// A positive hit can only withhold a tombstone. Never trust a stale path,
// a path outside the current provider configuration, or an index miss.
func (e *Engine) transcriptReplacement(ctx context.Context, provider parser.Provider, agent parser.AgentType, id, old string) (found, handled bool, err error) {
	if agent != parser.AgentClaude && agent != parser.AgentCodex {
		return false, false, nil
	}
	if !e.ephemeral {
		paths, readErr := e.db.TranscriptCopies(ctx, string(agent), id)
		if readErr == nil {
			for _, path := range paths {
				if ctx.Err() != nil {
					return false, true, ctx.Err()
				}
				if path == old || reconciliationReplacementIdentity(agent, path) != id {
					continue
				}
				if !e.currentTranscriptCopy(agent, path, id) {
					continue
				}
				info, statErr := os.Lstat(path)
				if statErr == nil && info.Mode().IsRegular() {
					return true, true, nil
				}
				if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
					return false, true, statErr
				}
				_ = e.db.ForgetTranscriptFile(ctx, db.TranscriptFile{Agent: string(agent), Identity: id, Path: path})
			}
		}
	}
	finder, ok := provider.(projectReplacementFinder)
	if !ok {
		return false, false, nil
	}
	path, supported, err := finder.ProjectTranscriptReplacement(ctx, id)
	if err == nil && path != "" && !e.ephemeral {
		_ = e.db.RememberTranscriptFiles(ctx, []db.TranscriptFile{{Agent: string(agent), Identity: id, Path: path}})
	}
	return path != "", supported, err
}

func (e *Engine) currentTranscriptCopy(agent parser.AgentType, path, id string) bool {
	for _, root := range e.sources().agentDirs[agent] {
		if isRemoteReconciliationRoot(root) {
			continue
		}
		if agent == parser.AgentCodex {
			if _, uuid, ok := parser.CodexSessionPathInfo(root, path); !ok || uuid == "" || parser.CodexSourceKey(agent, uuid) != id {
				continue
			}
		} else {
			rel, err := filepath.Rel(root, path)
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			parts := strings.Split(rel, string(filepath.Separator))
			if strings.HasPrefix(id, "agent-") {
				if len(parts) < 4 || parts[2] != "subagents" {
					continue
				}
			} else if len(parts) != 2 {
				return false
			}
		}
		// A previously real subtree may now be a symlink. Streaming discovery
		// doesn't follow nested links, so let it decide uncertain cases.
		for dir := filepath.Dir(path); !sameReconciliationDir(dir, root); dir = filepath.Dir(dir) {
			info, err := os.Lstat(dir)
			if err != nil || !info.IsDir() || dir == filepath.Dir(dir) {
				return false
			}
		}
		return true
	}
	return false
}

func sameReconciliationDir(dir, root string) bool {
	return canonicalReconciliationPath(dir) == canonicalReconciliationPath(root)
}
