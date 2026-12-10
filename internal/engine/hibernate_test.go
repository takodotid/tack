package engine_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	failoverv1 "github.com/takodotid/tack/api/v1"
	"github.com/takodotid/tack/internal/driver"
	"github.com/takodotid/tack/internal/engine"
	"github.com/takodotid/tack/internal/testenv"
)

func (f *fixture) oneSite(site string, mode failoverv1.Mode, run string) (*engine.Plan, error) {
	f.t.Helper()
	return f.env(site).MakePlan(context.Background(), engine.Request{
		Run: run, Workload: f.w.Name, Spec: &f.w.Spec,
		Request: driver.Request{To: site, Mode: mode},
	})
}

func (f *fixture) get(site, kind, name string) *unstructured.Unstructured {
	f.t.Helper()
	u := testenv.Object("postgresql.cnpg.io/v1", kind, "db", name, nil)
	if err := f.clients.Sites[site].Get(context.Background(), client.ObjectKeyFromObject(u), u); err != nil {
		f.t.Fatal(err)
	}
	return u
}

func stepIDs(sf *failoverv1.SiteFailover) []string {
	var ids []string
	for _, s := range sf.Spec.Steps {
		ids = append(ids, s.ID)
	}
	return ids
}

// RFC0010 Requirements 1, 3, 4 and 9: a Hibernate run at the primary's site
// hibernates its Cluster and pauses its Pooler, checks after a reconcile
// that both stayed, and waits for the hibernation; a Rehydrate run undoes
// it. Neither holds an object or writes to Git.
func TestHibernateThenRehydrate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, tt := range []struct {
		mode failoverv1.Mode
		ids  []string
	}{
		{failoverv1.ModeHibernate, []string{"hibernate-a", "pause-a", "reconcile-a", "kept-hibernate-a", "kept-pause-a", "wait-hibernated-a"}},
		{failoverv1.ModeRehydrate, []string{"rehydrate-a", "wait-rehydrated-a", "unpause-a"}},
	} {
		run := "run-" + strings.ToLower(string(tt.mode))
		p, err := f.oneSite("a", tt.mode, run)
		if err != nil {
			t.Fatalf("%s: %v", tt.mode, err)
		}
		sf := p.SiteFailover
		if got := stepIDs(sf); !slices.Equal(got, tt.ids) {
			t.Fatalf("%s: steps %v, want %v", tt.mode, got, tt.ids)
		}
		if sf.Spec.From != "a" || sf.Spec.To != "a" {
			t.Errorf("%s: from %q to %q, want a and a", tt.mode, sf.Spec.From, sf.Spec.To)
		}
		for _, s := range sf.Spec.Steps {
			if s.Phase != failoverv1.PhaseFailover || s.Site != "a" {
				t.Errorf("%s: step %s in phase %s at site %q", tt.mode, s.ID, s.Phase, s.Site)
			}
		}
		if err := f.env("a").Start(ctx, sf, engine.Options{Yes: true}); err != nil {
			t.Fatalf("%s: %v", tt.mode, err)
		}
		got, err := f.env("a").Ledger.Get(ctx, run)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status.State != failoverv1.RunSucceeded {
			t.Fatalf("%s: state %s (%s)", tt.mode, got.Status.State, got.Status.Message)
		}
	}
	for _, c := range f.flux.Calls {
		if strings.HasPrefix(c, "Hold") || strings.HasPrefix(c, "Release") {
			t.Errorf("Flux call %q", c)
		}
	}
	if !slices.Contains(f.flux.Calls, "Reconcile a fetch ") {
		t.Errorf("no reconcile with a Git fetch at a: %v", f.flux.Calls)
	}
	if len(f.git.Commits) > 0 {
		t.Errorf("Git commits %v", f.git.Commits)
	}
	if v, ok := f.get("a", "Cluster", "pg-a").GetAnnotations()["cnpg.io/hibernation"]; ok {
		t.Errorf("hibernation %q left after the rehydrate", v)
	}
	if _, ok, _ := unstructured.NestedFieldNoCopy(f.get("a", "Pooler", "pg-a-pooler-rw").Object, "spec", "pgbouncer", "paused"); ok {
		t.Error("pause left after the rehydrate")
	}
}

// undoFlux removes the hibernation at each reconcile, as kustomize-controller
// does with a field that a kubectl manager set and Git lacks.
type undoFlux struct {
	*testenv.Flux
	c client.Client
}

func (u undoFlux) Reconcile(ctx context.Context, site string, ks []failoverv1.ObjectKey, revision string, fetch bool, timeout time.Duration) (string, []string, error) {
	p := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"annotations":{"cnpg.io/hibernation":null}}}`))
	if err := u.c.Patch(ctx, testenv.Object("postgresql.cnpg.io/v1", "Cluster", "db", "pg-a", nil), p); err != nil {
		return "", nil, err
	}
	return u.Flux.Reconcile(ctx, site, ks, revision, fetch, timeout)
}

// RFC0010 Requirement 3.4: when Flux removes the hibernation, the run stops
// at the check after the reconcile, and a resume composes the same plan and
// finishes once Flux keeps it.
func TestHibernateStopsWhenFluxUndoesIt(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	p, err := f.oneSite("a", failoverv1.ModeHibernate, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	env := f.env("a")
	env.Flux = undoFlux{Flux: f.flux, c: f.clients.Sites["a"]}
	err = env.Start(ctx, p.SiteFailover, engine.Options{Yes: true})
	if !errors.Is(err, engine.ErrStopped) {
		t.Fatalf("err %v, want a stop", err)
	}
	sf, err := env.Ledger.Get(ctx, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if sf.Status.Reason != failoverv1.ReasonStepFailed || !strings.Contains(sf.Status.Message, "kept-hibernate-a") {
		t.Fatalf("reason %s, message %q", sf.Status.Reason, sf.Status.Message)
	}
	// The resume runs the check again: it passes once the field is back.
	p2 := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"annotations":{"cnpg.io/hibernation":"on"}}}`))
	if err := f.clients.Sites["a"].Patch(ctx, testenv.Object("postgresql.cnpg.io/v1", "Cluster", "db", "pg-a", nil), p2); err != nil {
		t.Fatal(err)
	}
	if err := f.env("a").Resume(ctx, sf, engine.Options{Yes: true}); err != nil {
		t.Fatal(err)
	}
	if sf, _ = env.Ledger.Get(ctx, "run-1"); sf.Status.State != failoverv1.RunSucceeded {
		t.Fatalf("state %s after the resume (%s)", sf.Status.State, sf.Status.Message)
	}
}

// RFC0010 Requirement 6.
func TestHibernatePlanChecksGit(t *testing.T) {
	t.Run("Git sets a field", func(t *testing.T) {
		f := newFixture(t)
		f.flux.GitSet = map[string][]string{"a": {"postgresql.cnpg.io/v1 Pooler db/pg-a-pooler-rw: spec.pgbouncer.paused"}}
		_, err := f.oneSite("a", failoverv1.ModeHibernate, "run-1")
		if err == nil || !strings.Contains(err.Error(), "spec.pgbouncer.paused") || !strings.Contains(err.Error(), "Remove the field from Git first") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("Git cannot be read", func(t *testing.T) {
		f := newFixture(t)
		f.git.Unreachable = true
		p, err := f.oneSite("a", failoverv1.ModeHibernate, "run-1")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(p.Notes, func(n string) bool {
			return strings.Contains(n, "could not check that Git leaves the changed fields unset")
		}) {
			t.Fatalf("notes %q", p.Notes)
		}
	})
}

// RFC0010 Requirement 8.
func TestRehydrateRefusesTwoPrimaries(t *testing.T) {
	f := newFixture(t)
	// b answers as primary, and a still declares itself primary.
	b := testenv.Cluster("b", "b", true, nil)
	cl := f.clients.Sites["b"]
	if err := cl.Get(context.Background(), client.ObjectKeyFromObject(b), b); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(b.Object, "pg-b", "spec", "replica", "primary")
	_ = unstructured.SetNestedField(b.Object, true, "status", "instancesReportedState", "pg-b-1", "isPrimary")
	if err := cl.Update(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	_, err := f.oneSite("a", failoverv1.ModeRehydrate, "run-1")
	if err == nil || !strings.Contains(err.Error(), "--fence a") {
		t.Fatalf("err %v", err)
	}
}

// RFC0010 Requirement 7: a field that another manager set too is refused;
// one that Tack alone set is removed.
func TestRehydrateRefusesFieldOfAnotherManager(t *testing.T) {
	entry := func(manager string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate, FieldsType: "FieldsV1",
			FieldsV1: metav1.NewFieldsV1(`{"f:metadata":{"f:annotations":{".":{},"f:cnpg.io/hibernation":{}}}}`)}
	}
	for _, tt := range []struct {
		managers []string
		refused  bool
	}{
		{managers: []string{"tack"}},
		{managers: []string{"tack", "fence"}, refused: true},
		{managers: []string{"kubectl-annotate"}, refused: true},
	} {
		t.Run(strings.Join(tt.managers, ","), func(t *testing.T) {
			f := newFixture(t)
			var entries []metav1.ManagedFieldsEntry
			for _, m := range tt.managers {
				entries = append(entries, entry(m))
			}
			// The fake client keeps no managedFields: add them on each read.
			f.clients.SetSite("a", interceptor.NewClient(f.clients.Sites["a"].(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					err := c.Get(ctx, key, obj, opts...)
					if u, ok := obj.(*unstructured.Unstructured); ok && err == nil && u.GetKind() == "Cluster" {
						u.SetManagedFields(entries)
					}
					return err
				},
			}))
			_, err := f.oneSite("a", failoverv1.ModeRehydrate, "run-1")
			if tt.refused != (err != nil) {
				t.Fatalf("err %v, want refused %v", err, tt.refused)
			}
			if tt.refused && !strings.Contains(err.Error(), "also managed by "+tt.managers[len(tt.managers)-1]) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

// RFC0010 Requirement 10, and the flow it serves: a site-loss plan refuses
// an old primary that answers as primary and names tack hibernate; once a
// Hibernate run stopped it, the plan goes on and notes nothing about it.
func TestSiteLossAfterHibernate(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	siteLoss := func() (*engine.Plan, error) {
		return f.env("b").MakePlan(ctx, engine.Request{
			Run: "run-2", Workload: f.w.Name, Spec: &f.w.Spec,
			Request: driver.Request{From: "a", To: "b", Mode: failoverv1.ModeSiteLoss},
		})
	}
	if _, err := siteLoss(); err == nil || !strings.Contains(err.Error(), "tack hibernate a") {
		t.Fatalf("err %v, want a refusal that names tack hibernate a", err)
	}
	p, err := f.oneSite("a", failoverv1.ModeHibernate, "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.env("a").Start(ctx, p.SiteFailover, engine.Options{Yes: true}); err != nil {
		t.Fatal(err)
	}
	p, err = siteLoss()
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(p.Notes, func(n string) bool { return strings.Contains(n, "is not hibernated") }) {
		t.Errorf("notes %q", p.Notes)
	}
}
