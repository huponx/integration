package service

import (
	"testing"

	"github.com/huponx/gocommon/grpcserver"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
)

// Every RPC of IntegrationService has exactly one rule and every name in them is declared in permissions.proto.
func TestCoverage(t *testing.T) {
	grpcserver.CheckCoverage(t, integrationv1.File_integration_v1_integration_proto, integrationv1.File_integration_v1_permissions_proto)
	for _, m := range integrationv1.IntegrationService_ServiceDesc.Methods {
		full := "/" + integrationv1.IntegrationService_ServiceDesc.ServiceName + "/" + m.MethodName
		if _, ok := Permissions[full]; !ok {
			t.Errorf("%s is not in Permissions", full)
		}
	}
}

func TestPermissionsOfTheMethods(t *testing.T) {
	cases := map[string]string{
		"ListProviders": "integration:connection:use", "CreateConnection": "integration:connection:use", "UpdateConnection": "integration:connection:use",
		"DeleteConnection": "integration:connection:use", "ListConnections": "integration:connection:use", "SyncConnection": "integration:connection:use",
		"ListRecords": "integration:connection:use", "StreamEvents": "integration:connection:use", "ResumeConnection": "integration:connection:use",
		"AdminListProviders": "integration:provider:admin", "AdminGetProvider": "integration:provider:admin", "AdminPutProvider": "integration:provider:admin",
		"AdminTestProvider": "integration:provider:admin", "AdminValidateSpec": "integration:provider:admin",
		// asked by a consuming service as itself (the role integration_record_reader), never by a user
		"ListChanges": "integration:record:read", "GetRecords": "integration:record:read",
		// the workspace service as itself (the role integration_workspace_resetter), for a personal workspace that starts again
		"ResetWorkspaceData": "integration:workspace:reset",
	}
	if n := len(integrationv1.IntegrationService_ServiceDesc.Methods) + len(integrationv1.IntegrationService_ServiceDesc.Streams); len(cases) != n {
		t.Errorf("the table lists %d methods of %d", len(cases), n)
	}
	for m, want := range cases {
		r := Permissions["/integration.v1.IntegrationService/"+m]
		if len(r.Any) != 1 || r.Any[0] != want || len(r.All) != 0 || r.Public {
			t.Errorf("%s: %+v, want %s", m, r, want)
		}
	}
}
