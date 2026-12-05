package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// ResetWorkspace deletes every connection of the workspace, and with it the sync state, the records, the usage alerts and
// the sealed credentials that live in the same rows, and the change log of the workspace. It is for a personal workspace
// that starts again (the workspace service decides that). The providers, the audit trail and the counters, which belong
// to no workspace, stay. A sync that is running writes records of a connection that is gone: its insert fails on the
// foreign key and rolls back. One transaction; running it again on an empty workspace changes nothing.
//
// It returns the owners of the connections it deleted, so that the service can tell their devices.
func (s *Store) ResetWorkspace(ctx context.Context, workspaceID string) ([]string, error) {
	var owners []string
	err := s.tx(ctx, func(tx pgx.Tx) error {
		owners = nil
		rows, err := tx.Query(ctx, `DELETE FROM integration_connections WHERE workspace_id = $1::uuid RETURNING owner_id::text`, workspaceID)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for rows.Next() {
			var o string
			if err := rows.Scan(&o); err != nil {
				rows.Close()
				return err
			}
			if !seen[o] {
				seen[o] = true
				owners = append(owners, o)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM integration_changes WHERE workspace_id = $1::uuid`, workspaceID)
		return err
	})
	return owners, err
}
