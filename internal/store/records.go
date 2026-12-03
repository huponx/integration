package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/apperror"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const recCols = `r.id::text, r.connection_id::text, r.workspace_id::text, r.dataset, r.kind, r.external_key, r.payload, r.occurred_at, r.updated_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanRecord(r rowScanner, extra ...any) (*integrationv1.Record, error) {
	var rec integrationv1.Record
	var payload []byte
	var occ, upd time.Time
	dest := append([]any{&rec.Id, &rec.ConnectionId, &rec.WorkspaceId, &rec.Dataset, &rec.Kind, &rec.ExternalKey, &payload, &occ, &upd}, extra...)
	if err := r.Scan(dest...); err != nil {
		return nil, err
	}
	rec.PayloadJson = string(payload)
	rec.OccurredAt, rec.UpdatedAt = timestamppb.New(occ), timestamppb.New(upd)
	return &rec, nil
}

// ListRecords pages through the records of a connection of the user, newest first.
func (s *Store) ListRecords(ctx context.Context, workspaceID, userID string, req *integrationv1.ListRecordsRequest) (*integrationv1.ListRecordsResponse, error) {
	if _, err := s.OwnedConnection(ctx, workspaceID, userID, req.GetConnectionId()); err != nil {
		return nil, err
	}
	size := int(req.GetPageSize())
	if size <= 0 || size > 500 {
		size = 100
	}
	args := []any{req.GetConnectionId()}
	where := []string{"r.connection_id=$1"}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", "$"+itoa(len(args))))
	}
	if k := req.GetKind(); k != "" {
		add("r.kind=?", k)
	}
	if g := req.GetGranularity(); g != "" {
		add("r.payload->>'granularity'=?", g)
	}
	for _, fc := range [][2]string{{req.GetFrom(), "r.occurred_at >= ?"}, {req.GetTo(), "r.occurred_at < ?"}} {
		field, cond := fc[0], fc[1]
		if field == "" {
			continue
		}
		t, err := time.Parse("2006-01-02", field)
		if err != nil {
			return nil, invalid("from/to", "date")
		}
		if strings.Contains(cond, "<") {
			t = t.AddDate(0, 0, 1) // `to` is inclusive
		}
		add(cond, t)
	}
	if tok := req.GetPageToken(); tok != "" {
		raw, err := base64.RawURLEncoding.DecodeString(tok)
		at, id, ok := strings.Cut(string(raw), "|")
		t, terr := time.Parse(time.RFC3339Nano, at)
		if _, uerr := uuid.Parse(id); err != nil || !ok || terr != nil || uerr != nil {
			return nil, apperror.InvalidArgument("bad page token").WithReason(ReasonInvalidPageToken)
		}
		args = append(args, t, id)
		where = append(where, "(r.occurred_at, r.id) < ($"+itoa(len(args)-1)+", $"+itoa(len(args))+"::uuid)")
	}
	args = append(args, size+1)
	rows, err := s.pool.Query(ctx, `SELECT `+recCols+` FROM integration_records r WHERE `+strings.Join(where, " AND ")+
		` ORDER BY r.occurred_at DESC, r.id DESC LIMIT $`+itoa(len(args)), args...)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	resp := &integrationv1.ListRecordsResponse{}
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		resp.Records = append(resp.Records, r)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	if len(resp.Records) > size {
		resp.Records = resp.Records[:size]
		last := resp.Records[size-1]
		resp.NextPageToken = base64.RawURLEncoding.EncodeToString([]byte(last.OccurredAt.AsTime().Format(time.RFC3339Nano) + "|" + last.Id))
	}
	return resp, nil
}

// ListChanges is the change log for a consumer: only the connections that opted in to it, in id order.
func (s *Store) ListChanges(ctx context.Context, consumer string, afterID int64, limit int32) (*integrationv1.ListChangesResponse, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	resp := &integrationv1.ListChangesResponse{}
	rows, err := s.pool.Query(ctx, `SELECT ch.id, ch.connection_id::text, ch.workspace_id::text, ch.kind, ch.record_id::text, ch.op, c.owner_id::text, ch.created_at
		FROM integration_changes ch JOIN integration_connections c ON c.id=ch.connection_id
		WHERE ch.id > $1 AND $2 = ANY(c.consumers) ORDER BY ch.id LIMIT $3`, afterID, consumer, limit)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	for rows.Next() {
		var c integrationv1.Change
		var at time.Time
		if err := rows.Scan(&c.Id, &c.ConnectionId, &c.WorkspaceId, &c.Kind, &c.RecordId, &c.Op, &c.OwnerId, &at); err != nil {
			return nil, wrapDB(err)
		}
		c.CreatedAt = timestamppb.New(at)
		resp.Changes = append(resp.Changes, &c)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	rows.Close()
	err = s.pool.QueryRow(ctx, `SELECT COALESCE((SELECT min(id) FROM integration_changes), (SELECT last_id FROM integration_change_counter)), (SELECT last_id FROM integration_change_counter)`).
		Scan(&resp.MinAvailableId, &resp.MaxAvailableId)
	return resp, wrapDB(err)
}

// GetRecords returns the current state of records, only those of connections that opted in to the consumer. The settings
// the user gave for that consumer travel with the record as `_settings` (the consumer needs them to act).
func (s *Store) GetRecords(ctx context.Context, consumer string, ids []string) ([]*integrationv1.Record, error) {
	var valid []string
	for _, id := range ids {
		if _, err := uuid.Parse(id); err == nil {
			valid = append(valid, id)
		}
	}
	if len(valid) > 500 {
		return nil, invalid("ids", "count")
	}
	rows, err := s.pool.Query(ctx, `SELECT `+recCols+`, c.consumer_settings->$2, p.id, p.name FROM integration_records r JOIN integration_connections c ON c.id=r.connection_id
		JOIN integration_providers p ON p.id=c.provider_id WHERE r.id = ANY($1::uuid[]) AND $2 = ANY(c.consumers)`, valid, consumer)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []*integrationv1.Record
	for rows.Next() {
		var settings []byte
		var providerID, providerName string
		r, err := scanRecord(rows, &settings, &providerID, &providerName)
		if err != nil {
			return nil, wrapDB(err)
		}
		// what the consumer needs besides the record: the settings the user gave for it and the provider it comes from
		var p map[string]any
		if json.Unmarshal([]byte(r.PayloadJson), &p) == nil {
			p["_provider"] = map[string]any{"id": providerID, "name": providerName}
			if len(settings) > 0 && string(settings) != "null" {
				var st any
				if json.Unmarshal(settings, &st) == nil {
					p["_settings"] = st
				}
			}
			b, _ := json.Marshal(p)
			r.PayloadJson = string(b)
		}
		out = append(out, r)
	}
	return out, wrapDB(rows.Err())
}
