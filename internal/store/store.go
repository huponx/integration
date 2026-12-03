// Package store is the PostgreSQL access of the integration service and the home of its rules. The schema lives in the
// db-migration repository (integration_* tables, V78). The store seals and opens the credentials (gocommon/sealer, the
// owner of the connection is the additional data) and is the only place that sees them; it returns the protobuf
// messages of integration.v1 and apperror errors with stable reasons.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/sealer"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The stable reasons of the errors of integration. A client translates by reason (the message is the English fallback).
const (
	// ReasonInvalidField: a field is missing or out of range. Params: field, rule.
	ReasonInvalidField = "invalid_field"
	// ReasonConflict: a write met the same row another one just wrote.
	ReasonConflict = "conflict"
	// ReasonInvalidPageToken: the page token is not one this list gave.
	ReasonInvalidPageToken = "invalid_page_token"

	ReasonProviderNotFound = "provider_not_found"
	// ReasonProviderDisabled: the provider is not open to new connections.
	ReasonProviderDisabled = "provider_disabled"
	// ReasonProviderNotTested: a provider is enabled only with a spec that passed a test. Params: spec_version.
	ReasonProviderNotTested = "provider_not_tested"
	// ReasonSpecInvalid: the spec does not validate. Params: detail.
	ReasonSpecInvalid = "spec_invalid"

	ReasonConnectionNotFound = "connection_not_found"
	// ReasonConsumerUnknown: no app of that name reads records. Params: consumer.
	ReasonConsumerUnknown = "consumer_unknown"
	// ReasonSyncTooSoon: a manual sync was asked a moment ago. Params: retry_after_seconds.
	ReasonSyncTooSoon = "sync_too_soon"
	// ReasonNeedsCredentials: the last login was refused: update the credentials first.
	ReasonNeedsCredentials = "connection_needs_credentials"
	// ReasonPaused: the connection is paused.
	ReasonPaused = "connection_paused"
)

// Store wraps the pool.
type Store struct {
	pool      *pgxpool.Pool
	sealer    *sealer.Sealer
	now       func() time.Time
	consumers map[string]bool
}

// New connects and pings.
func New(ctx context.Context, url string, s *sealer.Sealer) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	return NewFromPool(pool, s), nil
}

// NewFromPool wraps an existing pool (tests).
func NewFromPool(pool *pgxpool.Pool, s *sealer.Sealer) *Store {
	return &Store{pool: pool, sealer: s, now: time.Now, consumers: map[string]bool{}}
}

// SetConsumers names the apps that may be given records (the values of INTEGRATION_CONSUMER_CLIENTS).
func (s *Store) SetConsumers(names ...string) {
	s.consumers = map[string]bool{}
	for _, n := range names {
		s.consumers[n] = true
	}
}

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Now is the clock of the store.
func (s *Store) Now() time.Time { return s.now() }

// Ping is the readiness check.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Close releases the pool.
func (s *Store) Close() { s.pool.Close() }

// Pool returns the pool (tests).
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

func (s *Store) tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return wrapDB(pgx.BeginFunc(ctx, s.pool, fn))
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func wrapDB(err error) error {
	if err == nil {
		return nil
	}
	var ae *apperror.Error
	if errors.As(err, &ae) {
		return err
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return apperror.AlreadyExists("conflict").WithReason(ReasonConflict)
		case "23503":
			return apperror.NotFound("not found").WithReason(ReasonConnectionNotFound)
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return apperror.Internal("database error")
}

func invalid(field, rule string) error {
	return apperror.InvalidArgument(field+": "+rule).WithReason(ReasonInvalidField, "field", field, "rule", rule)
}

func credentialAAD(workspaceID, connectionID string) string { return workspaceID + "|" + connectionID }
