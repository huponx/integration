package store

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// MaxUsageThresholds is how many thresholds a connection may have.
const MaxUsageThresholds = 5

// vietnam is the time zone of the electricity accounts (no daylight saving, so a fixed offset is exact).
var vietnam = time.FixedZone("Asia/Ho_Chi_Minh", 7*3600)

// UsageMonth is the month (YYYY-MM) of now in Asia/Ho_Chi_Minh.
func UsageMonth(now time.Time) string { return now.In(vietnam).Format("2006-01") }

// UsageAlert is a threshold of kWh that the consumption of the month just passed, with what the owner is told. Names and
// numbers only.
type UsageAlert struct {
	ConnectionID, OwnerID, ProviderName, Label string
	Month                                      string
	ThresholdKwh                               float64
	TotalKwh                                   float64
}

// parseUsageThresholds reads alerts.monthKwh of the settings of the EVN app: a list of positive numbers, at most 5 (the
// first 5 valid entries count), a bad entry is ignored, duplicates are one. Sorted ascending.
func parseUsageThresholds(settings []byte) []float64 {
	var s struct {
		EVN struct {
			Alerts struct {
				MonthKwh []json.RawMessage `json:"monthKwh"`
			} `json:"alerts"`
		} `json:"evn"`
	}
	if json.Unmarshal(settings, &s) != nil {
		return nil
	}
	list := s.EVN.Alerts.MonthKwh
	seen := map[float64]bool{}
	var out []float64
	for _, raw := range list {
		var v float64
		if json.Unmarshal(raw, &v) != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v > 1e9 || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
		if len(out) == MaxUsageThresholds {
			break
		}
	}
	sort.Float64s(out)
	return out
}

// UsageThresholds returns the thresholds of the connection that the consumption of the month passed and that were not
// told before; they are recorded in the same statement, so two callers never get the same one. The total is the sum of the
// daily usage records of every meter of the connection in the month. Only the current month (Asia/Ho_Chi_Minh, from now)
// alerts: a month that ended, or one a sync backfilled, never does. A connection without alerts costs one small query.
func (s *Store) UsageThresholds(ctx context.Context, connID, month string, now time.Time) ([]UsageAlert, error) {
	if month != UsageMonth(now) {
		return nil, nil
	}
	var a UsageAlert
	var settings []byte
	err := s.pool.QueryRow(ctx, `SELECT c.id::text, c.owner_id::text, p.name, c.label, c.consumer_settings
		FROM integration_connections c JOIN integration_providers p ON p.id=c.provider_id WHERE c.id=$1`, connID).
		Scan(&a.ConnectionID, &a.OwnerID, &a.ProviderName, &a.Label, &settings)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, wrapDB(err)
	}
	th := parseUsageThresholds(settings)
	if len(th) == 0 {
		return nil, nil
	}
	var total float64
	if err := s.pool.QueryRow(ctx, `SELECT coalesce(sum((payload->>'quantity')::numeric), 0)::float8 FROM integration_records
		WHERE connection_id=$1 AND kind='usage' AND payload->>'granularity'='day' AND left(payload->>'periodStart', 7)=$2`, connID, month).Scan(&total); err != nil {
		return nil, wrapDB(err)
	}
	var crossed []string
	for _, t := range th {
		if t <= total {
			crossed = append(crossed, strconv.FormatFloat(t, 'f', -1, 64))
		}
	}
	if len(crossed) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `INSERT INTO integration_usage_alerts (connection_id, month, threshold_kwh, total_kwh)
		SELECT $1, $2, t::numeric, $4::numeric FROM unnest($3::text[]) t
		ON CONFLICT DO NOTHING RETURNING threshold_kwh::float8`, connID, month, crossed, strconv.FormatFloat(total, 'f', -1, 64))
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []UsageAlert
	for rows.Next() {
		n := a
		n.Month, n.TotalKwh = month, total
		if err := rows.Scan(&n.ThresholdKwh); err != nil {
			return nil, wrapDB(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ThresholdKwh < out[j].ThresholdKwh })
	return out, nil
}

// ForgetUsageAlert takes a threshold back after its notification could not be sent: the next check finds it new again.
func (s *Store) ForgetUsageAlert(ctx context.Context, connID, month string, thresholdKwh float64) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM integration_usage_alerts WHERE connection_id=$1 AND month=$2 AND threshold_kwh=$3`, connID, month, thresholdKwh)
	return wrapDB(err)
}
