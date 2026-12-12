package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	failoverv1 "github.com/takodotid/tack/api/v1"
	"github.com/takodotid/tack/internal/driver"
	"github.com/takodotid/tack/internal/kube"
)

// makeHibernation reads the sites and composes a Hibernate or Rehydrate
// run at req.To ([RFC#0010]). It changes nothing.
func (e *Env) makeHibernation(ctx context.Context, req Request) (*Plan, error) {
	hib, ok := e.Driver.(driver.Hibernator)
	if !ok {
		return nil, fmt.Errorf("driver %s cannot hibernate a site", e.Driver.Name())
	}
	if err := e.Driver.Validate(req.Spec); err != nil {
		return nil, err
	}
	req.From = req.To
	checks := e.SiteChecks(req.Mode, req.To)
	topo, err := e.discover(ctx, req.Spec, checks)
	if err != nil {
		return nil, err
	}
	site, _ := topo.Site(req.To)
	if site == nil || !site.Reachable {
		return nil, fmt.Errorf("site %q must be reachable for a %s run", req.To, req.Mode)
	}
	if err := refuseRehydrate(topo, req.Request); err != nil {
		return nil, err
	}
	h, err := hib.Hibernation(req.Spec, req.To, req.Mode)
	if err != nil {
		return nil, err
	}
	in := Inputs{Request: req, Topology: topo}
	var notes []string
	seen := map[string]bool{}
	if e.Runs != nil {
		runs, err := e.Runs(ctx, checks)
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			seen[r.Name] = true
		}
	}
	for _, s := range topo.Sites {
		if !s.Reachable {
			notes = append(notes, fmt.Sprintf("%s; the runs whose ledgers are at site %s were not read", s.Error, s.Name))
			continue
		}
		if note := checks.Note(s.Name); note != "" {
			notes = append(notes, note)
		}
		fp, err := e.fingerprint(ctx, s.Name)
		if err != nil {
			return nil, fmt.Errorf("site %s: %w", s.Name, err)
		}
		in.Fingerprints = append(in.Fingerprints, failoverv1.SiteFingerprint{Site: s.Name, KubeSystemUID: fp})
	}
	// The Kustomization that applies each changed object.
	byKs := map[failoverv1.ObjectKey][]driver.Field{}
	var ks []failoverv1.ObjectKey
	for _, f := range h.Fields {
		o, err := e.Flux.Owner(ctx, req.To, f.Object)
		if err != nil {
			return nil, fmt.Errorf("site %s: %s: %w", req.To, refString(f.Object), err)
		}
		if o.Helm {
			return nil, fmt.Errorf("site %s: %s is applied by helm-controller; Tack acts only on objects that a Flux Kustomization applies", req.To, refString(f.Object))
		}
		if o.Kustomization == nil {
			return nil, fmt.Errorf("site %s: %s is not applied by a Flux Kustomization", req.To, refString(f.Object))
		}
		k := *o.Kustomization
		if _, ok := byKs[k]; !ok {
			ks = append(ks, k)
		}
		byKs[k] = append(byKs[k], f)
	}
	switch req.Mode {
	case failoverv1.ModeHibernate:
		note, err := e.gitSets(ctx, req, ks, byKs)
		if err != nil {
			return nil, err
		}
		if note != "" {
			notes = append(notes, note)
		}
	case failoverv1.ModeRehydrate:
		if err := refuseManaged(ctx, checks, req.To, h.Fields); err != nil {
			return nil, err
		}
	}
	in.Failover = hibernationSteps(h, req.To, ks, *req.Spec.Timeouts.Flux)
	sf, err := Compose(in)
	if err != nil {
		return nil, err
	}
	return &Plan{SiteFailover: sf, Topology: topo, Notes: notes, checks: checks, runs: seen}, nil
}

// hibernationSteps puts a Hibernation's steps in run order: its Steps, then,
// when it has Kept, a reconcile of ks and Kept, then After ([RFC#0010]
// Requirement 3).
func hibernationSteps(h *driver.Hibernation, site string, ks []failoverv1.ObjectKey, timeout metav1.Duration) []failoverv1.Step {
	steps := slices.Clone(h.Steps)
	if len(h.Kept) > 0 {
		steps = append(steps, failoverv1.Step{
			ID: "reconcile-" + site, Type: failoverv1.StepReconcile, Site: site,
			Description: fmt.Sprintf("reconcile Flux at site %s after a Git fetch, so it applies the branch head to the changed objects", site),
			Reconcile:   &failoverv1.ReconcileStep{Kustomizations: ks, Timeout: timeout},
		})
		steps = append(steps, h.Kept...)
	}
	return append(steps, h.After...)
}

// gitSets refuses a Hibernate run when Git, as Flux renders it from the
// branch head, sets a field the run sets: Flux would undo it ([RFC#0010]
// Requirement 6). When Git cannot be read, it returns a note instead.
func (e *Env) gitSets(ctx context.Context, req Request, ks []failoverv1.ObjectKey, byKs map[failoverv1.ObjectKey][]driver.Field) (string, error) {
	cannot := func(err error) string {
		return fmt.Sprintf("Git: %v; the plan could not check that Git leaves the changed fields unset. The run's check after Flux reconciles still finds a field that Flux removes", err)
	}
	head, err := e.Git.BranchHead(ctx, req.Spec)
	if err != nil {
		return cannot(err), nil
	}
	dir, err := e.Git.Checkout(ctx, req.Spec, head)
	if err != nil {
		return cannot(err), nil
	}
	var set []string
	for _, k := range ks {
		s, err := e.Flux.GitSets(ctx, req.To, k, byKs[k], dir)
		if err != nil {
			return "", fmt.Errorf("site %s: %w", req.To, err)
		}
		set = append(set, s...)
	}
	if len(set) > 0 {
		return "", fmt.Errorf("Git sets %s at site %s, so Flux would undo the change at its next reconcile. Remove the field from Git first", strings.Join(set, "; "), req.To)
	}
	return "", nil
}

// refuseRehydrate refuses a Rehydrate run while its site's member declares
// itself primary and another site's answers as primary: running it again
// would give two primaries ([RFC#0010] Requirement 8).
func refuseRehydrate(t *driver.Topology, req driver.Request) error {
	if req.Mode != failoverv1.ModeRehydrate {
		return nil
	}
	site, ok := t.Site(req.To)
	if !ok || site.DeclaredPrimary != site.Name {
		return nil
	}
	for _, s := range t.Sites {
		if s.Name != site.Name && s.Reachable && s.Role == driver.RolePrimary {
			return fmt.Errorf("site %s declares itself primary, and site %s answers as primary: rehydrating %s gives two primaries. Fence it first with the run that promoted %s: tack resume RUN --fence %s",
				site.Name, s.Name, site.Name, s.Name, site.Name)
		}
	}
	return nil
}

// refuseManaged refuses a Rehydrate run when a field it removes is also
// managed by a field manager other than Tack's ([RFC#0010] Requirement 7).
func refuseManaged(ctx context.Context, c kube.Clients, site string, fields []driver.Field) error {
	cl, err := c.Client(site)
	if err != nil {
		return err
	}
	for _, f := range fields {
		u := newObject(f.Object)
		if err := cl.Get(ctx, client.ObjectKeyFromObject(u), u); err != nil {
			return fmt.Errorf("site %s: read %s: %w", site, refString(f.Object), err)
		}
		var others []string
		for _, m := range managers(u, f.Path) {
			if m != FieldManager {
				others = append(others, m)
			}
		}
		if len(others) > 0 {
			return fmt.Errorf("site %s: %s of %s is also managed by %s, which set it outside Tack. Remove it with that field manager",
				site, f, refString(f.Object), strings.Join(others, ", "))
		}
	}
	return nil
}

// managers returns the field managers of u that manage the field at p.
func managers(u *unstructured.Unstructured, p []string) []string {
	var out []string
	for _, m := range u.GetManagedFields() {
		if m.FieldsV1 == nil {
			continue
		}
		var cur map[string]any
		if json.Unmarshal(m.FieldsV1.GetRawBytes(), &cur) != nil {
			continue
		}
		found := true
		for _, k := range p {
			next, ok := cur["f:"+k].(map[string]any)
			if !ok {
				found = false
				break
			}
			cur = next
		}
		if found && !slices.Contains(out, m.Manager) {
			out = append(out, m.Manager)
		}
	}
	return out
}
