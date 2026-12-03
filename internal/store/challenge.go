package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/huponx/gocommon/apperror"
	"github.com/jackc/pgx/v5"
)

// ReasonNoChallenge: the connection is not waiting for a code (or the time to answer is over).
const ReasonNoChallenge = "no_challenge"

// MaxChallengeAttempts is how many codes may be refused before the challenge is dropped (the provider is not a place to guess at).
const MaxChallengeAttempts = 3

// ChallengeRow is a login that asked for a code, as kept.
type ChallengeRow struct {
	Step      int
	State     map[string]string
	ExpiresAt time.Time
	Attempts  int
}

// SaveChallenge keeps the state of a login that asked for a code (sealed) and what the user is asked to type.
func (s *Store) SaveChallenge(ctx context.Context, c SyncConn, step int, state map[string]string, inputsJSON []byte, ttl time.Duration) error {
	raw, _ := json.Marshal(state)
	sealed, err := s.sealer.Seal(raw, credentialAAD(c.WorkspaceID, c.ID)+"|challenge")
	if err != nil {
		return err
	}
	if len(inputsJSON) == 0 {
		inputsJSON = []byte("[]")
	}
	_, err = s.pool.Exec(ctx, `UPDATE integration_connections SET challenge_sealed=$2, challenge_step=$3, challenge_inputs=$4::jsonb, challenge_expires_at=$5, challenge_attempts=0 WHERE id=$1`,
		c.ID, sealed, step, inputsJSON, s.now().Add(ttl))
	return wrapDB(err)
}

// LoadChallenge returns the challenge of a connection of the user; none, or one whose time is over, is no_challenge.
func (s *Store) LoadChallenge(ctx context.Context, workspaceID, userID, id string) (ChallengeRow, error) {
	var row ChallengeRow
	var sealed []byte
	var step *int
	var until *time.Time
	var status string
	err := s.pool.QueryRow(ctx, `SELECT status, challenge_sealed, challenge_step, challenge_expires_at, challenge_attempts FROM integration_connections
		WHERE id=$1 AND workspace_id=$2 AND owner_id=$3`, id, workspaceID, userID).Scan(&status, &sealed, &step, &until, &row.Attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, apperror.NotFound("connection not found").WithReason(ReasonConnectionNotFound)
	}
	if err != nil {
		return row, wrapDB(err)
	}
	none := apperror.FailedPrecondition("the connection is not waiting for a code").WithReason(ReasonNoChallenge)
	if status != "action_required" || len(sealed) == 0 || step == nil || until == nil || !until.After(s.now()) {
		return row, none
	}
	raw, err := s.sealer.Open(sealed, credentialAAD(workspaceID, id)+"|challenge")
	if err != nil {
		return row, none
	}
	row.State = map[string]string{}
	if json.Unmarshal(raw, &row.State) != nil {
		return row, none
	}
	row.Step, row.ExpiresAt = *step, *until
	return row, nil
}

// RefuseChallengeAttempt counts a refused code; after MaxChallengeAttempts the challenge is dropped (the user syncs again to get a new one).
func (s *Store) RefuseChallengeAttempt(ctx context.Context, id string) (int, error) {
	var attempts int
	err := s.pool.QueryRow(ctx, `UPDATE integration_connections SET challenge_attempts = challenge_attempts + 1 WHERE id=$1 RETURNING challenge_attempts`, id).Scan(&attempts)
	if err != nil {
		return 0, wrapDB(err)
	}
	if attempts >= MaxChallengeAttempts {
		_, err = s.pool.Exec(ctx, `UPDATE integration_connections SET challenge_sealed=NULL, challenge_expires_at=NULL WHERE id=$1`, id)
	}
	return MaxChallengeAttempts - attempts, wrapDB(err)
}

// CompleteResume ends a challenge that was answered: the session of the account is kept (sealed) so the worker does not
// log in again, the connection is active, and every dataset is due now.
func (s *Store) CompleteResume(ctx context.Context, c SyncConn, session map[string]string, ttl time.Duration) error {
	raw, _ := json.Marshal(session)
	sealed, err := s.sealer.Seal(raw, credentialAAD(c.WorkspaceID, c.ID)+"|session")
	if err != nil {
		return err
	}
	now := s.now()
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE integration_connections SET status='active', fail_count=0, fail_day_count=0, last_error_reason='', challenge_sealed=NULL, challenge_expires_at=NULL,
			challenge_attempts=0, session_sealed=$2, session_expires_at=$3, updated_at=now() WHERE id=$1`, c.ID, sealed, now.Add(ttl)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE integration_sync_state SET next_sync_at=$2, lease_until=NULL WHERE connection_id=$1`, c.ID, now); err != nil {
			return err
		}
		return audit(ctx, tx, c.ID, c.WorkspaceID, c.OwnerID, "connection.resumed", "")
	})
}

// ClearSession forgets the session of a connection (the provider refused it: the next run logs in again).
func (s *Store) ClearSession(ctx context.Context, id string) {
	_, _ = s.pool.Exec(ctx, `UPDATE integration_connections SET session_sealed=NULL, session_expires_at=NULL WHERE id=$1`, id)
}
