package engine_test

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	failoverv1 "github.com/takodotid/tack/api/v1"
	"github.com/takodotid/tack/internal/driver"
	"github.com/takodotid/tack/internal/engine"
	"github.com/takodotid/tack/internal/kube"
	"github.com/takodotid/tack/internal/testenv"
)

// RFC0003 Requirement 14. An earlier run left site b to rebuild, and b's
// member was not created again since. A site-loss plan toward b is not
// refused, but notes it.
func TestSiteLossPlanNotesPendingRebuild(t *testing.T) {
	f := newFixture(t)
	f.clients.SetDown("a", true)
	started := metav1.NewTime(time.Now().Add(time.Minute))
	earlier := failoverv1.SiteFailover{
		ObjectMeta: metav1.ObjectMeta{Name: "run-0", Namespace: "tack-system"},
		Status: failoverv1.SiteFailoverStatus{State: failoverv1.RunSucceeded, StartedAt: &started,
			FollowUps: []failoverv1.FollowUp{{Site: "b", Action: engine.FollowUpRebuild, Reason: "promoted without a token"}}},
	}
	env := f.env("b")
	env.Runs = func(context.Context, kube.Clients) ([]failoverv1.SiteFailover, error) {
		return []failoverv1.SiteFailover{earlier}, nil
	}
	p, err := env.MakePlan(context.Background(), engine.Request{
		Run: "run-1", Workload: f.w.Name, Spec: &f.w.Spec,
		Request: driver.Request{From: "a", To: "b", Mode: failoverv1.ModeSiteLoss},
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	want := "run run-0 left site b to rebuild (promoted without a token), and its member was not created again since"
	found := false
	for _, n := range p.Notes {
		found = found || strings.Contains(n, want)
	}
	if !found {
		t.Errorf("notes %q lack %q", p.Notes, want)
	}
}

// RFC0003 Requirement 14. A planned plan to b is refused until b's member
// was created the clock margin or more after the earlier run started. The
// start is startedAt, from a host's clock, so the margin always applies to
// it. Without startedAt it is the ledger's creation, which takes no margin
// only when the ledger is at b.
func TestPlannedPlanRefusesMemberWithinClockMargin(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		// ledgerTo is the run's To site, where its ledger lives.
		ledgerTo  string
		startedAt bool
		// created is the member's creation time minus the start.
		created time.Duration
		refused bool
	}{
		{name: "startedAt, created 5 s after", ledgerTo: "a", startedAt: true, created: 5 * time.Second, refused: true},
		{name: "startedAt, created 9 s after", ledgerTo: "a", startedAt: true, created: 9 * time.Second, refused: true},
		{name: "startedAt, created 10 s after", ledgerTo: "a", startedAt: true, created: 10 * time.Second},
		{name: "startedAt, created 1 min after", ledgerTo: "a", startedAt: true, created: time.Minute},
		{name: "startedAt, ledger at b, created 9 s after", ledgerTo: "b", startedAt: true, created: 9 * time.Second, refused: true},
		{name: "startedAt, created before", ledgerTo: "a", startedAt: true, created: -time.Minute, refused: true},
		{name: "no startedAt, ledger at a, created 9 s after", ledgerTo: "a", created: 9 * time.Second, refused: true},
		{name: "no startedAt, ledger at a, created 10 s after", ledgerTo: "a", created: 10 * time.Second},
		{name: "no startedAt, ledger at b, same second", ledgerTo: "b", refused: true},
		{name: "no startedAt, ledger at b, 1 s after", ledgerTo: "b", created: time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()
			c := testenv.Cluster("b", "a", false, nil)
			cl := f.clients.Sites["b"]
			if err := cl.Get(ctx, client.ObjectKeyFromObject(c), c); err != nil {
				t.Fatal(err)
			}
			c.SetCreationTimestamp(metav1.NewTime(at.Add(tt.created)))
			if err := cl.Update(ctx, c); err != nil {
				t.Fatal(err)
			}
			earlier := failoverv1.SiteFailover{
				ObjectMeta: metav1.ObjectMeta{Name: "run-0", Namespace: "tack-system", CreationTimestamp: metav1.NewTime(at)},
				Spec:       failoverv1.SiteFailoverSpec{To: tt.ledgerTo},
				Status: failoverv1.SiteFailoverStatus{State: failoverv1.RunSucceeded,
					FollowUps: []failoverv1.FollowUp{{Site: "b", Action: engine.FollowUpRebuild, Reason: "promoted without a token"}}},
			}
			if tt.startedAt {
				earlier.Status.StartedAt = &metav1.Time{Time: at}
			}
			env := f.env("b")
			env.Runs = func(context.Context, kube.Clients) ([]failoverv1.SiteFailover, error) {
				return []failoverv1.SiteFailover{earlier}, nil
			}
			_, err := env.MakePlan(ctx, engine.Request{
				Run: "run-1", Workload: f.w.Name, Spec: &f.w.Spec,
				Request: driver.Request{From: "a", To: "b", Mode: failoverv1.ModePlanned},
			})
			if tt.refused != (err != nil) {
				t.Fatalf("err = %v, want refused %v", err, tt.refused)
			}
			if err != nil && !strings.Contains(err.Error(), "run run-0 left site b to rebuild") {
				t.Errorf("err %v is not the rebuild refusal", err)
			}
		})
	}
}
