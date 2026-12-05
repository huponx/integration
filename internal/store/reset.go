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

// DeleteWorkspace removes everything the service keeps for a workspace that is being deleted: what ResetWorkspace
// deletes, and the audit rows of the workspace (the workspace is gone, nobody can read them any more). Idempotent, one
// transaction. It returns the owners of the connections it deleted.
func (s *Store) DeleteWorkspace(ctx context.Context, workspaceID string) ([]string, error) {
	owners, err := s.ResetWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	_, err = s.pool.Exec(ctx, `DELETE FROM integration_audit WHERE workspace_id = $1::uuid`, workspaceID)
	return owners, err
}

// PurgeUser deletes the data of a deleted account, at most batch connections per call. Per column:
//   - integration_connections.owner_id: the connection is the personal data of the owner (a login to a provider), so it
//     is deleted with its sealed credentials, sync state, records and changes, as DeleteConnection does;
//   - integration_audit.actor_id: the row stays (it tells what happened to a connection) but loses the user (NULL).
//
// done is true when nothing of the user is left.
func (s *Store) PurgeUser(ctx context.Context, userID string, batch int) (deleted int, done bool, err error) {
	err = s.tx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text, workspace_id::text FROM integration_connections WHERE owner_id = $1::uuid LIMIT $2`, userID, batch)
		if err != nil {
			return err
		}
		type conn struct{ id, ws string }
		var cs []conn
		for rows.Next() {
			var c conn
			if err := rows.Scan(&c.id, &c.ws); err != nil {
				rows.Close()
				return err
			}
			cs = append(cs, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, c := range cs {
			if _, err := tx.Exec(ctx, `DELETE FROM integration_changes WHERE connection_id = $1`, c.id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM integration_connections WHERE id = $1`, c.id); err != nil {
				return err
			}
			if err := audit(ctx, tx, c.id, c.ws, "", "connection.deleted", "owner deleted"); err != nil {
				return err
			}
		}
		deleted = len(cs)
		if deleted == batch {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE integration_audit SET actor_id = NULL WHERE actor_id = $1::uuid`, userID); err != nil {
			return err
		}
		done = true
		return nil
	})
	return deleted, done, err
}
