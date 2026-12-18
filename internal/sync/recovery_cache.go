package sync

import (
	"context"
	"strings"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// Only narrow a lost-event reset for file providers with known dependencies.
// Resolve every scope first: a shared DB, an unknown owner or failed plan
// needs the original global recovery. All affected files still force parse.
func (e *Engine) clearRecoveryCaches(ctx context.Context, plans []providerReconciliationPlan, full bool) {
	affected := map[parser.AgentType][]string{}
	for _, plan := range plans {
		if plan.err != nil {
			full = true
			break
		}
		if len(plan.plan.Scopes) == 0 {
			continue
		}
		if plan.agent != parser.AgentClaude && plan.agent != parser.AgentCodex {
			full = true
			break
		}
		for _, scope := range plan.plan.Scopes {
			if len(scope.TraversalRoots) == 0 {
				full = true
			}
			for _, root := range scope.TraversalRoots {
				if root == "" || isRemoteReconciliationRoot(root) {
					full = true
				} else {
					affected[plan.agent] = append(affected[plan.agent], root)
				}
			}
		}
		if len(affected[plan.agent]) == 0 {
			full = true
		}
	}
	if full || len(affected) == 0 || e.pathRewriter != nil {
		e.clearWatcherOverflowCaches(ctx)
		return
	}
	// Only keep unambiguous, provider-qualified entries. Legacy keys without
	// a namespace may refer to a changed file even in a shared directory.
	covered := func(agent parser.AgentType, path string) bool {
		// Codex homes share title indexes and fork parents across roots.
		if agent == parser.AgentCodex {
			return len(affected[agent]) > 0
		}
		for _, root := range affected[agent] {
			if samePathOrDescendant(path, root) {
				return true
			}
		}
		return false
	}
	discard := func(key string) bool {
		path, suffix := SplitProviderSkipCachePath(key)
		agent, _, _ := strings.Cut(strings.TrimPrefix(suffix, db.ProviderAgentSkipMarker), "?")
		return agent == "" || strings.Count(key, db.ProviderAgentSkipMarker) != 1 || covered(parser.AgentType(agent), path)
	}
	e.skipMu.Lock()
	for key := range e.skipCache {
		if discard(key) {
			delete(e.skipCache, key)
			delete(e.skipFingerprints, key)
			e.skipCacheDirty = true
		}
	}
	e.skipHashKeys, _ = normalizeSourceHashSkipCache(e.skipCache, e.skipFingerprints)
	e.skipMu.Unlock()
	e.failures.RemoveMatching(discard)
	e.persistSkipCache(ctx)
	e.verifiedSourceMu.Lock()
	// Reject any in-flight promotion but retain other providers' prior trust.
	e.verifiedSourceEpoch++
	for key := range e.verifiedSources {
		if covered(key.agent, key.path) {
			delete(e.verifiedSources, key)
		}
	}
	e.verifiedSourceMu.Unlock()
	if len(affected[parser.AgentCodex]) > 0 {
		e.unresolvedCodexForks.clear()
		parser.EvictAllCodexSessionIndexes()
	}
}
