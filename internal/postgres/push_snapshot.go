package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// loadPushSnapshot closes its SQLite transaction before the first network
// write for this session. The enumeration row is only a candidate.
func (s *Sync) loadPushSnapshot(ctx context.Context, id string) (*db.SessionMirrorSnapshot, error) {
	if b := s.chronicleBatch; b != nil {
		if snapshot := b.snapshots[id]; snapshot != nil {
			return snapshot, nil
		}
		return nil, errChronicleInvalid
	}
	snapshot, err := s.local.LoadSessionMirrorSnapshot(ctx, id)
	if err != nil {
		return nil, err
	}
	if snapshot == nil {
		return nil, fmt.Errorf("session %q disappeared during push", id)
	}
	if !db.ProjectMatchesPushScope(snapshot.Session.Project, s.projects, s.excludeProjects) {
		return nil, fmt.Errorf("session %q moved outside push scope", id)
	}
	return snapshot, nil
}

// Rebuild the persisted boundary fingerprint from the rows actually sent.
// Keep the batched candidate encoding so existing checkpoints still resume.
func (s *Sync) snapshotFingerprint(snapshot *db.SessionMirrorSnapshot, total *db.SessionUsageTotal, usageFP, markerID, parent string) (string, error) {
	sess := snapshot.Session
	fp := pushLocalMessageFingerprint{ToolCallFP: snapshot.ToolCallFingerprint, UsageEventFP: usageFP, CommitLinks: snapshot.CommitLinks, ImageText: snapshot.ImageText}
	var content, roles, flags, dialogue, tokens, results, system strings.Builder
	for i, m := range snapshot.Messages {
		n := int64(m.ContentLength)
		fp.Sum += n
		if i == 0 || n < fp.Min {
			fp.Min = n
		}
		if i == 0 || n > fp.Max {
			fp.Max = n
		}
		row := db.MessageComparisonRow(m, pgPushTimestampFingerprintText)
		content.WriteString(row.ContentHash)
		roles.WriteString(row.RoleTime)
		flags.WriteString(row.Flags)
		dialogue.WriteString(row.Dialogue)
		tokens.WriteString(row.Token)
		results.WriteString(row.ToolResults)
		if m.IsSystem {
			if system.Len() > 0 {
				system.WriteByte(',')
			}
			system.WriteString(strconv.Itoa(m.Ordinal))
		}
		fp.ToolCallCount += len(m.ToolCalls)
		for _, call := range m.ToolCalls {
			fp.ToolCallSum += int64(call.ResultContentLength)
		}
	}
	fp.ContentHashFP, fp.RoleTimeFP, fp.FlagsFP = content.String(), roles.String(), flags.String()
	fp.DialogueFP, fp.TokenFP, fp.ToolResultFP, fp.SystemFP = dialogue.String(), tokens.String(), results.String(), system.String()
	var err error
	fp.SessionTotalFP, err = db.SessionUsageTotalFingerprint(total)
	if err != nil {
		return "", err
	}
	fp.PlanUsageFP, err = snapshotPlanFingerprint(snapshot.PlanUsage)
	if err != nil {
		return "", err
	}
	dep, err := hashLocalDependencyPayload(fp, snapshot.Findings, snapshot.Pins)
	if err != nil {
		return "", err
	}
	return s.mirrorFingerprint(sess, usageFP, markerID, dep, parent), nil
}

func (s *Sync) mirrorFingerprint(sess db.Session, usageFP, markerID, dep, parent string) string {
	return sessionPushFingerprint(sess, db.MirroredSessionMachine(sess, s.machine), s.archiveID, usageFP, markerID,
		dep+"\x00external-parent:"+parent+"\x00source-database-generation:"+s.databaseGeneration+"\x00archive-content:"+string(s.local.ArchiveContent()))
}

// Match db.PlanUsageFingerprints, including NULL versus an empty value.
func snapshotPlanFingerprint(p *db.SessionPlanUsage) (string, error) {
	if p == nil {
		return "", nil
	}
	values, err := db.SessionPlanUsageValues(p)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%t|%t|%t|%d|", p.HasPlanUsage, p.Final, p.HasCoverage, p.UncapturedTurns)
	for _, idx := range []int{1, 2, 3, 6, 7, 9, 10, 11, 13} {
		value, ok := values[idx].(string)
		if idx == 6 {
			value, ok = stringValue(p.Credits), p.Credits != nil
		}
		fmt.Fprintf(&b, "%t:%d:%s|", ok, len(value), value)
	}
	for _, pct := range []*float64{p.WeeklyPercent, p.FiveHourPercent} {
		var n float64
		if pct != nil {
			n = *pct
		}
		fmt.Fprintf(&b, "%t:%s|", pct != nil, strconv.FormatFloat(n, 'g', -1, 64))
	}
	return b.String(), nil
}

func snapshotUsageFingerprint(events []db.UsageEvent) string {
	records := make([]string, 0, len(events))
	for _, e := range events {
		var ordinal, cost sql.NullInt64
		if e.MessageOrdinal != nil {
			ordinal = sql.NullInt64{Valid: true, Int64: int64(*e.MessageOrdinal)}
		}
		if e.Cost != nil {
			cost = sql.NullInt64{Valid: true, Int64: e.Cost.Microdollars}
		}
		records = append(records, usageFingerprintRecord(ordinal, sanitizePG(e.Source), sanitizePG(e.Model), sanitizePG(e.ProviderID), e.InputTokens, e.OutputTokens, e.CacheCreationInputTokens, e.CacheReadInputTokens, e.ReasoningTokens, cost, sanitizePG(e.CostStatus), sanitizePG(e.CostSource), pgUsageEventTimestampFingerprintText(e.OccurredAt), sanitizePG(e.DedupKey)))
	}
	slices.Sort(records)
	return strings.Join(records, "")
}

func snapshotReplyAnchors(snapshot *db.SessionMirrorSnapshot) []db.LegacyVSCodeReplyAnchor {
	agent := snapshot.Session.Agent
	if agent != "vscode-copilot" && agent != "positron" {
		return nil
	}
	var anchors []db.LegacyVSCodeReplyAnchor
	for i, reply := range snapshot.Messages {
		if i == 0 || reply.Role != "assistant" || reply.IsSystem || reply.Timestamp == "" {
			continue
		}
		prompt := snapshot.Messages[i-1]
		if prompt.Role == "user" && !prompt.IsSystem && prompt.Content != "" && prompt.Ordinal+1 == reply.Ordinal && prompt.Timestamp == reply.Timestamp {
			anchors = append(anchors, db.LegacyVSCodeReplyAnchor{Ordinal: reply.Ordinal, Prompt: prompt.Content, Timestamp: reply.Timestamp, SourceUUID: reply.SourceUUID, Agent: agent})
		}
	}
	return anchors
}
