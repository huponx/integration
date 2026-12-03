package store

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/apperror"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Limits.
const (
	MaxValueLen    = 500
	MaxSettings    = 4096
	MaxConsumers   = 10
	MaxConnections = 20 // per user and workspace
)

var consumerRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)

// FormSpec is what the store needs to know of the provider form: its fields and the datasets to schedule.
type FormSpec struct {
	Fields   []FormField
	Datasets []string
}

// FormField is one input of the form.
type FormField struct {
	Key      string
	Secret   bool
	Optional bool
}

// ConnectionIn is a new connection.
type ConnectionIn struct {
	WorkspaceID, OwnerID, ProviderID, Label string
	Values                                  map[string]string
	Consumers                               []string
	SettingsJSON                            string
	Form                                    FormSpec
}

const connCols = `c.id, c.workspace_id, c.owner_id, c.provider_id, p.name, c.label, c.params, c.credentials_sealed IS NOT NULL, c.consumers,
	c.consumer_settings, c.status, c.last_error_reason, c.last_ok_at, c.last_sync_at, c.created_at,
	CASE WHEN c.status = 'action_required' AND c.challenge_expires_at > now() THEN c.challenge_inputs ELSE '[]'::jsonb END,
	CASE WHEN c.status = 'action_required' AND c.challenge_expires_at > now() THEN c.challenge_expires_at END`

const connFrom = ` FROM integration_connections c JOIN integration_providers p ON p.id = c.provider_id`

func scanConn(r pgx.Row) (*integrationv1.Connection, error) {
	var c integrationv1.Connection
	var params, settings, inputs []byte
	var okAt, syncAt, challengeUntil *time.Time
	var created time.Time
	if err := r.Scan(&c.Id, &c.WorkspaceId, &c.OwnerId, &c.ProviderId, &c.ProviderName, &c.Label, &params, &c.HasCredentials, &c.Consumers,
		&settings, &c.Status, &c.LastErrorReason, &okAt, &syncAt, &created, &inputs, &challengeUntil); err != nil {
		return nil, err
	}
	_ = json.Unmarshal(params, &c.Params)
	c.ConsumerSettingsJson = string(settings)
	if okAt != nil {
		c.LastOkAt = timestamppb.New(*okAt)
	}
	if syncAt != nil {
		c.LastSyncAt = timestamppb.New(*syncAt)
	}
	c.CreatedAt = timestamppb.New(created)
	var in []struct {
		Key      string `json:"key"`
		Label    string `json:"label"`
		Secret   bool   `json:"secret"`
		Optional bool   `json:"optional"`
	}
	if json.Unmarshal(inputs, &in) == nil {
		for _, f := range in {
			label := f.Label
			if label == "" {
				label = f.Key
			}
			c.ChallengeInputs = append(c.ChallengeInputs, &integrationv1.ProviderField{Key: f.Key, Label: label, Secret: f.Secret, Optional: f.Optional})
		}
	}
	if challengeUntil != nil {
		c.ChallengeExpiresAt = timestamppb.New(*challengeUntil)
	}
	return &c, nil
}

func (s *Store) checkConsumers(consumers []string, settingsJSON string) (string, error) {
	if len(consumers) > MaxConsumers {
		return "", invalid("consumers", "count")
	}
	set := map[string]bool{}
	for _, c := range consumers {
		if !consumerRe.MatchString(c) {
			return "", invalid("consumers", "name")
		}
		if !s.consumers[c] {
			return "", apperror.InvalidArgument("unknown consumer").WithReason(ReasonConsumerUnknown, "consumer", c)
		}
		set[c] = true
	}
	if settingsJSON == "" {
		settingsJSON = "{}"
	}
	if len(settingsJSON) > MaxSettings {
		return "", invalid("consumerSettings", "size")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(settingsJSON), &obj); err != nil || obj == nil {
		return "", invalid("consumerSettings", "object")
	}
	for k := range obj {
		if !set[k] {
			return "", invalid("consumerSettings", "consumer not selected")
		}
	}
	return settingsJSON, nil
}

func splitValues(form FormSpec, values map[string]string, requireAll bool) (params map[string]string, secrets map[string]string, err error) {
	params, secrets = map[string]string{}, map[string]string{}
	known := map[string]FormField{}
	for _, f := range form.Fields {
		known[f.Key] = f
	}
	for k, v := range values {
		f, ok := known[k]
		if !ok {
			return nil, nil, invalid(k, "unknown field")
		}
		if len(v) > MaxValueLen {
			return nil, nil, invalid(k, "length")
		}
		if f.Secret {
			secrets[k] = v
		} else {
			params[k] = v
		}
	}
	if requireAll {
		for _, f := range form.Fields {
			if f.Optional {
				continue
			}
			if values[f.Key] == "" {
				return nil, nil, invalid(f.Key, "required")
			}
		}
	}
	return params, secrets, nil
}

// CreateConnection links an account. The secret values are sealed before they are written.
func (s *Store) CreateConnection(ctx context.Context, in ConnectionIn) (*integrationv1.Connection, error) {
	if len(in.Label) > 100 {
		return nil, invalid("label", "length")
	}
	settings, err := s.checkConsumers(in.Consumers, in.SettingsJSON)
	if err != nil {
		return nil, err
	}
	params, secrets, err := splitValues(in.Form, in.Values, true)
	if err != nil {
		return nil, err
	}
	id := uuid.NewString()
	var sealed []byte
	if len(secrets) > 0 {
		raw, _ := json.Marshal(secrets)
		if sealed, err = s.sealer.Seal(raw, credentialAAD(in.WorkspaceID, id)); err != nil {
			return nil, apperror.Internal("sealing failed")
		}
	}
	pj, _ := json.Marshal(params)
	if in.Consumers == nil {
		in.Consumers = []string{}
	}
	sort.Strings(in.Consumers)
	var out *integrationv1.Connection
	err = s.tx(ctx, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM integration_connections WHERE workspace_id=$1 AND owner_id=$2`, in.WorkspaceID, in.OwnerID).Scan(&n); err != nil {
			return err
		}
		if n >= MaxConnections {
			return invalid("connections", "too many")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO integration_connections (id, workspace_id, owner_id, provider_id, label, params, credentials_sealed, key_id, consumers, consumer_settings)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb)`, id, in.WorkspaceID, in.OwnerID, in.ProviderID, in.Label, pj, sealed, s.sealer.KeyID(), in.Consumers, settings); err != nil {
			return err
		}
		for _, d := range in.Form.Datasets {
			if _, err := tx.Exec(ctx, `INSERT INTO integration_sync_state (connection_id, dataset, next_sync_at) VALUES ($1,$2,$3)`, id, d, s.now()); err != nil {
				return err
			}
		}
		if err := audit(ctx, tx, id, in.WorkspaceID, in.OwnerID, "connection.created", "provider="+in.ProviderID); err != nil {
			return err
		}
		out, err = scanConn(tx.QueryRow(ctx, `SELECT `+connCols+connFrom+` WHERE c.id=$1`, id))
		return err
	})
	return out, err
}

// OwnedConnection returns a connection of the workspace that the user owns; anything else is not found.
func (s *Store) OwnedConnection(ctx context.Context, workspaceID, userID, id string) (*integrationv1.Connection, error) {
	return ownedConn(ctx, s.pool, workspaceID, userID, id, false)
}

func ownedConn(ctx context.Context, q querier, workspaceID, userID, id string, lock bool) (*integrationv1.Connection, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, apperror.NotFound("connection not found").WithReason(ReasonConnectionNotFound)
	}
	sql := `SELECT ` + connCols + connFrom + ` WHERE c.id=$1 AND c.workspace_id=$2 AND c.owner_id=$3`
	if lock {
		sql += ` FOR UPDATE OF c`
	}
	c, err := scanConn(q.QueryRow(ctx, sql, id, workspaceID, userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apperror.NotFound("connection not found").WithReason(ReasonConnectionNotFound)
	}
	return c, wrapDB(err)
}

// ListConnections returns the connections the user owns in the workspace.
func (s *Store) ListConnections(ctx context.Context, workspaceID, userID string) ([]*integrationv1.Connection, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+connCols+connFrom+` WHERE c.workspace_id=$1 AND c.owner_id=$2 ORDER BY c.created_at`, workspaceID, userID)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []*integrationv1.Connection
	for rows.Next() {
		c, err := scanConn(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		out = append(out, c)
	}
	return out, wrapDB(rows.Err())
}

// ConnectionUpdate is a change of a connection; unset fields stay.
type ConnectionUpdate struct {
	SetLabel        bool
	Label           string
	Values          map[string]string
	SetConsumers    bool
	Consumers       []string
	SetSettings     bool
	SettingsJSON    string
	Action          string // "", pause, resume
	Form            FormSpec
	WorkspaceID, ID string
	UserID          string
}

// UpdateConnection changes a connection of its owner. New credentials replace the secrets sent (the others stay) and
// clear an error: the sync runs again at once.
func (s *Store) UpdateConnection(ctx context.Context, u ConnectionUpdate) (*integrationv1.Connection, error) {
	var out *integrationv1.Connection
	err := s.tx(ctx, func(tx pgx.Tx) error {
		cur, err := ownedConn(ctx, tx, u.WorkspaceID, u.UserID, u.ID, true)
		if err != nil {
			return err
		}
		label := cur.Label
		if u.SetLabel {
			if len(u.Label) > 100 {
				return invalid("label", "length")
			}
			label = u.Label
		}
		consumers, settings := cur.Consumers, cur.ConsumerSettingsJson
		if u.SetConsumers {
			consumers = u.Consumers
			if consumers == nil {
				consumers = []string{}
			}
			if !u.SetSettings {
				settings = "{}"
			}
		}
		if u.SetSettings {
			settings = u.SettingsJSON
		}
		if u.SetConsumers || u.SetSettings {
			if settings, err = s.checkConsumers(consumers, settings); err != nil {
				return err
			}
			sort.Strings(consumers)
		}
		status := cur.Status
		credsChanged := false
		params := cur.Params
		var sealed []byte
		keyID := ""
		if len(u.Values) > 0 {
			np, ns, err := splitValues(u.Form, u.Values, false)
			if err != nil {
				return err
			}
			if params == nil {
				params = map[string]string{}
			}
			for k, v := range np {
				params[k] = v
			}
			if len(ns) > 0 {
				merged, err := s.openSecrets(ctx, tx, u.WorkspaceID, u.ID)
				if err != nil {
					return err
				}
				for k, v := range ns {
					if v != "" {
						merged[k] = v
					}
				}
				raw, _ := json.Marshal(merged)
				if sealed, err = s.sealer.Seal(raw, credentialAAD(u.WorkspaceID, u.ID)); err != nil {
					return apperror.Internal("sealing failed")
				}
				keyID = s.sealer.KeyID()
			}
			credsChanged = true
		}
		now := s.now()
		resume := false
		switch u.Action {
		case "":
		case "pause":
			status = "paused"
		case "resume":
			resume = true
		default:
			return invalid("action", "pause|resume")
		}
		if credsChanged && (status == "error" || status == "action_required") {
			resume = true
		}
		if resume {
			status = "active"
		}
		pj, _ := json.Marshal(params)
		if _, err := tx.Exec(ctx, `UPDATE integration_connections SET label=$2, params=$3, consumers=$4, consumer_settings=$5::jsonb, status=$6,
			credentials_sealed = COALESCE($7, credentials_sealed), key_id = CASE WHEN $7::bytea IS NULL THEN key_id ELSE $8 END,
			fail_count = CASE WHEN $9 THEN 0 ELSE fail_count END, last_error_reason = CASE WHEN $9 THEN '' ELSE last_error_reason END,
			session_sealed = CASE WHEN $10 THEN NULL ELSE session_sealed END, session_expires_at = CASE WHEN $10 THEN NULL ELSE session_expires_at END,
			challenge_sealed = CASE WHEN $10 THEN NULL ELSE challenge_sealed END, challenge_expires_at = CASE WHEN $10 THEN NULL ELSE challenge_expires_at END,
			updated_at=now() WHERE id=$1`, u.ID, label, pj, consumers, settings, status, sealed, keyID, resume, credsChanged); err != nil {
			return err
		}
		if resume || credsChanged {
			if _, err := tx.Exec(ctx, `UPDATE integration_sync_state SET next_sync_at=$2, lease_until=NULL WHERE connection_id=$1`, u.ID, now); err != nil {
				return err
			}
		}
		detail := ""
		switch {
		case credsChanged:
			detail = "credentials"
		case u.Action != "":
			detail = u.Action
		}
		if err := audit(ctx, tx, u.ID, u.WorkspaceID, u.UserID, "connection.updated", detail); err != nil {
			return err
		}
		out, err = scanConn(tx.QueryRow(ctx, `SELECT `+connCols+connFrom+` WHERE c.id=$1`, u.ID))
		return err
	})
	return out, err
}

// DeleteConnection removes the connection with its credentials, records, changes and schedule.
func (s *Store) DeleteConnection(ctx context.Context, workspaceID, userID, id string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		if _, err := ownedConn(ctx, tx, workspaceID, userID, id, true); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM integration_changes WHERE connection_id=$1`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM integration_connections WHERE id=$1`, id); err != nil {
			return err
		}
		return audit(ctx, tx, id, workspaceID, userID, "connection.deleted", "")
	})
}

// RequestSync schedules every dataset now. Rate limited per connection.
func (s *Store) RequestSync(ctx context.Context, workspaceID, userID, id string, minGap time.Duration) (*integrationv1.Connection, error) {
	var out *integrationv1.Connection
	err := s.tx(ctx, func(tx pgx.Tx) error {
		cur, err := ownedConn(ctx, tx, workspaceID, userID, id, true)
		if err != nil {
			return err
		}
		switch cur.Status {
		case "paused":
			return apperror.FailedPrecondition("the connection is paused").WithReason(ReasonPaused)
		case "error":
			return apperror.FailedPrecondition("update the credentials first").WithReason(ReasonNeedsCredentials)
		}
		now := s.now()
		var last *time.Time
		if err := tx.QueryRow(ctx, `SELECT last_manual_sync_at FROM integration_connections WHERE id=$1`, id).Scan(&last); err != nil {
			return err
		}
		if last != nil && now.Sub(*last) < minGap {
			wait := int((minGap - now.Sub(*last)).Seconds()) + 1
			return apperror.Wrap(codes.ResourceExhausted, "sync was asked a moment ago", nil).WithReason(ReasonSyncTooSoon, "retry_after_seconds", itoa(wait))
		}
		if _, err := tx.Exec(ctx, `UPDATE integration_connections SET last_manual_sync_at=$2, status='active', updated_at=now() WHERE id=$1`, id, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE integration_sync_state SET next_sync_at=$2, lease_until=NULL WHERE connection_id=$1`, id, now); err != nil {
			return err
		}
		if err := audit(ctx, tx, id, workspaceID, userID, "sync.requested", ""); err != nil {
			return err
		}
		out, err = scanConn(tx.QueryRow(ctx, `SELECT `+connCols+connFrom+` WHERE c.id=$1`, id))
		return err
	})
	return out, err
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// openSecrets decrypts the credentials of a connection. They never leave the service.
func (s *Store) openSecrets(ctx context.Context, q querier, workspaceID, id string) (map[string]string, error) {
	var sealed []byte
	if err := q.QueryRow(ctx, `SELECT credentials_sealed FROM integration_connections WHERE id=$1`, id).Scan(&sealed); err != nil {
		return nil, wrapDB(err)
	}
	out := map[string]string{}
	if len(sealed) == 0 {
		return out, nil
	}
	raw, err := s.sealer.Open(sealed, credentialAAD(workspaceID, id))
	if err != nil {
		return nil, apperror.Internal("the credentials cannot be opened")
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, apperror.Internal("the credentials cannot be read")
	}
	return out, nil
}

func audit(ctx context.Context, q querier, connID, workspaceID, actor, action, detail string) error {
	var a, c, w any
	if _, err := uuid.Parse(actor); err == nil {
		a = actor
	}
	if _, err := uuid.Parse(connID); err == nil {
		c = connID
	}
	if _, err := uuid.Parse(workspaceID); err == nil {
		w = workspaceID
	}
	_, err := q.Exec(ctx, `INSERT INTO integration_audit (connection_id, workspace_id, actor_id, action, detail) VALUES ($1,$2,$3,$4,$5)`, c, w, a, action, detail)
	return err
}
