package db

import (
	"context"
	"encoding/json/v2"
)

// MatchesStoredTranscript checks the last duplicate tie-break with one primary
// key seek. This is a ranking hint, never a substitute for content verification.
func (db *DB) MatchesStoredTranscript(ctx context.Context, id, path string, size, mtime int64) bool {
	var one int
	return db.getReader().QueryRow(ctx, `SELECT 1 FROM sessions WHERE id=? AND source_missing_at IS NULL
 AND file_path=? AND file_size=? AND file_mtime=? AND data_version>=?`, id, path, size, mtime, CurrentDataVersion()).Scan(&one) == nil
}

// TranscriptFile is one observed physical copy, including losing duplicates.
// The parser checkpoint remains the only owner of the committed read offset.
type TranscriptFile struct{ Agent, Identity, Path string }

// RememberTranscriptFiles records a bounded discovery page. Hints never
// advance a cursor, mark a file fresh or become local ownership evidence.
func (db *DB) RememberTranscriptFiles(ctx context.Context, files []TranscriptFile) error {
	if len(files) == 0 {
		return nil
	}
	data, err := json.Marshal(files)
	if err != nil {
		return err
	}
	_, err = db.getWriter().ExecContext(ctx, `INSERT OR IGNORE INTO local_transcript_files(agent,identity,file_path)
 SELECT value->>'Agent',value->>'Identity',value->>'Path' FROM json_each(?)`, string(data))
	return err
}

func (db *DB) ForgetTranscriptFile(ctx context.Context, file TranscriptFile) error {
	_, err := db.getWriter().ExecContext(ctx, `DELETE FROM local_transcript_files WHERE agent=? AND identity=? AND file_path=?`, file.Agent, file.Identity, file.Path)
	return err
}

// TranscriptCopies caps stale hints and pathological duplicate sets. A miss
// (including a truncated result) falls back to the provider's live lookup.
func (db *DB) TranscriptCopies(ctx context.Context, agent, identity string) ([]string, error) {
	rows, err := db.getReader().Query(ctx, `SELECT file_path FROM local_transcript_files WHERE agent=? AND identity=? LIMIT 32`, agent, identity)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}
