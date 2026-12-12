package parser

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Alma stores conversations in a shared SQLite database (chat_threads.db).
// It runs as a multi-session container provider backed by
// MultiSessionContainerSourceSet so full scans read the container once while
// watcher events narrow via per-thread change tokens to modified threads only.
func newAlmaProviderFactory(def AgentDef) ProviderFactory {
	return NewMultiSessionProviderFactory(
		def,
		almaProviderCapabilities(),
		func(cfg ProviderConfig) multiSessionContainerSourceSet {
			return NewMultiSessionContainerSourceSet(
				AgentAlma,
				cfg.Roots,
				WithContainerDiscovery(almaDiscoverContainers),
				WithStreamingSourceDiscovery(almaDiscoverEach),
				WithWatchRoots(almaWatchRoots),
				WithChangedPathClassifier(almaClassifyPath),
				WithMemberLookup(almaFindMember),
				WithContextFingerprint(almaFingerprintSource),
				WithContainerParseOutcome(almaParseContainerOutcome),
				WithMemberParseOutcome(almaParseMemberOutcome),
				WithMemberPresence(almaMemberPresent),
				WithBatchMemberPresence(almaBatchMemberPresence),
				WithMemberChangeTokens(almaMemberChangeTokens, almaStoredMemberToken),
			)
		},
	)
}

func almaProviderCapabilities() Capabilities {
	srcCaps := multiSessionContainerSourceCapabilities(
		CapabilitySupported,
		CapabilitySupported,
	)
	srcCaps.ExcludedSessions = CapabilitySupported
	return Capabilities{
		Source: srcCaps,
		Content: ContentCapabilities{
			FirstMessage:         CapabilitySupported,
			SessionName:          CapabilitySupported,
			Cwd:                  CapabilitySupported,
			Relationships:        CapabilitySupported,
			Thinking:             CapabilitySupported,
			ToolCalls:            CapabilitySupported,
			ToolResults:          CapabilitySupported,
			PerMessageTokenUsage: CapabilitySupported,
			Model:                CapabilitySupported,
		},
		Sync: ProviderSyncSemantics{
			UnchangedResults: UnchangedResultMTimeAndHash,
		},
	}
}

func almaDBPath(root string) string {
	if root == "" {
		return ""
	}
	path := filepath.Join(root, AlmaDBName)
	if !IsRegularFile(path) {
		return ""
	}
	return path
}

func almaDiscoverContainers(root string) []string {
	if dbPath := almaDBPath(root); dbPath != "" {
		return []string{dbPath}
	}
	return nil
}

func almaDiscoverEach(
	ctx context.Context, root string, yield func(multiSessionMatch) error,
) error {
	dbPath := almaDBPath(root)
	if dbPath == "" {
		return nil
	}
	dbMtimeNS := almaContainerMtimeNS(dbPath)
	conn, err := OpenAlmaDB(dbPath)
	if err != nil {
		return err
	}
	defer conn.Close()

	return ForEachAlmaThreadMeta(ctx, conn, dbPath, dbMtimeNS, func(meta AlmaThreadMeta) error {
		return yield(multiSessionMatch{
			Path:             meta.VirtualPath,
			Container:        dbPath,
			MemberID:         meta.RawID,
			DiscoveryMTimeNS: meta.MTimeNS,
		})
	})
}

func almaWatchRoots(roots []string) []WatchRoot {
	out := make([]WatchRoot, 0, len(roots))
	for _, root := range roots {
		out = append(out, WatchRoot{
			Path:         root,
			Recursive:    false,
			IncludeGlobs: []string{AlmaDBName, AlmaDBName + "-*"},
			DebounceKey:  string(AgentAlma) + ":db:" + root,
		})
	}
	return out
}

// almaClassifyPath maps a stored or changed path to its database container
// and thread ID. Rejecting bare "-shm" events prevents read-only queries
// from re-triggering watcher scans.
func almaClassifyPath(
	root, path string, allowMissing bool,
) (multiSessionMatch, bool) {
	return classifySQLiteContainerPath(
		root, path, AlmaDBName, allowMissing, true, parseAlmaVirtualPath,
	)
}

func parseAlmaVirtualPath(path string) (string, string, bool) {
	container, member, ok := ParseVirtualSourcePathForBase(path, AlmaDBName)
	if !ok || strings.ContainsAny(member, `/\`) {
		return "", "", false
	}
	return container, member, true
}

func almaFindMember(
	ctx context.Context, root, rawID string,
) (multiSessionMatch, bool) {
	if root == "" || !IsValidSessionID(rawID) {
		return multiSessionMatch{}, false
	}
	dbPath := almaDBPath(root)
	if dbPath == "" {
		return multiSessionMatch{}, false
	}
	conn, err := OpenAlmaDB(dbPath)
	if err != nil {
		return multiSessionMatch{}, false
	}
	defer conn.Close()

	meta, ok, err := queryAlmaThreadMeta(
		ctx, conn, dbPath, rawID, almaContainerMtimeNS(dbPath),
	)
	if err != nil || !ok {
		return multiSessionMatch{}, false
	}
	return multiSessionMatch{
		Path:             meta.VirtualPath,
		Container:        dbPath,
		MemberID:         meta.RawID,
		DiscoveryMTimeNS: meta.MTimeNS,
	}, true
}

func almaMemberPresent(ctx context.Context, src multiSessionSource) bool {
	if src.MemberID == "" {
		return IsRegularFile(src.Container)
	}
	if !IsRegularFile(src.Container) {
		return false
	}
	conn, err := OpenAlmaDB(src.Container)
	if err != nil {
		// Fail closed so a transient open error does not tombstone sessions.
		return true
	}
	defer conn.Close()

	_, ok, err := queryAlmaThreadMeta(
		ctx, conn, src.Container, src.MemberID, almaContainerMtimeNS(src.Container),
	)
	if err != nil {
		return true
	}
	return ok
}

func almaBatchMemberPresence(
	ctx context.Context, container multiSessionSource, members []multiSessionSource,
) map[string]bool {
	out := make(map[string]bool, len(members))
	if !IsRegularFile(container.Container) {
		return out
	}
	conn, err := OpenAlmaDB(container.Container)
	if err != nil {
		// Fail closed so transient open errors never tombstone sessions.
		for _, m := range members {
			out[m.Path] = true
		}
		return out
	}
	defer conn.Close()

	ids := make([]string, 0, len(members))
	for _, m := range members {
		if m.MemberID != "" {
			ids = append(ids, m.MemberID)
		}
	}
	presentIDs, err := queryAlmaPresentThreadIDs(ctx, conn, ids)
	if err != nil {
		for _, m := range members {
			out[m.Path] = true
		}
		return out
	}
	for _, m := range members {
		if m.MemberID == "" {
			out[m.Path] = true
			continue
		}
		out[m.Path] = presentIDs[m.MemberID]
	}
	return out
}

func almaMemberChangeTokens(
	ctx context.Context, src multiSessionSource,
	yield func(multiSessionMemberToken) error,
) error {
	if !IsRegularFile(src.Container) {
		return nil
	}
	conn, err := OpenAlmaDB(src.Container)
	if err != nil {
		return err
	}
	defer conn.Close()

	return ForEachAlmaThreadMeta(
		ctx, conn, src.Container, almaContainerMtimeNS(src.Container),
		func(meta AlmaThreadMeta) error {
			return yield(multiSessionMemberToken{
				Path:     meta.VirtualPath,
				MemberID: meta.RawID,
				Token:    meta.Token,
			})
		},
	)
}

func almaStoredMemberToken(storedHash string) (string, bool) {
	if storedHash == "" {
		return "", false
	}
	return storedHash, true
}

func almaContainerMtimeNS(dbPath string) int64 {
	if mtime, err := sqliteDBCompositeMtime(dbPath, sqliteDBJournalSuffixes); err == nil {
		return mtime
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return 0
	}
	return info.ModTime().UnixNano()
}

func almaFingerprintSource(
	ctx context.Context, src multiSessionSource,
) (SourceFingerprint, error) {
	if err := ctx.Err(); err != nil {
		return SourceFingerprint{}, err
	}
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return SourceFingerprint{}, nil
		}
		return SourceFingerprint{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}

	if src.MemberID != "" {
		conn, err := OpenAlmaDB(src.Container)
		if err != nil {
			return SourceFingerprint{}, err
		}
		defer conn.Close()

		meta, ok, err := queryAlmaThreadMeta(
			ctx, conn, src.Container, src.MemberID, almaContainerMtimeNS(src.Container),
		)
		if err != nil {
			return SourceFingerprint{}, err
		}
		if !ok {
			// Thread was deleted or switched to incognito; empty fingerprint lets
			// sync run Parse and tombstone the removed session cleanly.
			return SourceFingerprint{}, nil
		}
		return SourceFingerprint{
			Size:    info.Size(),
			MTimeNS: meta.MTimeNS,
			Hash:    meta.Token,
		}, nil
	}

	hash, err := hashSQLiteContainerWithWAL(ctx, src.Container)
	if err != nil {
		return SourceFingerprint{}, err
	}
	return SourceFingerprint{
		Size:    info.Size(),
		MTimeNS: almaContainerMtimeNS(src.Container),
		Hash:    hash,
	}, nil
}

func hashSQLiteContainerWithWAL(ctx context.Context, dbPath string) (string, error) {
	h := sha256.New()
	if err := hashFileInto(ctx, h, dbPath); err != nil {
		return "", err
	}
	walPath := dbPath + "-wal"
	if sqliteWALHasFrames(walPath) {
		if err := hashFileInto(ctx, h, walPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashFileInto(ctx context.Context, dst io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	buf := make([]byte, 64*1024)
	for i := 0; ; i++ {
		if err := contextErrEvery(ctx, i); err != nil {
			return err
		}
		n, err := f.Read(buf)
		if n > 0 {
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func almaParseContainerOutcome(
	ctx context.Context, src multiSessionSource, req ParseRequest,
) (ParseOutcome, error) {
	results, excludedIDs, err := parseAlmaDatabaseWithExclusions(ctx, src.Container, req.Machine)
	if err != nil {
		if _, ok := errors.AsType[AlmaUnsupportedSchemaError](err); ok {
			return ParseOutcome{
				SkipReason:        SkipUnsupportedSource,
				ResultSetComplete: true,
			}, nil
		}
		return ParseOutcome{}, err
	}
	if len(results) == 0 && len(excludedIDs) == 0 {
		return ParseOutcome{
			SkipReason:        SkipNoSession,
			ResultSetComplete: true,
		}, nil
	}
	outResults := make([]ParseResultOutcome, len(results))
	for i := range results {
		outResults[i] = ParseResultOutcome{
			Result:      results[i],
			DataVersion: DataVersionCurrent,
		}
	}
	return ParseOutcome{
		Results:            outResults,
		ExcludedSessionIDs: excludedIDs,
		ResultSetComplete:  true,
		ForceReplace:       true,
	}, nil
}

func almaParseMemberOutcome(
	ctx context.Context, src multiSessionSource, req ParseRequest,
) (ParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return ParseOutcome{}, err
	}
	info, err := os.Stat(src.Container)
	if err != nil {
		if os.IsNotExist(err) {
			return ParseOutcome{
				SkipReason:        SkipNoSession,
				ResultSetComplete: true,
			}, nil
		}
		return ParseOutcome{}, fmt.Errorf("stat %s: %w", src.Container, err)
	}
	conn, err := OpenAlmaDB(src.Container)
	if err != nil {
		return ParseOutcome{}, err
	}
	defer conn.Close()

	res, excluded, err := parseAlmaThreadFromDB(
		ctx, conn, src.Container, src.MemberID, req.Machine,
		info, almaContainerMtimeNS(src.Container),
	)
	if err != nil {
		if _, ok := errors.AsType[AlmaUnsupportedSchemaError](err); ok {
			return ParseOutcome{
				SkipReason:        SkipUnsupportedSource,
				ResultSetComplete: true,
			}, nil
		}
		return ParseOutcome{}, err
	}
	if excluded {
		return ParseOutcome{
			ExcludedSessionIDs: []string{almaIDPrefix + src.MemberID},
			ResultSetComplete:  true,
			ForceReplace:       true,
		}, nil
	}
	if res == nil {
		return ParseOutcome{
			SkipReason:        SkipNoSession,
			ResultSetComplete: true,
		}, nil
	}
	return ParseOutcome{
		Results: []ParseResultOutcome{{
			Result:      *res,
			DataVersion: DataVersionCurrent,
		}},
		ResultSetComplete: true,
		ForceReplace:      true,
	}, nil
}
