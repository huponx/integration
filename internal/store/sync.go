package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
)

// Claim is one dataset of one connection that is due, leased to the caller.
type Claim struct {
	ConnectionID string
	Dataset      string
	Cursor       json.RawMessage
}

// SyncConn is what a worker needs to run a connection. Secrets stay in memory only.
type SyncConn struct {
	ID, WorkspaceID, OwnerID, ProviderID string
	Values                               map[string]string // params + opened credentials
	Session                              map[string]string // the session kept after a challenge was answered (nil when none or expired)
	NeedsReseal                          bool
}

// RecordIn is a normalized record to store.
type RecordIn struct {
	Dataset     string
	Kind        string
	ExternalKey string
	Payload     map[string]any
	OccurredAt  time.Time
	// KeepFirst: payload fields that keep the value of the record already stored (the dataset says which)
	KeepFirst []string
}

// keepFirst puts the stored value back into payload for each field of keep that the stored payload has.
func keepFirst(payload, stored map[string]any, keep []string) {
	for _, f := range keep {
		if v, ok := stored[f]; ok {
			payload[f] = v
		}
	}
}

// Failure is the outcome of a failed run.
type Failure struct {
	Reason    string
	Retryable bool
	// MaxPerDay: after that many failures in a UTC day the connection waits for the next day.
	MaxPerDay int
}

// EnsureSyncState makes the schedule match the datasets of the enabled providers: a row for every connection and dataset
// of the spec, none for a dataset the spec dropped.
func (s *Store) EnsureSyncState(ctx context.Context, providerID string, datasets []string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO integration_sync_state (connection_id, dataset, next_sync_at)
			SELECT c.id, d, $3 FROM integration_connections c, unnest($2::text[]) d WHERE c.provider_id=$1 ON CONFLICT DO NOTHING`, providerID, datasets, s.now()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM integration_sync_state st USING integration_connections c
			WHERE c.id=st.connection_id AND c.provider_id=$1 AND NOT (st.dataset = ANY($2::text[]))`, providerID, datasets)
		return err
	})
}

// ClaimDue leases the datasets that are due (active connections of enabled providers). Two workers never get the same row.
// workspaceID limits the claim to one workspace (tests that share a database with a running service); empty claims everything.
func (s *Store) ClaimDue(ctx context.Context, limit int, lease time.Duration, workspaceID string) ([]Claim, error) {
	now := s.now()
	rows, err := s.pool.Query(ctx, `UPDATE integration_sync_state st SET lease_until=$2 FROM (
			SELECT x.connection_id, x.dataset FROM integration_sync_state x
			JOIN integration_connections c ON c.id=x.connection_id JOIN integration_providers p ON p.id=c.provider_id
			WHERE x.next_sync_at <= $1 AND (x.lease_until IS NULL OR x.lease_until < $1) AND c.status='active' AND p.enabled
				AND ($4 = '' OR c.workspace_id::text = $4)
			ORDER BY x.next_sync_at LIMIT $3 FOR UPDATE OF x SKIP LOCKED) due
		WHERE st.connection_id=due.connection_id AND st.dataset=due.dataset RETURNING st.connection_id::text, st.dataset, st.cursor`, now, now.Add(lease), limit, workspaceID)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []Claim
	for rows.Next() {
		var c Claim
		if err := rows.Scan(&c.ConnectionID, &c.Dataset, &c.Cursor); err != nil {
			return nil, wrapDB(err)
		}
		out = append(out, c)
	}
	return out, wrapDB(rows.Err())
}

// LoadForSync opens the credentials of a connection and merges them with its parameters.
func (s *Store) LoadForSync(ctx context.Context, id string) (SyncConn, error) {
	var c SyncConn
	var params, sealed []byte
	var sessionSealed []byte
	var sessionUntil *time.Time
	err := s.pool.QueryRow(ctx, `SELECT id::text, workspace_id::text, owner_id::text, provider_id, params, credentials_sealed, session_sealed, session_expires_at
		FROM integration_connections WHERE id=$1`, id).
		Scan(&c.ID, &c.WorkspaceID, &c.OwnerID, &c.ProviderID, &params, &sealed, &sessionSealed, &sessionUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, err
	}
	if err != nil {
		return c, wrapDB(err)
	}
	c.Values = map[string]string{}
	_ = json.Unmarshal(params, &c.Values)
	if len(sealed) > 0 {
		raw, err := s.sealer.Open(sealed, credentialAAD(c.WorkspaceID, c.ID))
		if err != nil {
			return c, errors.New("the credentials cannot be opened") // never wraps the cause: it may name a key
		}
		secrets := map[string]string{}
		if err := json.Unmarshal(raw, &secrets); err != nil {
			return c, errors.New("the credentials cannot be read")
		}
		for k, v := range secrets {
			c.Values[k] = v
		}
		c.NeedsReseal = s.sealer.NeedsReseal(sealed)
	}
	if len(sessionSealed) > 0 && sessionUntil != nil && sessionUntil.After(s.now()) {
		if raw, err := s.sealer.Open(sessionSealed, credentialAAD(c.WorkspaceID, c.ID)+"|session"); err == nil {
			sess := map[string]string{}
			if json.Unmarshal(raw, &sess) == nil && len(sess) > 0 {
				c.Session = sess
			}
		}
	}
	return c, nil
}

// Reseal seals the credentials of a connection with the current key.
func (s *Store) Reseal(ctx context.Context, c SyncConn, secretKeys map[string]bool) error {
	secrets := map[string]string{}
	for k, v := range c.Values {
		if secretKeys[k] {
			secrets[k] = v
		}
	}
	raw, _ := json.Marshal(secrets)
	sealed, err := s.sealer.Seal(raw, credentialAAD(c.WorkspaceID, c.ID))
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, `UPDATE integration_connections SET credentials_sealed=$2, key_id=$3 WHERE id=$1`, c.ID, sealed, s.sealer.KeyID())
	return wrapDB(err)
}

func hashPayload(p map[string]any) string {
	b, _ := json.Marshal(p) // map keys are sorted: the same content, the same hash
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// CompleteDataset stores the records of a run in one transaction (a change is logged only for a new record or a changed
// payload), schedules the next run and clears the failures of the connection. It returns how many records changed.
func (s *Store) CompleteDataset(ctx context.Context, c SyncConn, cl Claim, recs []RecordIn, next time.Time, cursor json.RawMessage) (int, error) {
	changed := 0
	err := s.tx(ctx, func(tx pgx.Tx) error {
		for _, r := range recs {
			if len(r.KeepFirst) > 0 {
				var raw []byte
				var at time.Time
				err := tx.QueryRow(ctx, `SELECT payload, occurred_at FROM integration_records WHERE connection_id=$1 AND dataset=$2 AND external_key=$3`,
					c.ID, r.Dataset, r.ExternalKey).Scan(&raw, &at)
				if err == nil {
					var stored map[string]any
					if json.Unmarshal(raw, &stored) == nil {
						keepFirst(r.Payload, stored, r.KeepFirst)
						for _, f := range r.KeepFirst {
							if f == "issuedOn" {
								r.OccurredAt = at // the record is about its issue date
							}
						}
					}
				} else if !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			}
			p, _ := json.Marshal(r.Payload)
			var id string
			err := tx.QueryRow(ctx, `INSERT INTO integration_records (connection_id, workspace_id, dataset, kind, external_key, payload, payload_hash, occurred_at)
				VALUES ($1,$2,$3,$4,$5,$6::jsonb,$7,$8)
				ON CONFLICT (connection_id, dataset, external_key) DO UPDATE SET payload=EXCLUDED.payload, payload_hash=EXCLUDED.payload_hash,
					occurred_at=EXCLUDED.occurred_at, kind=EXCLUDED.kind, updated_at=now()
				WHERE integration_records.payload_hash <> EXCLUDED.payload_hash RETURNING id::text`,
				c.ID, c.WorkspaceID, r.Dataset, r.Kind, r.ExternalKey, p, hashPayload(r.Payload), r.OccurredAt).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				continue // same content: nothing changed
			}
			if err != nil {
				return err
			}
			var cid int64
			if err := tx.QueryRow(ctx, `INSERT INTO integration_changes (connection_id, workspace_id, kind, record_id, op) VALUES ($1,$2,$3,$4,'upsert') RETURNING id`,
				c.ID, c.WorkspaceID, r.Kind, id).Scan(&cid); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE integration_change_counter SET last_id = GREATEST(last_id, $1)`, cid); err != nil {
				return err
			}
			changed++
		}
		if len(cursor) == 0 {
			cursor = json.RawMessage(`{}`)
		}
		if _, err := tx.Exec(ctx, `UPDATE integration_sync_state SET next_sync_at=$3, cursor=$4::jsonb, lease_until=NULL, last_run_at=$5 WHERE connection_id=$1 AND dataset=$2`,
			c.ID, cl.Dataset, next, cursor, s.now()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE integration_connections SET last_ok_at=$2, last_sync_at=$2, fail_count=0, last_error_reason='', updated_at=now() WHERE id=$1`, c.ID, s.now())
		return err
	})
	return changed, err
}

// StatusChange says what FailConnection did to the status of a connection. Changed is true only when the connection
// went TO error or action_required from another status: the one moment the owner is told (a connection that stays in
// error is not a change). It carries names and codes only, never a credential or a response.
type StatusChange struct {
	Changed                            bool
	ConnectionID, WorkspaceID, OwnerID string
	ProviderID, ProviderName, Label    string
	Status                             string // the new status
	Reason                             string // auth_failed | action_required stop the connection; anything else backs off
}

// FailConnection records a failed run of the datasets: a refused login stops the sync until the user acts, anything
// else backs off exponentially with jitter and gives up for the day after MaxPerDay failures. It returns whether the
// status changed to one that needs the user (see StatusChange).
func (s *Store) FailConnection(ctx context.Context, c SyncConn, datasets []string, f Failure) (StatusChange, error) {
	var sc StatusChange
	err := s.tx(ctx, func(tx pgx.Tx) error {
		sc = StatusChange{}
		var n, dayN int
		var day *time.Time
		var prev string
		var ch StatusChange
		if err := tx.QueryRow(ctx, `SELECT c.fail_count, c.fail_day, c.fail_day_count, c.status, c.workspace_id::text, c.owner_id::text, c.provider_id, p.name, c.label
			FROM integration_connections c JOIN integration_providers p ON p.id = c.provider_id WHERE c.id=$1 FOR UPDATE OF c`, c.ID).
			Scan(&n, &day, &dayN, &prev, &ch.WorkspaceID, &ch.OwnerID, &ch.ProviderID, &ch.ProviderName, &ch.Label); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil // deleted meanwhile
			}
			return err
		}
		now := s.now()
		today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		if day == nil || !day.Equal(today) {
			dayN = 0
		}
		dayN++
		n++
		status := "active"
		switch f.Reason {
		case "auth_failed":
			status = "error"
		case "action_required":
			status = "action_required"
		}
		next := now.Add(Backoff(n))
		if dayN >= f.MaxPerDay {
			next = today.AddDate(0, 0, 1).Add(time.Duration(rand.Int64N(int64(30 * time.Minute))))
		}
		if _, err := tx.Exec(ctx, `UPDATE integration_connections SET status=$2, fail_count=$3, fail_day=$4, fail_day_count=$5, last_error_reason=$6, last_sync_at=$7, updated_at=now() WHERE id=$1`,
			c.ID, status, n, today, dayN, f.Reason, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE integration_sync_state SET next_sync_at=$3, lease_until=NULL WHERE connection_id=$1 AND dataset = ANY($2::text[])`, c.ID, datasets, next); err != nil {
			return err
		}
		if err := audit(ctx, tx, c.ID, c.WorkspaceID, "", "sync.failed", f.Reason); err != nil {
			return err
		}
		if status != prev && (status == "error" || status == "action_required") {
			ch.Changed, ch.ConnectionID, ch.Status, ch.Reason = true, c.ID, status, f.Reason
			sc = ch
		}
		return nil
	})
	if err != nil {
		return StatusChange{}, err
	}
	return sc, nil
}

// Backoff is the wait after the n-th failure in a row: 1m, 2m, 4m... at most 6h, plus up to 20% of jitter.
func Backoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	d := time.Minute
	for i := 1; i < n && d < 6*time.Hour; i++ {
		d *= 2
	}
	if d > 6*time.Hour {
		d = 6 * time.Hour
	}
	return d + time.Duration(rand.Int64N(int64(d)/5+1))
}

// ReleaseLease frees the datasets of a run that was cut short (shutdown).
func (s *Store) ReleaseLease(ctx context.Context, connectionID string, datasets []string) {
	_, _ = s.pool.Exec(ctx, `UPDATE integration_sync_state SET lease_until=NULL WHERE connection_id=$1 AND dataset = ANY($2::text[])`, connectionID, datasets)
}

// PurgeAudit deletes the audit rows older than the retention, a batch at a time so the table is not locked for long.
func (s *Store) PurgeAudit(ctx context.Context, olderThan time.Duration) (int64, error) {
	var total int64
	for {
		tag, err := s.pool.Exec(ctx, `DELETE FROM integration_audit WHERE id IN (
			SELECT id FROM integration_audit WHERE created_at < $1 ORDER BY id LIMIT $2)`, s.now().Add(-olderThan), auditPurgeBatch)
		if err != nil {
			return total, wrapDB(err)
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < auditPurgeBatch {
			return total, nil
		}
	}
}

// auditPurgeBatch is how many rows one DELETE of PurgeAudit removes.
const auditPurgeBatch = 1000

// PurgeChanges deletes the changes older than the retention; the counter keeps the highest id.
func (s *Store) PurgeChanges(ctx context.Context, olderThan time.Duration) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM integration_changes WHERE created_at < $1`, s.now().Add(-olderThan))
	return tag.RowsAffected(), wrapDB(err)
}
