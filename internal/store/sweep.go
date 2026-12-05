package store

import (
	"context"
	"fmt"
	"strings"
)

// WorkspaceIDs returns up to limit distinct workspace ids (uuid text, ascending) after the id `after` that any
// integration table holds rows for. The tables are found in the catalog (every integration_ table with a uuid column
// workspace_id), so a table added later is covered without touching this file. It is the list of the orphan sweep: the
// ids the workspace service no longer knows are what DeleteWorkspace removes.
func (s *Store) WorkspaceIDs(ctx context.Context, after string, limit int) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT table_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND column_name = 'workspace_id' AND data_type = 'uuid'
		AND table_name LIKE 'integration\_%' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	var parts []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return nil, err
		}
		parts = append(parts, fmt.Sprintf(`SELECT workspace_id::text AS id FROM %s WHERE workspace_id::text > $1`, pgIdent(t)))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, nil
	}
	rows, err = s.pool.Query(ctx, `SELECT DISTINCT id FROM (`+strings.Join(parts, " UNION ALL ")+`) w WHERE id IS NOT NULL ORDER BY id LIMIT $2`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// pgIdent quotes a table name read from the catalog.
func pgIdent(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
