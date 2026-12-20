package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/huponx/gocommon/config"
	"github.com/huponx/gocommon/grpcclient"
	"github.com/huponx/gocommon/grpcserver"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/jwtx"
	"github.com/huponx/gocommon/logging"
	gometrics "github.com/huponx/gocommon/metrics"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/permsync"
	"github.com/huponx/gocommon/realtime"
	"github.com/huponx/gocommon/sealer"
	"github.com/huponx/gocommon/tlsconfig"
	"github.com/huponx/gocommon/tokenexchange"
	"github.com/huponx/gocommon/workspaceclient"
	"github.com/huponx/integration/internal/appconfig"
	"github.com/huponx/integration/internal/metrics"
	"github.com/huponx/integration/internal/notify"
	"github.com/huponx/integration/internal/provider"
	"github.com/huponx/integration/internal/seed"
	"github.com/huponx/integration/internal/service"
	"github.com/huponx/integration/internal/store"
	"github.com/huponx/integration/internal/worker"
	identityv1 "github.com/huponx/protogen/go/identity/v1"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

func main() {
	cfg := config.MustLoad[appconfig.Integration]()
	if err := cfg.Validate(); err != nil {
		panic(err)
	}
	log, err := logging.New(logging.Config{Level: cfg.Level, Encoding: cfg.Encoding, Service: serviceName(cfg.Service), Env: cfg.Env})
	if err != nil {
		panic(err)
	}
	defer logging.Sync(log)

	reg := gometrics.NewRegistry()
	rpc := gometrics.NewRPC(reg)
	defer gometrics.Serve(cfg.MetricsAddr, reg, log)()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// the keys that seal the credentials of the users; Validate checked them, an error here is a bug
	seal, err := sealer.New(cfg.CredentialKeys)
	if err != nil {
		panic(err)
	}
	consumers, _ := cfg.ConsumerMap()
	st, err := store.New(ctx, cfg.Postgres.URL(), seal)
	if err != nil {
		log.Fatal("postgres", zap.Error(err))
	}
	defer st.Close()
	// the state of the connections (beside the RPC and job metrics): the rules of mm-monitoring read them
	reg.MustRegister(metrics.NewCollector(st, 30*time.Second))
	var names []string
	for _, c := range consumers {
		names = append(names, c)
	}
	st.SetConsumers(names...)
	if err := seed.Run(ctx, st); err != nil {
		log.Fatal("seed providers", zap.Error(err))
	}

	// realtime events between the devices and replicas; without Redis the service still serves, it just does not push
	bus, err := realtime.New(ctx, cfg.Redis.URL())
	if err != nil {
		log.Warn("realtime is off: redis is not reachable", zap.Error(err))
		bus = nil
	}
	defer bus.Close()

	jwksClient, err := tlsconfig.HTTPClientForURL(cfg.JWKSURL, cfg.ClientTLS(), 5*time.Second)
	if err != nil {
		log.Fatal("jwks tls", zap.Error(err))
	}
	keys, err := jwtx.NewRemoteKeySet(jwtx.RemoteKeySetConfig{URL: cfg.JWKSURL, HTTPClient: jwksClient})
	if err != nil {
		log.Fatal("jwks", zap.Error(err))
	}
	verifier, err := jwtx.NewVerifier(jwtx.VerifierConfig{Issuer: cfg.Issuer, Audience: cfg.AuthAudience, Keys: keys})
	if err != nil {
		log.Fatal("jwt verifier", zap.Error(err))
	}

	tokenClient, err := tlsconfig.HTTPClientForURL(cfg.TokenURL, cfg.ClientTLS(), 5*time.Second)
	if err != nil {
		log.Fatal("token endpoint tls", zap.Error(err))
	}
	exch, err := tokenexchange.New(tokenexchange.Config{TokenURL: cfg.TokenURL, ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, HTTPClient: tokenClient})
	if err != nil {
		log.Fatal("token exchange", zap.Error(err))
	}
	wsConn, err := grpcclient.Dial(ctx, cfg.WorkspaceAddr, append(clientTLS(cfg, cfg.WorkspaceInsecure),
		grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.WorkspaceInsecure),
		grpcclient.WithTokenExchange(exch, cfg.WorkspaceAudience))...)
	if err != nil {
		log.Fatal("workspace client", zap.Error(err))
	}
	defer wsConn.Close()
	members := workspaceclient.New(wsConn, workspaceclient.WithTTL(cfg.MembershipTTL))

	engine := provider.New(cfg.AllowPrivateHosts)
	if cfg.AllowPrivateHosts {
		log.Warn("INTEGRATION_ALLOW_PRIVATE_HOSTS is on: providers may use http and private addresses (local development only)")
	}

	// courier: the notification to the owner of a connection that stopped (login refused, captcha/OTP asked)
	var notifier *notify.Notifier
	if cfg.CourierTarget != "" {
		client, closeCourier, err := notifyclient.Dial(ctx, notifyclient.DialConfig{
			Target: cfg.CourierTarget, TokenFile: cfg.CourierTokenFile, Timeout: 10 * time.Second,
			Secure: !cfg.CourierInsecure, TLS: cfg.ClientTLS(), Logger: log,
		})
		if err != nil {
			log.Fatal("courier", zap.Error(err))
		}
		defer closeCourier()
		notifier = notify.New(client, log, notify.WithOrigin(cfg.WebOrigin), notify.WithUsageOrigin(cfg.UsageWebOrigin))
		defer notifier.Wait()
		if cfg.WebOrigin == "" {
			log.Warn("INTEGRATION_WEB_ORIGIN is not set: the notifications carry no link")
		}
	} else {
		log.Warn("INTEGRATION_COURIER_TARGET is not set: integration sends no notifications")
	}

	grpcOpts := []grpcserver.Option{
		grpcserver.WithLogger(log),
		grpcserver.WithMetrics(rpc),
		grpcserver.WithReflection(cfg.IsLocal()),
		grpcserver.WithJWTAuth(verifier),
		grpcserver.WithMethodPermissions(service.Permissions),
	}
	if t := cfg.ServerTLS(); t.Enabled() {
		tc, err := tlsconfig.Server(t)
		if err != nil {
			log.Fatal("grpc tls", zap.Error(err))
		}
		grpcOpts = append(grpcOpts, grpcserver.WithTLS(tc))
		log.Info("grpc serves TLS", zap.String("cert", t.CertFile))
	}
	srv := grpcserver.New(grpcOpts...)
	integrationv1.RegisterIntegrationServiceServer(srv.GRPC, service.New(st, members, engine, consumers, service.WithManualSyncGap(cfg.ManualSyncMinGap), service.WithBus(bus), service.WithSessionTTL(cfg.SessionTTL)))

	var registrar permsync.Registrar
	var purger identityclient.Purger
	if cfg.IdentityAddr != "" {
		regConn, err := grpcclient.Dial(ctx, cfg.IdentityAddr, append(clientTLS(cfg, cfg.IdentityInsecure),
			grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.IdentityInsecure),
			grpcclient.WithServiceToken(exch, cfg.IdentityAudience))...)
		if err != nil {
			log.Fatal("identity client", zap.Error(err))
		}
		defer regConn.Close()
		registrar = identityv1.NewIdentityServiceClient(regConn)
		purger = identityclient.NewPurgeClient(regConn)
	}

	lis, err := net.Listen("tcp", cfg.Addr())
	if err != nil {
		log.Fatal("listen", zap.Error(err), zap.String("addr", cfg.Addr()))
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("integration grpc listening", zap.String("addr", cfg.Addr()))
		errCh <- srv.GRPC.Serve(lis)
	}()

	if cfg.WorkerEnabled {
		deps := worker.Deps{Store: st, Engine: engine, Log: log, Bus: bus, Config: worker.Config{
			SyncEvery: cfg.SyncEvery, Lease: cfg.Lease, Batch: cfg.SyncBatch, Concurrency: cfg.SyncConcurrency,
			MaxFailuresPerDay: cfg.MaxFailuresPerDay, ChangeRetention: cfg.ChangeRetention, AuditRetention: cfg.AuditRetention, ChallengeTTL: cfg.ChallengeTTL,
			OrphanSweepEvery: cfg.OrphanSweepEvery,
		}}
		deps.Purger = purger
		// the orphan sweep asks the workspace service about any workspace, so it calls as this service (role
		// workspace_directory_reader), not on behalf of a user
		if cfg.OrphanSweepEvery > 0 {
			dirConn, err := grpcclient.Dial(ctx, cfg.WorkspaceAddr, append(clientTLS(cfg, cfg.WorkspaceInsecure),
				grpcclient.WithLogger(log), grpcclient.WithMetrics(rpc), grpcclient.WithInsecure(cfg.WorkspaceInsecure),
				grpcclient.WithServiceToken(exch, cfg.WorkspaceAudience))...)
			if err != nil {
				log.Fatal("workspace directory client", zap.Error(err))
			}
			defer dirConn.Close()
			deps.Directory = workspaceclient.NewDirectoryClient(dirConn, 0)
		}
		if notifier != nil { // a nil *Notifier inside the interface would not be nil
			deps.Notifier = notifier
		}
		deps.Syncs = metrics.NewSyncs(reg)
		worker.Start(ctx, deps)
	} else {
		log.Warn("INTEGRATION_WORKER_ENABLED is false: nothing is synced by this replica")
	}

	if registrar != nil {
		srv.SetServing("", false)
		if err := permsync.RegisterWithRetry(ctx, log, registrar, "integration", cfg.PermissionsSyncTimeout,
			integrationv1.File_integration_v1_permissions_proto); err != nil {
			if ctx.Err() == nil {
				log.Error("permission sync", zap.Error(err))
				os.Exit(1)
			}
		}
		srv.SetServing("", true)
	} else {
		log.Warn("INTEGRATION_IDENTITY_ADDR is not set: the permissions of the integration service are not registered with identity")
	}

	select {
	case <-ctx.Done():
	case err := <-errCh:
		if err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			log.Error("serve", zap.Error(err))
		}
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	srv.Stop(shutCtx)
}

func serviceName(name string) string {
	if name == "" || name == "app" {
		return "integration"
	}
	return name
}

// clientTLS is the TLS option of a dial, none while its INSECURE setting is true.
func clientTLS(cfg appconfig.Integration, insecure bool) []grpcclient.Option {
	if insecure {
		return nil
	}
	return []grpcclient.Option{grpcclient.WithTLSFiles(cfg.ClientTLS())}
}
