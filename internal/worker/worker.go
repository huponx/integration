// Package worker is the sync loop: it claims the datasets that are due, logs in once per connection, runs the datasets
// and stores the records. The credentials are opened in memory right before a run and never logged; a failed login
// stops the connection (no retry until the user updates it), any other failure backs off.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/realtime"
	"github.com/huponx/gocommon/worker"
	"github.com/huponx/gocommon/workspaceclient"
	"github.com/huponx/integration/internal/live"
	"github.com/huponx/integration/internal/metrics"
	"github.com/huponx/integration/internal/provider"
	"github.com/huponx/integration/internal/store"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

// Config is how the loops run.
type Config struct {
	SyncEvery         time.Duration
	Lease             time.Duration
	Batch             int
	Concurrency       int
	MaxFailuresPerDay int
	ChangeRetention   time.Duration
	AuditRetention    time.Duration
	// WorkspaceID limits the worker to one workspace (tests that share a database with a running service).
	WorkspaceID string
	// ChallengeTTL is how long the user has to answer a code the provider asked for (default 10m).
	ChallengeTTL time.Duration
	// OrphanSweepEvery is how often the data of deleted workspaces is swept (0: never).
	OrphanSweepEvery time.Duration
}

// Notifier tells the owner of a connection that it stopped and needs them (internal/notify; a fake in tests).
type Notifier interface {
	ConnectionFailed(ctx context.Context, ch store.StatusChange)
	// UsageThreshold tells the owner that the consumption of the month passed a threshold (once per threshold).
	UsageThreshold(ctx context.Context, a store.UsageAlert, onFail func())
}

// Deps is what the worker needs. Notifier may be nil: nothing is sent.
type Deps struct {
	Store    *store.Store
	Engine   *provider.Engine
	Log      *zap.Logger
	Config   Config
	Notifier Notifier
	// Bus tells the devices of the owner that a sync finished or failed (nil: nothing is published).
	Bus *realtime.Bus
	// Purger is identity as seen by the cleanup of deleted accounts (nil: the connections of deleted users stay).
	Purger identityclient.Purger
	// Directory is the workspace service as seen by the orphan sweep (nil: the sweep does not run).
	Directory workspaceclient.Directory
	// Syncs counts the syncs by provider and result (nil: not counted).
	Syncs *metrics.Syncs
}

// Worker runs the loops.
type Worker struct {
	d Deps
}

// New builds a worker (Tick is exported for the tests).
func New(d Deps) *Worker {
	if d.Config.Batch < 1 {
		d.Config.Batch = 20
	}
	if d.Config.Concurrency < 1 {
		d.Config.Concurrency = 4
	}
	if d.Config.Lease < time.Minute {
		d.Config.Lease = 5 * time.Minute
	}
	if d.Config.ChallengeTTL <= 0 {
		d.Config.ChallengeTTL = 10 * time.Minute
	}
	if d.Config.MaxFailuresPerDay < 1 {
		d.Config.MaxFailuresPerDay = 12
	}
	if d.Log == nil {
		d.Log = zap.NewNop()
	}
	return &Worker{d: d}
}

// Start runs the loops until ctx is done (each in its own goroutine).
func Start(ctx context.Context, d Deps) *Worker {
	w := New(d)
	go worker.Every(ctx, w.d.Config.SyncEvery, w.Tick, worker.RunImmediately(), worker.EveryLogger(w.d.Log), worker.EveryName("sync"))
	go worker.Every(ctx, time.Hour, w.purge, worker.EveryLogger(w.d.Log), worker.EveryName("purge"))
	if w.d.Purger != nil {
		go worker.Every(ctx, 10*time.Minute, w.PurgeDeletedUsers, worker.RunImmediately(), worker.EveryLogger(w.d.Log), worker.EveryName("purge_users"))
	}
	if w.d.Directory != nil && w.d.Config.OrphanSweepEvery > 0 {
		go worker.Every(ctx, w.d.Config.OrphanSweepEvery, w.SweepOrphans, worker.EveryLogger(w.d.Log), worker.EveryName("orphan_sweep"))
	}
	return w
}

// SweepOrphans removes what integration holds for workspaces the workspace service does not know (see
// workspaceclient.Sweeper for the safeguards). A delete that stopped half way, or a page that was open when its workspace
// was deleted, leaves such rows now that no foreign key removes them.
func (w *Worker) SweepOrphans(ctx context.Context) error {
	if w.d.Directory == nil {
		return nil
	}
	res, err := workspaceclient.Sweeper{
		Dir:  w.d.Directory,
		List: w.d.Store.WorkspaceIDs,
		Remove: func(ctx context.Context, id string) error {
			_, err := w.d.Store.DeleteWorkspace(ctx, id)
			return err
		},
	}.Run(ctx)
	if err != nil {
		w.d.Log.Warn("orphan sweep stopped", zap.Int("checked", res.Checked), zap.Strings("removed", res.Removed), zap.Error(err))
		return err
	}
	w.d.Log.Info("orphan sweep", zap.Int("checked", res.Checked), zap.Strings("removed", res.Removed))
	return nil
}

// PurgeService is the name this service marks deleted users with in identity.
const PurgeService = "integration"

const purgeBatch = 100

// PurgeDeletedUsers deletes the connections of the accounts identity reports as deleted and marks them purged.
func (w *Worker) PurgeDeletedUsers(ctx context.Context) error {
	after := ""
	for {
		users, err := w.d.Purger.ListDeleted(ctx, PurgeService, after, purgeBatch)
		if err != nil {
			return err
		}
		if len(users) == 0 {
			return nil
		}
		for _, u := range users {
			after = u.ID
			for done := false; !done; {
				var n int
				if n, done, err = w.d.Store.PurgeUser(ctx, u.ID, purgeBatch); err != nil {
					return err
				}
				if n > 0 {
					w.d.Log.Info("purged connections of a deleted user", zap.String("user", u.ID), zap.Int("count", n))
				}
			}
			if err := w.d.Purger.MarkPurged(ctx, PurgeService, u.ID, true); err != nil {
				return err
			}
		}
	}
}

func (w *Worker) purge(ctx context.Context) error {
	var errs []error
	if w.d.Config.ChangeRetention > 0 {
		n, err := w.d.Store.PurgeChanges(ctx, w.d.Config.ChangeRetention)
		if err == nil && n > 0 {
			w.d.Log.Info("purged changes", zap.Int64("count", n))
		}
		errs = append(errs, err)
	}
	if w.d.Config.AuditRetention > 0 {
		n, err := w.d.Store.PurgeAudit(ctx, w.d.Config.AuditRetention)
		if err == nil && n > 0 {
			w.d.Log.Info("purged audit", zap.Int64("count", n))
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

type specEntry struct {
	spec *provider.Spec
	err  error
}

// Tick makes one pass: keep the schedule in step with the specs, claim what is due, run it.
func (w *Worker) Tick(ctx context.Context) error {
	st := w.d.Store
	provs, err := st.Providers(ctx, true)
	if err != nil {
		return err
	}
	specs := map[string]specEntry{}
	for _, p := range provs {
		spec, err := provider.ParseSpec(p.Spec)
		specs[p.ID] = specEntry{spec, err}
		if err == nil {
			var ids []string
			for _, d := range spec.Datasets {
				ids = append(ids, d.ID)
			}
			if err := st.EnsureSyncState(ctx, p.ID, ids); err != nil {
				return err
			}
		}
	}
	claims, err := st.ClaimDue(ctx, w.d.Config.Batch, w.d.Config.Lease, w.d.Config.WorkspaceID)
	if err != nil || len(claims) == 0 {
		return err
	}
	byConn := map[string][]store.Claim{}
	var order []string
	for _, c := range claims {
		if _, ok := byConn[c.ConnectionID]; !ok {
			order = append(order, c.ConnectionID)
		}
		byConn[c.ConnectionID] = append(byConn[c.ConnectionID], c)
	}
	sem := make(chan struct{}, w.d.Config.Concurrency)
	var wg sync.WaitGroup
	for _, id := range order {
		sem <- struct{}{}
		wg.Add(1)
		go func(id string) {
			defer func() { <-sem; wg.Done() }()
			defer func() {
				if r := recover(); r != nil {
					w.d.Log.Error("sync panic", zap.String("connection", id))
					w.release(id, byConn[id])
				}
			}()
			w.runConnection(ctx, specs, byConn[id])
		}(id)
	}
	wg.Wait()
	return nil
}

func names(cs []store.Claim) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = c.Dataset
	}
	return out
}

func (w *Worker) release(id string, cs []store.Claim) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w.d.Store.ReleaseLease(ctx, id, names(cs))
}

func (w *Worker) runConnection(ctx context.Context, specs map[string]specEntry, cs []store.Claim) {
	st := w.d.Store
	id := cs[0].ConnectionID
	log := w.d.Log.With(zap.String("connection", id))
	conn, err := st.LoadForSync(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return // deleted meanwhile
	}
	if err != nil {
		log.Error("credentials", zap.String("error", err.Error()))
		// a wrong or missing key is the operator's to fix: the connection recovers by itself when the key is back, and the
		// user is not told to type the password again
		w.fail(ctx, conn, cs, store.Failure{Reason: "credentials_unreadable", Retryable: true})
		return
	}
	se, ok := specs[conn.ProviderID]
	if !ok || se.err != nil {
		w.fail(ctx, conn, cs, store.Failure{Reason: provider.ReasonSpec, Retryable: true})
		return
	}
	spec := se.spec
	if conn.NeedsReseal {
		if err := st.Reseal(ctx, conn, spec.SecretKeys()); err != nil {
			log.Warn("reseal failed")
		}
	}
	sess, usedSession, ok := w.login(ctx, log, spec, conn, cs, false)
	if !ok {
		return
	}
	for i, cl := range cs {
		ds, ok := spec.Dataset(cl.Dataset)
		if !ok {
			w.release(id, []store.Claim{cl})
			continue
		}
		var cur struct {
			To string `json:"to"`
		}
		_ = json.Unmarshal(cl.Cursor, &cur)
		var lastTo time.Time
		if t, err := time.Parse("2006-01-02", cur.To); err == nil {
			lastTo = t
		}
		rng := w.d.Engine.RangeFor(ds, lastTo)
		began := time.Now()
		res, err := w.d.Engine.RunDataset(ctx, spec, ds, sess, rng)
		fetched := time.Since(began)
		var pe *provider.Error
		if err != nil && usedSession && errors.As(err, &pe) && pe.Reason == provider.ReasonAuthFailed {
			// the provider no longer takes the session kept after a code: forget it and log in as usual (that may ask for a code again)
			st.ClearSession(ctx, id)
			if sess, usedSession, ok = w.login(ctx, log, spec, conn, cs[i:], true); !ok {
				return
			}
			began = time.Now()
			res, err = w.d.Engine.RunDataset(ctx, spec, ds, sess, rng)
			fetched = time.Since(began)
		}
		if err != nil {
			w.failRun(ctx, log, conn, cs[i:], sess, err, fetched)
			return
		}
		every, _ := ds.Interval()
		recs := make([]store.RecordIn, len(res.Records))
		for j, r := range res.Records {
			recs[j] = store.RecordIn{Dataset: r.Dataset, Kind: r.Kind, ExternalKey: r.ExternalKey, Payload: r.Payload, OccurredAt: r.OccurredAt, KeepFirst: ds.KeepFirst}
		}
		cursor, _ := json.Marshal(map[string]string{"to": rng.To.Format("2006-01-02")})
		changed, err := st.CompleteDataset(ctx, conn, cl, recs, st.Now().Add(every), cursor)
		if err != nil {
			log.Error("store records", zap.String("dataset", cl.Dataset), zap.Error(err))
			w.release(id, cs[i:])
			return
		}
		w.d.Syncs.Observe(conn.ProviderID, "ok", 0, changed)
		w.d.Syncs.Took(conn.ProviderID, fetched)
		live.Publish(ctx, w.d.Bus, conn.WorkspaceID, conn.OwnerID, live.EntityConnections)
		w.checkUsage(ctx, log, conn.ID, recs)
		log.Info("synced", zap.String("dataset", cl.Dataset), zap.Int("records", len(recs)), zap.Int("changed", changed), zap.Int("skipped", res.Skipped))
	}
}

// checkUsage tells the owner when the usage records just stored took the month over a threshold of the user. It never
// blocks or fails the sync: an error is logged without data. Without a notifier nothing is checked (a threshold recorded
// but not sent would be lost).
func (w *Worker) checkUsage(ctx context.Context, log *zap.Logger, connID string, recs []store.RecordIn) {
	if w.d.Notifier == nil {
		return
	}
	usage := false
	for _, r := range recs {
		if r.Kind == "usage" {
			usage = true
			break
		}
	}
	if !usage {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Error("usage check panicked")
		}
	}()
	now := w.d.Store.Now()
	alerts, err := w.d.Store.UsageThresholds(ctx, connID, store.UsageMonth(now), now)
	if err != nil {
		log.Warn("usage thresholds", zap.Error(err))
		return
	}
	for _, a := range alerts {
		a := a
		w.d.Notifier.UsageThreshold(ctx, a, func() {
			// courier did not take it: forget the threshold so that the next sync hands it over again
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := w.d.Store.ForgetUsageAlert(fctx, a.ConnectionID, a.Month, a.ThresholdKwh); err != nil {
				log.Warn("forget usage alert", zap.Error(err))
			}
		})
	}
}

// login starts the session of a run: the one kept after a code was answered while it lasts, else the login of the spec.
// A login that asks for a code the user can answer keeps what is needed to resume it. ok is false when the run ended here.
func (w *Worker) login(ctx context.Context, log *zap.Logger, spec *provider.Spec, conn store.SyncConn, cs []store.Claim, fresh bool) (*provider.Session, bool, bool) {
	sess := provider.NewSession(spec, conn.Values)
	if !fresh && len(conn.Session) > 0 {
		sess.Restore(conn.Session)
		return sess, true, true
	}
	if err := w.d.Engine.Authenticate(ctx, spec, sess); err != nil {
		var pe *provider.Error
		if errors.As(err, &pe) && pe.Challenge != nil {
			inputs, _ := json.Marshal(pe.Challenge.Inputs)
			if serr := w.d.Store.SaveChallenge(ctx, conn, pe.Challenge.Step, pe.Challenge.State, inputs, w.d.Config.ChallengeTTL); serr != nil {
				log.Error("keep the challenge", zap.Error(serr))
			}
		}
		w.failRun(ctx, log, conn, cs, sess, err, 0)
		return nil, false, false
	}
	return sess, false, true
}

func (w *Worker) failRun(ctx context.Context, log *zap.Logger, conn store.SyncConn, cs []store.Claim, sess *provider.Session, err error, took time.Duration) {
	if ctx.Err() != nil {
		w.release(conn.ID, cs) // shutdown: not a failure of the provider
		return
	}
	f := store.Failure{Reason: provider.ReasonUnavailable, Retryable: true}
	msg := ""
	var pe *provider.Error
	if errors.As(err, &pe) {
		f.Reason, f.Retryable, msg = pe.Reason, pe.Retryable(), pe.Message
	}
	log.Warn("sync failed", zap.String("reason", f.Reason), zap.String("message", sess.Mask(msg)))
	w.d.Syncs.Took(conn.ProviderID, took)
	w.fail(ctx, conn, cs, f)
}

func (w *Worker) fail(ctx context.Context, conn store.SyncConn, cs []store.Claim, f store.Failure) {
	if conn.ID == "" {
		conn.ID = cs[0].ConnectionID
	}
	f.MaxPerDay = w.d.Config.MaxFailuresPerDay
	w.d.Syncs.Observe(conn.ProviderID, f.Reason, 0, 0) // every failure of a sync, whatever step it came from
	ch, err := w.d.Store.FailConnection(ctx, conn, names(cs), f)
	if err != nil {
		w.d.Log.Error("record failure", zap.String("connection", conn.ID), zap.Error(err))
		return
	}
	live.Publish(ctx, w.d.Bus, conn.WorkspaceID, conn.OwnerID, live.EntityConnections)
	// only a change TO error or action_required tells the owner; it never blocks or fails the sync
	if ch.Changed && w.d.Notifier != nil {
		w.d.Notifier.ConnectionFailed(ctx, ch)
	}
}
