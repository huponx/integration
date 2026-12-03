package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/apperror"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ProviderRow is a provider as stored.
type ProviderRow struct {
	ID            string
	Name          string
	Enabled       bool
	Spec          []byte
	SpecVersion   int32
	TestedVersion int32
	UpdatedAt     time.Time
}

const providerCols = `id, name, enabled, spec, spec_version, tested_version, updated_at`

func scanProvider(r pgx.Row) (ProviderRow, error) {
	var p ProviderRow
	err := r.Scan(&p.ID, &p.Name, &p.Enabled, &p.Spec, &p.SpecVersion, &p.TestedVersion, &p.UpdatedAt)
	return p, err
}

// Providers lists the providers; enabledOnly hides the others.
func (s *Store) Providers(ctx context.Context, enabledOnly bool) ([]ProviderRow, error) {
	q := `SELECT ` + providerCols + ` FROM integration_providers`
	if enabledOnly {
		q += ` WHERE enabled`
	}
	rows, err := s.pool.Query(ctx, q+` ORDER BY name`)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []ProviderRow
	for rows.Next() {
		p, err := scanProvider(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		out = append(out, p)
	}
	return out, wrapDB(rows.Err())
}

// Provider returns one provider.
func (s *Store) Provider(ctx context.Context, id string) (ProviderRow, error) {
	p, err := scanProvider(s.pool.QueryRow(ctx, `SELECT `+providerCols+` FROM integration_providers WHERE id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, apperror.NotFound("provider not found").WithReason(ReasonProviderNotFound)
	}
	return p, wrapDB(err)
}

// History returns the versions of the spec, newest first.
func (s *Store) History(ctx context.Context, id string) ([]*integrationv1.ProviderVersion, error) {
	rows, err := s.pool.Query(ctx, `SELECT spec_version, spec, COALESCE(changed_by::text,''), changed_at FROM integration_provider_spec_history
		WHERE provider_id=$1 ORDER BY spec_version DESC LIMIT 50`, id)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []*integrationv1.ProviderVersion
	for rows.Next() {
		var v integrationv1.ProviderVersion
		var spec []byte
		var at time.Time
		if err := rows.Scan(&v.SpecVersion, &spec, &v.ChangedBy, &at); err != nil {
			return nil, wrapDB(err)
		}
		v.SpecJson, v.ChangedAt = string(spec), timestamppb.New(at)
		out = append(out, &v)
	}
	return out, wrapDB(rows.Err())
}

// PutProvider creates or replaces a provider. The caller validated the spec. A changed spec raises spec_version and is
// kept in the history; enabling needs the current spec_version to have passed a test.
func (s *Store) PutProvider(ctx context.Context, actor, id, name string, enabled bool, spec []byte) (ProviderRow, error) {
	var out ProviderRow
	var by any
	if _, err := uuid.Parse(actor); err == nil {
		by = actor
	}
	err := s.tx(ctx, func(tx pgx.Tx) error {
		cur, err := scanProvider(tx.QueryRow(ctx, `SELECT `+providerCols+` FROM integration_providers WHERE id=$1 FOR UPDATE`, id))
		exists := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		version, tested := int32(1), int32(0)
		changed := true
		if exists {
			version, tested = cur.SpecVersion, cur.TestedVersion
			if err := tx.QueryRow(ctx, `SELECT spec <> $1::jsonb FROM integration_providers WHERE id=$2`, spec, id).Scan(&changed); err != nil {
				return err
			}
			if changed {
				version++
			}
		}
		if enabled && tested != version {
			return apperror.FailedPrecondition("the spec must pass a test before the provider is enabled").
				WithReason(ReasonProviderNotTested, "spec_version", strconv.Itoa(int(version)))
		}
		if exists {
			_, err = tx.Exec(ctx, `UPDATE integration_providers SET name=$2, enabled=$3, spec=$4::jsonb, spec_version=$5, updated_by=$6, updated_at=now() WHERE id=$1`,
				id, name, enabled, spec, version, by)
		} else {
			_, err = tx.Exec(ctx, `INSERT INTO integration_providers (id, name, enabled, spec, spec_version, updated_by) VALUES ($1,$2,$3,$4::jsonb,$5,$6)`,
				id, name, enabled, spec, version, by)
		}
		if err != nil {
			return err
		}
		if changed {
			if _, err := tx.Exec(ctx, `INSERT INTO integration_provider_spec_history (provider_id, spec_version, spec, changed_by) VALUES ($1,$2,$3::jsonb,$4)`,
				id, version, spec, by); err != nil {
				return err
			}
		}
		out, err = scanProvider(tx.QueryRow(ctx, `SELECT `+providerCols+` FROM integration_providers WHERE id=$1`, id))
		return err
	})
	return out, err
}

// MarkTested records that the stored spec (equal to spec) passed a test with a real login.
func (s *Store) MarkTested(ctx context.Context, id string, spec []byte) (bool, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE integration_providers SET tested_version=spec_version WHERE id=$1 AND spec=$2::jsonb`, id, spec)
	return tag.RowsAffected() > 0, wrapDB(err)
}

// SeedProvider adds a provider that does not exist yet, disabled (an administrator tests and enables it).
func (s *Store) SeedProvider(ctx context.Context, id, name string, spec any) error {
	raw, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO integration_providers (id, name, enabled, spec) VALUES ($1,$2,false,$3::jsonb) ON CONFLICT DO NOTHING`, id, name, raw)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO integration_provider_spec_history (provider_id, spec_version, spec) VALUES ($1,1,$2::jsonb)`, id, raw)
		return err
	})
}
