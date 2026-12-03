package service

import (
	"context"
	"strings"
	"testing"

	"github.com/huponx/integration/internal/seed"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
)

func TestAdminValidateSpec(t *testing.T) {
	s := &Service{}
	ok, err := s.AdminValidateSpec(context.Background(), &integrationv1.AdminValidateSpecRequest{SpecJson: seed.EVNCPC})
	if err != nil || !ok.Ok || len(ok.Datasets) != 3 || len(ok.Fields) != 2 || !ok.Fields[1].Secret || len(ok.Kinds) != 2 {
		t.Fatalf("%+v %v", ok, err)
	}
	bad := strings.Replace(seed.EVNCPC, "int($.totalAmount)", "nofunc($.totalAmount)", 1)
	r, err := s.AdminValidateSpec(context.Background(), &integrationv1.AdminValidateSpecRequest{SpecJson: bad})
	if err != nil || r.Ok || !strings.Contains(r.Error, "bills") || !strings.Contains(r.Error, "nofunc") {
		t.Fatalf("the error must say where and what: %+v %v", r, err)
	}
	r, _ = s.AdminValidateSpec(context.Background(), &integrationv1.AdminValidateSpecRequest{SpecJson: `{"allowedHosts":["a.com"],`})
	if r.Ok || r.Error == "" {
		t.Fatalf("broken JSON: %+v", r)
	}
}
