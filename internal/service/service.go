// Package service is the gRPC implementation of IntegrationService. It is thin: it takes the user of the token, checks
// the membership of the workspace with the workspace service, and hands the request to the store, which holds the
// rules. The credentials of a user enter in CreateConnection/UpdateConnection/AdminTestProvider and are never returned
// or logged. The consumer of ListChanges/GetRecords is the one the calling client is mapped to, not what the request says.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/authn"
	"github.com/huponx/gocommon/grpcserver"
	"github.com/huponx/gocommon/realtime"
	"github.com/huponx/gocommon/workspaceclient"
	"github.com/huponx/integration/internal/live"
	"github.com/huponx/integration/internal/provider"
	"github.com/huponx/integration/internal/store"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Permissions is the rule of every method, read from the authz.v1.rule options of integration.proto. It is deny by
// default: an RPC without a rule is closed, and TestCoverage fails the build for it.
var Permissions = grpcserver.PermissionsFromProto(integrationv1.File_integration_v1_integration_proto, integrationv1.File_integration_v1_permissions_proto)

// Service implements integrationv1.IntegrationServiceServer.
type Service struct {
	integrationv1.UnimplementedIntegrationServiceServer
	st         *store.Store
	members    workspaceclient.Requirer
	engine     *provider.Engine
	consumers  map[string]string // OAuth client id -> consumer name
	minGap     time.Duration
	bus        *realtime.Bus // nil: no realtime, the service works as before
	sessionTTL time.Duration
}

// Option changes the service.
type Option func(*Service)

// WithManualSyncGap sets the least time between two manual syncs of a connection.
func WithManualSyncGap(d time.Duration) Option { return func(s *Service) { s.minGap = d } }

// WithSessionTTL sets how long the session kept after a code was answered is used.
func WithSessionTTL(d time.Duration) Option { return func(s *Service) { s.sessionTTL = d } }

// WithBus makes the service publish every committed change of a connection to its owner.
func WithBus(b *realtime.Bus) Option { return func(s *Service) { s.bus = b } }

// New builds the service. consumers maps the client id of a calling service to its consumer name.
func New(st *store.Store, members workspaceclient.Requirer, engine *provider.Engine, consumers map[string]string, opts ...Option) *Service {
	s := &Service{st: st, members: members, engine: engine, consumers: consumers, minGap: 30 * time.Second, sessionTTL: 12 * time.Hour}
	for _, o := range opts {
		o(s)
	}
	return s
}

// actor checks the caller is a member of the workspace and returns the user.
func (s *Service) actor(ctx context.Context, workspaceID string) (string, error) {
	user, err := authn.RequireUser(ctx)
	if err != nil {
		return "", err
	}
	if _, err := s.members.Require(ctx, workspaceID); err != nil {
		return "", err
	}
	return user, nil
}

// consumer is the app behind the calling service client.
func (s *Service) consumer(ctx context.Context, asked string) (string, error) {
	p, err := authn.RequirePrincipal(ctx)
	if err != nil {
		return "", err
	}
	name, ok := s.consumers[p.ClientID]
	if !ok {
		return "", apperror.PermissionDenied("this client is not a consumer")
	}
	if asked != "" && asked != name {
		return "", apperror.PermissionDenied("consumer does not match the client")
	}
	return name, nil
}

// ---- provider helpers ----

func formSpec(spec *provider.Spec) store.FormSpec {
	var f store.FormSpec
	for _, fl := range spec.Fields {
		f.Fields = append(f.Fields, store.FormField{Key: fl.Key, Secret: fl.Secret, Optional: fl.Optional})
	}
	for _, d := range spec.Datasets {
		f.Datasets = append(f.Datasets, d.ID)
	}
	return f
}

func providerProto(p store.ProviderRow) *integrationv1.Provider {
	out := &integrationv1.Provider{Id: p.ID, Name: p.Name, Enabled: p.Enabled, SpecVersion: p.SpecVersion,
		Tested: p.TestedVersion == p.SpecVersion, UpdatedAt: timestamppb.New(p.UpdatedAt)}
	if spec, err := provider.ParseSpec(p.Spec); err == nil {
		for _, f := range spec.Fields {
			label := f.Label
			if label == "" {
				label = f.Key
			}
			out.Fields = append(out.Fields, &integrationv1.ProviderField{Key: f.Key, Label: label, Secret: f.Secret, Optional: f.Optional})
		}
		out.Kinds = spec.Kinds()
		out.Category = spec.Category
	}
	return out
}

func specInvalid(err error) error {
	return apperror.InvalidArgument("invalid spec: "+err.Error()).WithReason(store.ReasonSpecInvalid, "detail", err.Error())
}

// ---- user RPCs ----

func (s *Service) ListProviders(ctx context.Context, _ *integrationv1.ListProvidersRequest) (*integrationv1.ListProvidersResponse, error) {
	if _, err := authn.RequireUser(ctx); err != nil {
		return nil, err
	}
	rows, err := s.st.Providers(ctx, true)
	if err != nil {
		return nil, err
	}
	resp := &integrationv1.ListProvidersResponse{}
	for _, r := range rows {
		resp.Providers = append(resp.Providers, providerProto(r))
	}
	return resp, nil
}

func (s *Service) CreateConnection(ctx context.Context, req *integrationv1.CreateConnectionRequest) (*integrationv1.CreateConnectionResponse, error) {
	user, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	p, err := s.st.Provider(ctx, req.GetProviderId())
	if err != nil {
		return nil, err
	}
	if !p.Enabled {
		return nil, apperror.FailedPrecondition("the provider is not available").WithReason(store.ReasonProviderDisabled)
	}
	spec, err := provider.ParseSpec(p.Spec)
	if err != nil {
		return nil, specInvalid(err)
	}
	c, err := s.st.CreateConnection(ctx, store.ConnectionIn{WorkspaceID: req.GetWorkspaceId(), OwnerID: user, ProviderID: p.ID, Label: req.GetLabel(),
		Values: req.GetValues(), Consumers: req.GetConsumers(), SettingsJSON: req.GetConsumerSettingsJson(), Form: formSpec(spec)})
	if err != nil {
		return nil, err
	}
	live.Publish(ctx, s.bus, req.GetWorkspaceId(), user, live.EntityConnections)
	return &integrationv1.CreateConnectionResponse{Connection: c}, nil
}

func (s *Service) UpdateConnection(ctx context.Context, req *integrationv1.UpdateConnectionRequest) (*integrationv1.UpdateConnectionResponse, error) {
	user, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	cur, err := s.st.OwnedConnection(ctx, req.GetWorkspaceId(), user, req.GetConnectionId())
	if err != nil {
		return nil, err
	}
	p, err := s.st.Provider(ctx, cur.ProviderId)
	if err != nil {
		return nil, err
	}
	spec, err := provider.ParseSpec(p.Spec)
	if err != nil {
		return nil, specInvalid(err)
	}
	c, err := s.st.UpdateConnection(ctx, store.ConnectionUpdate{WorkspaceID: req.GetWorkspaceId(), ID: req.GetConnectionId(), UserID: user,
		SetLabel: req.GetSetLabel(), Label: req.GetLabel(), Values: req.GetValues(), SetConsumers: req.GetSetConsumers(), Consumers: req.GetConsumers(),
		SetSettings: req.GetSetConsumerSettings(), SettingsJSON: req.GetConsumerSettingsJson(), Action: req.GetAction(), Form: formSpec(spec)})
	if err != nil {
		return nil, err
	}
	live.Publish(ctx, s.bus, req.GetWorkspaceId(), user, live.EntityConnections)
	return &integrationv1.UpdateConnectionResponse{Connection: c}, nil
}

func (s *Service) DeleteConnection(ctx context.Context, req *integrationv1.DeleteConnectionRequest) (*integrationv1.DeleteConnectionResponse, error) {
	user, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if err := s.st.DeleteConnection(ctx, req.GetWorkspaceId(), user, req.GetConnectionId()); err != nil {
		return nil, err
	}
	live.Publish(ctx, s.bus, req.GetWorkspaceId(), user, live.EntityConnections)
	return &integrationv1.DeleteConnectionResponse{}, nil
}

func (s *Service) ListConnections(ctx context.Context, req *integrationv1.ListConnectionsRequest) (*integrationv1.ListConnectionsResponse, error) {
	user, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	cs, err := s.st.ListConnections(ctx, req.GetWorkspaceId(), user)
	return &integrationv1.ListConnectionsResponse{Connections: cs}, err
}

func (s *Service) SyncConnection(ctx context.Context, req *integrationv1.SyncConnectionRequest) (*integrationv1.SyncConnectionResponse, error) {
	user, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	c, err := s.st.RequestSync(ctx, req.GetWorkspaceId(), user, req.GetConnectionId(), s.minGap)
	if err != nil {
		return nil, err
	}
	live.Publish(ctx, s.bus, req.GetWorkspaceId(), user, live.EntityConnections)
	return &integrationv1.SyncConnectionResponse{Connection: c}, nil
}

// StreamEvents tells a device when a connection of the caller changes: `ready` first (the subscription is in place, so
// nothing between it and the reads of the device is lost), then an event per change and a heartbeat.
func (s *Service) StreamEvents(req *integrationv1.StreamEventsRequest, stream integrationv1.IntegrationService_StreamEventsServer) error {
	ctx := stream.Context()
	user, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		return err
	}
	events, err := realtime.Subscribe[live.Event](ctx, s.bus, live.Topic(req.GetWorkspaceId(), user))
	if err != nil {
		return realtime.ErrUnavailable()
	}
	if err := stream.Send(&integrationv1.StreamEventsResponse{Ready: true}); err != nil {
		return err
	}
	return realtime.Relay(ctx, events,
		func(ev live.Event) error { return stream.Send(&integrationv1.StreamEventsResponse{Entity: ev.Entity}) },
		func() error { return stream.Send(&integrationv1.StreamEventsResponse{Heartbeat: true}) })
}

// ResumeConnection answers the code a login asked for. The code goes to the provider and nowhere else (it is not stored or
// logged); a refused code is an answer, and after a few the challenge is dropped.
func (s *Service) ResumeConnection(ctx context.Context, req *integrationv1.ResumeConnectionRequest) (*integrationv1.ResumeConnectionResponse, error) {
	user, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	cur, err := s.st.OwnedConnection(ctx, req.GetWorkspaceId(), user, req.GetConnectionId())
	if err != nil {
		return nil, err
	}
	ch, err := s.st.LoadChallenge(ctx, req.GetWorkspaceId(), user, req.GetConnectionId())
	if err != nil {
		return nil, err
	}
	for k, v := range req.GetValues() {
		if len(k) > 64 || len(v) > 200 {
			return nil, apperror.InvalidArgument("value too long").WithReason(store.ReasonInvalidField, "field", k, "rule", "length")
		}
	}
	p, err := s.st.Provider(ctx, cur.ProviderId)
	if err != nil {
		return nil, err
	}
	spec, err := provider.ParseSpec(p.Spec)
	if err != nil {
		return nil, specInvalid(err)
	}
	conn, err := s.st.LoadForSync(ctx, cur.Id)
	if err != nil {
		return nil, apperror.Internal("the credentials cannot be opened")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	sess := provider.NewSession(spec, conn.Values)
	if rerr := s.engine.Resume(ctx, spec, sess, ch.Step, ch.State, req.GetValues()); rerr != nil {
		resp := &integrationv1.ResumeConnectionResponse{Connection: cur, ErrorReason: "provider_unavailable", ErrorMessage: sess.Mask(rerr.Error())}
		if pe, ok := rerr.(*provider.Error); ok {
			resp.ErrorReason, resp.ErrorMessage = pe.Reason, sess.Mask(pe.Message)
		}
		if resp.ErrorReason == provider.ReasonChallengeFailed {
			if _, err := s.st.RefuseChallengeAttempt(ctx, cur.Id); err != nil {
				return nil, err
			}
			if c, err := s.st.OwnedConnection(ctx, req.GetWorkspaceId(), user, cur.Id); err == nil {
				resp.Connection = c
			}
			live.Publish(ctx, s.bus, req.GetWorkspaceId(), user, live.EntityConnections)
		}
		return resp, nil
	}
	if err := s.st.CompleteResume(ctx, conn, sess.Exported(), s.sessionTTL); err != nil {
		return nil, err
	}
	live.Publish(ctx, s.bus, req.GetWorkspaceId(), user, live.EntityConnections)
	c, err := s.st.OwnedConnection(ctx, req.GetWorkspaceId(), user, cur.Id)
	if err != nil {
		return nil, err
	}
	return &integrationv1.ResumeConnectionResponse{Connection: c, Ok: true}, nil
}

func (s *Service) ListRecords(ctx context.Context, req *integrationv1.ListRecordsRequest) (*integrationv1.ListRecordsResponse, error) {
	user, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	return s.st.ListRecords(ctx, req.GetWorkspaceId(), user, req)
}

// ---- admin RPCs ----

func (s *Service) AdminListProviders(ctx context.Context, _ *integrationv1.AdminListProvidersRequest) (*integrationv1.AdminListProvidersResponse, error) {
	rows, err := s.st.Providers(ctx, false)
	if err != nil {
		return nil, err
	}
	resp := &integrationv1.AdminListProvidersResponse{}
	for _, r := range rows {
		resp.Providers = append(resp.Providers, providerProto(r))
	}
	return resp, nil
}

func (s *Service) AdminGetProvider(ctx context.Context, req *integrationv1.AdminGetProviderRequest) (*integrationv1.AdminGetProviderResponse, error) {
	p, err := s.st.Provider(ctx, req.GetProviderId())
	if err != nil {
		return nil, err
	}
	h, err := s.st.History(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	return &integrationv1.AdminGetProviderResponse{Provider: providerProto(p), SpecJson: string(p.Spec), History: h}, nil
}

func (s *Service) AdminPutProvider(ctx context.Context, req *integrationv1.AdminPutProviderRequest) (*integrationv1.AdminPutProviderResponse, error) {
	user, err := authn.RequireUser(ctx)
	if err != nil {
		return nil, err
	}
	id := req.GetProviderId()
	if id == "" || len(req.GetName()) == 0 || len(req.GetName()) > 100 {
		return nil, apperror.InvalidArgument("provider_id and name are required").WithReason(store.ReasonInvalidField, "field", "name", "rule", "required")
	}
	if _, err := provider.ParseSpec([]byte(req.GetSpecJson())); err != nil {
		return nil, specInvalid(err)
	}
	var canon any
	_ = json.Unmarshal([]byte(req.GetSpecJson()), &canon)
	raw, _ := json.Marshal(canon)
	p, err := s.st.PutProvider(ctx, user, id, req.GetName(), req.GetEnabled(), raw)
	if err != nil {
		return nil, err
	}
	return &integrationv1.AdminPutProviderResponse{Provider: providerProto(p)}, nil
}

// AdminTestProvider runs a spec with credentials that live only in this request: the values are not stored, not logged
// and not echoed; the trace holds hosts and statuses, the samples are the first mapped records.
func (s *Service) AdminTestProvider(ctx context.Context, req *integrationv1.AdminTestProviderRequest) (*integrationv1.AdminTestProviderResponse, error) {
	stored, err := s.st.Provider(ctx, req.GetProviderId())
	if err != nil && req.GetSpecJson() == "" {
		return nil, err
	}
	raw := []byte(req.GetSpecJson())
	useStored := len(raw) == 0
	if useStored {
		raw = stored.Spec
	}
	spec, err := provider.ParseSpec(raw)
	if err != nil {
		return nil, specInvalid(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	sess := provider.NewSession(spec, req.GetValues())
	resp := &integrationv1.AdminTestProviderResponse{}
	finish := func(runErr error) (*integrationv1.AdminTestProviderResponse, error) {
		for _, t := range sess.Trace {
			resp.Trace = append(resp.Trace, &integrationv1.TraceStep{Step: t.Step, Host: t.Host, Method: t.Method, Status: int32(t.Status), Note: t.Note, DurationMs: t.DurationMS})
		}
		if runErr != nil {
			resp.Ok = false
			if pe, ok := runErr.(*provider.Error); ok {
				resp.ErrorReason, resp.ErrorMessage = pe.Reason, sess.Mask(pe.Message)
			} else {
				resp.ErrorReason, resp.ErrorMessage = "provider_unavailable", sess.Mask(runErr.Error())
			}
			return resp, nil
		}
		resp.Ok = true
		// a spec that passed with its stored version may be enabled
		var canon any
		_ = json.Unmarshal(raw, &canon)
		c, _ := json.Marshal(canon)
		_, _ = s.st.MarkTested(ctx, req.GetProviderId(), c)
		return resp, nil
	}
	if err := s.engine.Authenticate(ctx, spec, sess); err != nil {
		// A login that asks for a code the spec knows how to take is as far as a test can go (the code reaches the user's
		// phone, not this request): the test passes with a note and the datasets run after the first real connection.
		var pe *provider.Error
		if errors.As(err, &pe) && pe.Challenge != nil {
			resp.ErrorReason, resp.ErrorMessage = "challenge_reached", "the login asked for a code; the datasets are tried after a real connection answers it"
			return finish(nil)
		}
		return finish(err)
	}
	for _, d := range spec.Datasets {
		if req.GetDataset() != "" && d.ID != req.GetDataset() {
			continue
		}
		if d.Window != nil && d.Window.BackfillDays > 30 {
			w := *d.Window
			w.BackfillDays = 30
			d.Window = &w
		}
		res, err := s.engine.RunDataset(ctx, spec, d, sess, s.engine.RangeFor(d, time.Time{}))
		if err != nil {
			return finish(err)
		}
		resp.RecordCount += int32(len(res.Records))
		for i, r := range res.Records {
			if i >= 3 {
				break
			}
			b, _ := json.Marshal(r.Payload)
			resp.Samples = append(resp.Samples, &integrationv1.Record{Dataset: r.Dataset, Kind: r.Kind, ExternalKey: r.ExternalKey, PayloadJson: string(b), OccurredAt: timestamppb.New(r.OccurredAt)})
		}
	}
	return finish(nil)
}

// AdminValidateSpec checks a spec without saving it or calling the provider.
func (s *Service) AdminValidateSpec(_ context.Context, req *integrationv1.AdminValidateSpecRequest) (*integrationv1.AdminValidateSpecResponse, error) {
	spec, err := provider.ParseSpec([]byte(req.GetSpecJson()))
	if err != nil {
		return &integrationv1.AdminValidateSpecResponse{Error: err.Error()}, nil
	}
	resp := &integrationv1.AdminValidateSpecResponse{Ok: true, Kinds: spec.Kinds(), Category: spec.Category}
	p := providerProto(store.ProviderRow{Spec: []byte(req.GetSpecJson())})
	resp.Fields = p.Fields
	for _, d := range spec.Datasets {
		resp.Datasets = append(resp.Datasets, d.ID)
	}
	return resp, nil
}

// ---- consumer RPCs ----

// ResetWorkspaceData is called by the workspace service as itself (the role integration_workspace_resetter), outside any
// workspace: the workspace service has checked that the caller owns a personal workspace, and the permission
// integration:workspace:reset is the guard. Idempotent. With remove (the workspace is being deleted) the audit rows of
// the workspace go too.
func (s *Service) ResetWorkspaceData(ctx context.Context, req *integrationv1.ResetWorkspaceDataRequest) (*integrationv1.ResetWorkspaceDataResponse, error) {
	id := req.GetWorkspaceId()
	if _, err := uuid.Parse(id); err != nil {
		return nil, apperror.InvalidArgument("workspace_id must be a uuid")
	}
	var owners []string
	var err error
	if req.GetRemove() {
		owners, err = s.st.DeleteWorkspace(ctx, id)
	} else {
		owners, err = s.st.ResetWorkspace(ctx, id)
	}
	if err != nil {
		return nil, err
	}
	for _, o := range owners {
		live.Publish(ctx, s.bus, id, o, live.EntityConnections)
	}
	return &integrationv1.ResetWorkspaceDataResponse{}, nil
}

func (s *Service) ListChanges(ctx context.Context, req *integrationv1.ListChangesRequest) (*integrationv1.ListChangesResponse, error) {
	c, err := s.consumer(ctx, req.GetConsumer())
	if err != nil {
		return nil, err
	}
	return s.st.ListChanges(ctx, c, req.GetAfterId(), req.GetLimit())
}

func (s *Service) GetRecords(ctx context.Context, req *integrationv1.GetRecordsRequest) (*integrationv1.GetRecordsResponse, error) {
	c, err := s.consumer(ctx, req.GetConsumer())
	if err != nil {
		return nil, err
	}
	recs, err := s.st.GetRecords(ctx, c, req.GetIds())
	return &integrationv1.GetRecordsResponse{Records: recs}, err
}
