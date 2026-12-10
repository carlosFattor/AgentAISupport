package health_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/carlosFattor/AgentAISupport/internal/catalog"
	"github.com/carlosFattor/AgentAISupport/internal/connector"
	"github.com/carlosFattor/AgentAISupport/internal/connector/dynatrace"
	"github.com/carlosFattor/AgentAISupport/internal/health"
)

// tenant stands in for the catalog with the credentials of a real tenant.
type tenant struct{ resolved catalog.Resolved }

func (tenant) ResolveEnvironment(_ context.Context, _, _, environmentID string) (catalog.Environment, error) {
	return catalog.Environment{ID: "env"}, nil
}

func (t tenant) ResolveCredentials(context.Context, string, string, string, catalog.Platform) (catalog.Resolved, error) {
	return t.resolved, nil
}

// TestSmokeAgainstTenant reads the health of a management zone of a real
// tenant. It is skipped unless DYNATRACE_URL, DYNATRACE_TOKEN and
// DYNATRACE_TEST_MANAGEMENT_ZONE are set, and only checks the contract: a
// status comes back and every signal is either read or explains why not. It
// never asserts tenant data. It is also where the DQL is validated against a
// real tenant, and where logs correlation is observed.
func TestSmokeAgainstTenant(t *testing.T) {
	url, token, zone := os.Getenv("DYNATRACE_URL"), os.Getenv("DYNATRACE_TOKEN"), os.Getenv("DYNATRACE_TEST_MANAGEMENT_ZONE")
	if url == "" || token == "" || zone == "" {
		t.Skip("DYNATRACE_URL, DYNATRACE_TOKEN and DYNATRACE_TEST_MANAGEMENT_ZONE are not all set")
	}
	conn := dynatrace.New()
	svc := health.NewService(tenant{catalog.Resolved{
		IntegrationID: "smoke", Platform: catalog.PlatformDynatrace, ManagementZone: zone,
		Credentials: connector.Credentials{URL: url, Token: token},
	}}, map[catalog.Platform]connector.Connector{catalog.PlatformDynatrace: conn}, time.Now, nil)

	res, err := svc.Check(context.Background(), "user", health.Request{ApplicationID: "app", Window: time.Hour})
	if err != nil {
		t.Fatalf("health check: %v", err)
	}
	if res.Status == "" || len(res.Signals) == 0 || res.IntegrationID != "smoke" {
		t.Fatalf("result = %+v", res)
	}
	t.Logf("status=%s driven_by=%q reason=%q", res.Status, res.DrivenBy, res.Reason)
	for _, s := range res.Signals {
		t.Logf("  %-13s %-14s %s (failure=%q, evidence=%d)", s.Name, s.Status, s.Reason, s.Failure, len(s.Evidence))
		if s.Status == health.SignalUnavailable && s.Failure == "" {
			t.Errorf("%s is unavailable without a classification", s.Name)
		}
		for _, ev := range s.Evidence {
			if ev.Query == "" || ev.CollectedAt.IsZero() {
				t.Errorf("%s has incomplete evidence: %+v", s.Name, ev)
			}
		}
	}
}
