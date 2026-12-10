package engine

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	failoverv1 "github.com/takodotid/tack/api/v1"
	"github.com/takodotid/tack/internal/driver"
	"github.com/takodotid/tack/internal/kube"
	"github.com/takodotid/tack/internal/redact"
	"github.com/takodotid/tack/internal/version"
)

// LabelWorkload carries the workload's name on its SiteFailover objects.
const LabelWorkload = "failover.tako.id/workload"

// GitCommitRef is the placeholder for the run's own commit.
const GitCommitRef = "$(git.commit)"

// Request is what the operator asked for.
type Request struct {
	// Run names the SiteFailover.
	Run string
	// Workload is the Workload's name.
	Workload string
	// Spec is the Workload's spec, defaulted and validated.
	Spec *failoverv1.WorkloadSpec
	driver.Request
}

// Plan is a SiteFailover ready to run, and what was read to make it.
type Plan struct {
	SiteFailover *failoverv1.SiteFailover
	Topology     *driver.Topology
	// Notes are facts the operator should see before approving.
	Notes []string

	// checks are the plan's checks of each site; Recheck reuses them.
	checks *SiteChecks
	// runs are the names of the runs the plan found.
	runs map[string]bool
}

// Inputs is everything Compose needs. Reading the clusters and Git fills it.
type Inputs struct {
	Request
	Topology *driver.Topology
	// Owners maps site, then object, to the Kustomization that applies it.
	// Sites that were unreachable have no entry.
	Owners map[string]map[failoverv1.ObjectRef]failoverv1.ObjectKey
	// Failover are the driver's steps.
	Failover []failoverv1.Step
	// FollowUps are the driver's follow-ups.
	FollowUps []failoverv1.FollowUp
	// GitChanges are the resolved Git changes.
	GitChanges []failoverv1.GitChange
	// Fingerprints identify the cluster of each site that answered.
	Fingerprints []failoverv1.SiteFingerprint
}

// ErrNoFrom is returned when the request names no from site and the to
// site declares no other site primary.
var ErrNoFrom = errors.New("pass --from")

// MakePlan reads the sites and Git, and composes the plan. It changes
// nothing. Without req.From, from is the site that to declares primary.
// The plan and its search for runs share one set of checks per site.
func (e *Env) MakePlan(ctx context.Context, req Request) (*Plan, error) {
	if err := checkRequest(req); err != nil {
		return nil, err
	}
	if !req.Mode.Switches() {
		return e.makeHibernation(ctx, req)
	}
	if err := e.Driver.Validate(req.Spec); err != nil {
		return nil, err
	}
	checks := e.SiteChecks(req.Mode, req.To)
	topo, err := e.discover(ctx, req.Spec, checks)
	if err != nil {
		if req.Mode == failoverv1.ModeSiteLoss && kube.Retryable(err) && !kube.IsUnreachable(err) {
			// An answer 5xx or 429 is an answer, also from a load balancer
			// in front of a lost site: Tack does not count the site as lost.
			// The runbook has the way on.
			return nil, fmt.Errorf("%w. A site whose API answers, even with an error, is not counted as lost. If the site is lost and something in front of it still answers, such as a load balancer, see %s", err, version.DocLink("docs/runbooks/site-loss.md#when-tack-refuses-the-lost-site"))
		}
		return nil, err
	}
	to, _ := topo.Site(req.To)
	if to == nil || !to.Reachable {
		return nil, fmt.Errorf("site %q must be reachable to become primary", req.To)
	}
	if req.From == "" {
		if to.DeclaredPrimary == "" || to.DeclaredPrimary == req.To {
			return nil, fmt.Errorf("site %s declares %q primary; %w", req.To, to.DeclaredPrimary, ErrNoFrom)
		}
		req.From = to.DeclaredPrimary
		if err := checkRequest(req); err != nil {
			return nil, err
		}
	}
	if req.Mode == failoverv1.ModePlanned {
		if from, _ := topo.Site(req.From); from == nil || !from.Reachable {
			return nil, fmt.Errorf("site %q is unreachable: a planned switchover needs it; use --mode site-loss if the site is lost", req.From)
		}
	}
	in := Inputs{Request: req, Topology: topo, Owners: map[string]map[failoverv1.ObjectRef]failoverv1.ObjectKey{}}
	var notes []string
	if req.Mode == failoverv1.ModeSiteLoss {
		notes = append(notes, fmt.Sprintf("site loss: Tack cannot tell a lost site from one cut off from this host. If site %s still runs, it stays primary until Flux there applies the run's commit or Tack fences it. Confirm the loss and fence it first: %s", req.From, version.DocLink("docs/runbooks/site-loss.md")))
	}
	seen := map[string]bool{}
	if e.Runs != nil {
		runs, err := e.Runs(ctx, checks)
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			seen[r.Name] = true
		}
		if err := checkRebuilt(req, to, runs, &notes); err != nil {
			return nil, err
		}
	}
	for _, s := range topo.Sites {
		if !s.Reachable {
			// Its runs were not read either: the search shares the
			// plan's checks ([RFC#0009] Requirement 2).
			notes = append(notes, fmt.Sprintf("%s; the steps at site %s wait for it, and the runs whose ledgers are there were not read", s.Error, s.Name))
			continue
		}
		if note := checks.Note(s.Name); note != "" {
			notes = append(notes, note)
		}
		if what := asPrimary(s); what != "" && deferrable(req.Request, s.Name) {
			// The driver did not refuse it; the read before its steps
			// stops the run there ([RFC#0007] Requirement 6).
			notes = append(notes, fmt.Sprintf("site %s %s (%s): the run stops before its first step there and changes nothing at it, until the operator checks it and resumes with --fence %s",
				s.Name, what, s.Summary, s.Name))
		}
		fp, err := e.fingerprint(ctx, s.Name)
		if err != nil {
			return nil, fmt.Errorf("site %s: %w", s.Name, err)
		}
		in.Fingerprints = append(in.Fingerprints, failoverv1.SiteFingerprint{Site: s.Name, KubeSystemUID: fp})
		owners := map[failoverv1.ObjectRef]failoverv1.ObjectKey{}
		for _, obj := range s.Objects {
			o, err := e.Flux.Owner(ctx, s.Name, obj)
			if err != nil {
				return nil, fmt.Errorf("site %s: %s: %w", s.Name, refString(obj), err)
			}
			if o.Helm {
				return nil, fmt.Errorf("site %s: %s is applied by helm-controller; Tack holds only objects that a Flux Kustomization applies", s.Name, refString(obj))
			}
			if o.Kustomization == nil {
				return nil, fmt.Errorf("site %s: %s is not applied by a Flux Kustomization", s.Name, refString(obj))
			}
			owners[obj] = *o.Kustomization
		}
		in.Owners[s.Name] = owners
	}
	in.Failover, in.FollowUps, err = e.Driver.Plan(req.Spec, topo, req.Request)
	if err != nil {
		return nil, err
	}
	if n, ok := e.Driver.(driver.Noter); ok {
		notes = append(notes, n.Notes(req.Spec, topo, req.Request)...)
	}
	changes, err := e.Driver.GitChange(req.Spec, topo, req.Request)
	if err != nil {
		return nil, err
	}
	// One Resolve, so the plan fetches Git once.
	var required []driver.FieldChange
	for _, c := range changes {
		if c.Optional && !e.Git.HasMapping(req.Spec, c) {
			notes = append(notes, fmt.Sprintf("Git: no mapping for %s of %s at site %s: Tack leaves it as Git has it; the check before release stops the run if Git sets it",
				c.Field, refString(c.Object), c.Site))
			continue
		}
		required = append(required, c)
	}
	in.GitChanges, err = e.Git.Resolve(ctx, req.Spec, required)
	if err != nil {
		if in.GitChanges == nil {
			return nil, err
		}
		if req.Mode == failoverv1.ModePlanned {
			return nil, fmt.Errorf("Git cannot be read (%v): a planned switchover needs Git; break-glass is for a site loss", err)
		}
		notes = append(notes, fmt.Sprintf("Git: %v; the Git step waits for Git (break-glass)", err))
	}
	sf, err := Compose(in)
	if err != nil {
		return nil, err
	}
	return &Plan{SiteFailover: sf, Topology: topo, Notes: notes, checks: checks, runs: seen}, nil
}

// discover reads every site of spec through c, as the driver's Discover
// does, once CheckAhead started the check of every site at once
// ([RFC#0007] Requirement 10).
func (e *Env) discover(ctx context.Context, spec *failoverv1.WorkloadSpec, c kube.Clients) (*driver.Topology, error) {
	defer CheckAhead(ctx, c, spec)()
	return e.Driver.Discover(ctx, spec, c)
}

// ErrStalePlan is returned by Recheck when the sites changed since the
// plan was made.
var ErrStalePlan = errors.New("the plan is stale")

// Recheck reads the sites again once the operator confirmed a plan, and
// refuses it when they changed since it was made: a confirmation can take
// any time, and another run may have switched the workload meanwhile
// ([RFC#0009] Requirement 13). It reuses the plan's checks, so a site that
// did not answer the plan is not checked again, and changes nothing.
func (e *Env) Recheck(ctx context.Context, p *Plan) error {
	sf := p.SiteFailover
	spec := &sf.Spec.Workload.Spec
	stale := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s. Nothing was changed; plan again", ErrStalePlan, fmt.Sprintf(format, a...))
	}
	checks := p.checks
	if checks == nil {
		checks = e.SiteChecks(sf.Spec.Mode, sf.Spec.To)
	}
	topo, err := e.discover(ctx, spec, checks)
	if err != nil {
		return stale("the sites could not be read again: %v", err)
	}
	for _, was := range p.Topology.Sites {
		now, ok := topo.Site(was.Name)
		if !ok {
			return stale("site %s is no longer in the topology", was.Name)
		}
		if diff := siteChanges(was, *now); diff != "" {
			return stale("site %s changed since the plan: %s", was.Name, diff)
		}
	}
	if !sf.Spec.Mode.Switches() {
		if err := refuseRehydrate(topo, RequestOf(sf)); err != nil {
			return stale("the plan is no longer allowed: %v", err)
		}
	} else if _, _, err := e.Driver.Plan(spec, topo, RequestOf(sf)); err != nil {
		return stale("the plan is no longer allowed: %v", err)
	}
	for _, f := range sf.Spec.Fingerprints {
		uid, err := e.fingerprint(ctx, f.Site)
		if err != nil {
			return stale("site %s could not be read again: %v", f.Site, err)
		}
		if uid != f.KubeSystemUID {
			return stale("site %s now reaches another cluster: kube-system UID %s, the plan read %s", f.Site, uid, f.KubeSystemUID)
		}
	}
	if e.Runs != nil {
		runs, err := e.Runs(ctx, checks)
		if err != nil {
			return stale("the workload's runs could not be read again: %v", err)
		}
		for _, r := range runs {
			// A run abandoned before it recorded its start ran no step,
			// so the sites are as the plan read them.
			if !p.runs[r.Name] && !(r.Status.State == "" && r.Status.Abandoned != nil) {
				return stale("run %s of the workload started after the plan was made", r.Name)
			}
		}
	}
	return nil
}

// siteChanges lists what differs between two reads of a site, among what
// the driver's checks use; the summary is left out.
func siteChanges(was, now driver.SiteState) string {
	var out []string
	add := func(what string, a, b any) {
		if !reflect.DeepEqual(a, b) {
			out = append(out, fmt.Sprintf("%s was %v, is %v", what, a, b))
		}
	}
	add("reachable", was.Reachable, now.Reachable)
	add("role", was.Role, now.Role)
	add("declared primary", orNone(was.DeclaredPrimary), orNone(now.DeclaredPrimary))
	add("healthy", was.Healthy, now.Healthy)
	add("created", was.Created.UTC(), now.Created.UTC())
	keys := map[string]bool{}
	for k := range was.Facts {
		keys[k] = true
	}
	for k := range now.Facts {
		keys[k] = true
	}
	var names []string
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		add(k, fmt.Sprintf("%q", was.Facts[k]), fmt.Sprintf("%q", now.Facts[k]))
	}
	return strings.Join(out, ", ")
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// FollowUpRebuild is the follow-up that asks the operator to recreate a
// site's member.
const FollowUpRebuild = "Rebuild"

// checkRebuilt refuses a planned run to a site whose member an earlier run
// left to rebuild, until the member was created again ClockSkew or more
// after that run started ([RFC#0003] Requirement 14). The member's creation
// comes from the target's API server and startedAt from the clock of the
// host that ran the run, so the margin always applies to startedAt. The
// ledger's creation, the fallback when startedAt is unset, comes from the
// API server of the run's To site: at the target it is the same clock and
// takes no margin. The workload's status cannot tell such a member from a
// healthy replica.
func checkRebuilt(req Request, to *driver.SiteState, runs []failoverv1.SiteFailover, notes *[]string) error {
	for _, r := range runs {
		started, margin := r.CreationTimestamp.Time, ClockSkew
		switch {
		case r.Status.StartedAt != nil:
			started = r.Status.StartedAt.Time
		case r.Spec.To == req.To:
			margin = 0
		}
		for _, f := range r.Status.FollowUps {
			if f.Site != req.To || f.Action != FollowUpRebuild {
				continue
			}
			if !to.Created.IsZero() && rebuiltAfter(to.Created, started, margin) {
				continue
			}
			msg := fmt.Sprintf("run %s left site %s to rebuild (%s), and its member was not created again since", r.Name, req.To, f.Reason)
			if req.Mode == failoverv1.ModePlanned {
				return fmt.Errorf("%s: rebuild it before a planned switchover (%s)", msg, version.DocLink("docs/runbooks/rebuild-old-primary.md"))
			}
			*notes = append(*notes, msg)
		}
	}
	return nil
}

// rebuiltAfter tells whether a member created at created counts as created
// again after started: margin or more later, or with no margin, later.
func rebuiltAfter(created, started time.Time, margin time.Duration) bool {
	if margin == 0 {
		return created.After(started)
	}
	return !created.Before(started.Add(margin))
}

// checkRequest checks the request. An empty From is checked once MakePlan
// has filled it. A Hibernate or Rehydrate run acts at To alone, so its From
// is To or empty.
func checkRequest(req Request) error {
	switch {
	case !req.Mode.Switches() && req.From != "" && req.From != req.To:
		return fmt.Errorf("a %s run acts at one site: from %q differs from to %q", req.Mode, req.From, req.To)
	case req.Mode.Switches() && req.From == req.To:
		return fmt.Errorf("from and to are the same site %q", req.To)
	}
	var names []string
	for _, s := range req.Spec.Sites {
		names = append(names, s.Name)
	}
	check := []string{req.From, req.To}
	if req.From == "" {
		check = check[1:]
	}
	for _, n := range check {
		found := false
		for _, s := range names {
			found = found || s == n
		}
		if !found {
			return fmt.Errorf("site %q is not in workload %q (sites: %s)", n, req.Workload, strings.Join(names, ", "))
		}
	}
	switch req.Mode {
	case failoverv1.ModePlanned, failoverv1.ModeSiteLoss, failoverv1.ModeHibernate, failoverv1.ModeRehydrate:
	default:
		return fmt.Errorf("unknown mode %q", req.Mode)
	}
	return nil
}

// Compose builds the SiteFailover from its inputs. It reads nothing, so the
// same inputs always give the same plan.
func Compose(in Inputs) (*failoverv1.SiteFailover, error) {
	spec := in.Spec
	fluxTimeout := spec.Timeouts.Flux.DeepCopy()
	var steps []failoverv1.Step
	add := func(s failoverv1.Step) {
		s.Deferrable = deferrable(in.Request.Request, s.Site)
		steps = append(steps, s)
	}
	sites := in.Topology.Sites
	if !in.Mode.Switches() {
		// The driver's steps at one site, and no Hold, Git or Release
		// ([RFC#0010] Requirement 1).
		for _, s := range in.Failover {
			s.Phase = failoverv1.PhaseFailover
			add(s)
		}
		return ledger(in, steps)
	}

	// Hold.
	for _, s := range sites {
		if len(s.Objects) == 0 {
			continue
		}
		owners := in.Owners[s.Name]
		for _, obj := range s.Objects {
			st := &failoverv1.ObjectStep{Object: obj}
			if k, ok := owners[obj]; ok {
				k := k
				st.Kustomization = &k
			}
			add(failoverv1.Step{
				ID: stepID("hold", s.Name, obj), Phase: failoverv1.PhaseHold, Type: failoverv1.StepHold, Site: s.Name,
				Description: fmt.Sprintf("hold %s at site %s: Flux stops applying it", refString(obj), s.Name),
				Hold:        st,
			})
		}
		add(failoverv1.Step{
			ID: "reconcile-hold-" + s.Name, Phase: failoverv1.PhaseHold, Type: failoverv1.StepReconcile, Site: s.Name,
			Description: fmt.Sprintf("reconcile Flux at site %s, so no apply started before the hold is still in flight", s.Name),
			Reconcile:   &failoverv1.ReconcileStep{Kustomizations: uniqueOwners(owners), Timeout: *fluxTimeout},
		})
	}

	// Failover.
	for _, s := range in.Failover {
		s.Phase = failoverv1.PhaseFailover
		add(s)
	}

	// Promote to GitOps.
	if len(in.GitChanges) == 0 {
		return nil, fmt.Errorf("the driver returned no Git change")
	}
	add(failoverv1.Step{
		ID: "git-commit", Phase: failoverv1.PhasePromoteToGitOps, Type: failoverv1.StepGit,
		Description: fmt.Sprintf("commit the live state to %s branch %s", redact.Text(spec.Git.URL), spec.Git.Branch),
		Git: &failoverv1.GitStep{
			Changes: in.GitChanges,
			Message: commitMessage(in.Workload, in.From, in.To, in.Mode, in.Run),
		},
	})
	for _, s := range sites {
		if len(s.Objects) == 0 {
			continue
		}
		add(failoverv1.Step{
			ID: "reconcile-git-" + s.Name, Phase: failoverv1.PhasePromoteToGitOps, Type: failoverv1.StepReconcile, Site: s.Name,
			Description: fmt.Sprintf("wait for Flux at site %s to apply the run's commit (held objects stay as they are)", s.Name),
			Reconcile:   &failoverv1.ReconcileStep{Kustomizations: uniqueOwners(in.Owners[s.Name]), Revision: GitCommitRef, Timeout: *fluxTimeout},
		})
	}

	// Release.
	for _, s := range sites {
		if len(s.Objects) == 0 {
			continue
		}
		owners := in.Owners[s.Name]
		fields := siteFields(in.GitChanges, s.Name)
		add(failoverv1.Step{
			ID: "verify-git-" + s.Name, Phase: failoverv1.PhaseRelease, Type: failoverv1.StepVerifyGit, Site: s.Name,
			Description: fmt.Sprintf("check at site %s that Git, as Flux renders it, equals live", s.Name),
			VerifyGit:   &failoverv1.VerifyStep{Objects: s.Objects, Fields: fields},
		})
		for _, obj := range s.Objects {
			st := &failoverv1.ObjectStep{Object: obj}
			if k, ok := owners[obj]; ok {
				k := k
				st.Kustomization = &k
			}
			add(failoverv1.Step{
				ID: stepID("release", s.Name, obj), Phase: failoverv1.PhaseRelease, Type: failoverv1.StepRelease, Site: s.Name,
				Description: fmt.Sprintf("release %s at site %s: Flux applies it again", refString(obj), s.Name),
				Release:     st,
			})
		}
		add(failoverv1.Step{
			ID: "reconcile-release-" + s.Name, Phase: failoverv1.PhaseRelease, Type: failoverv1.StepReconcile, Site: s.Name,
			Description: fmt.Sprintf("reconcile Flux at site %s with the released objects", s.Name),
			Reconcile:   &failoverv1.ReconcileStep{Kustomizations: uniqueOwners(owners), Revision: GitCommitRef, Timeout: *fluxTimeout},
		})
		add(failoverv1.Step{
			ID: "verify-noop-" + s.Name, Phase: failoverv1.PhaseRelease, Type: failoverv1.StepVerifyNoop, Site: s.Name,
			Description: fmt.Sprintf("check at site %s that Flux changed nothing", s.Name),
			VerifyNoop:  &failoverv1.VerifyStep{Objects: s.Objects, Fields: fields},
		})
	}
	if spec.Routing != nil && spec.Routing.Strait != nil {
		expected := ""
		for _, m := range spec.Routing.Strait.Members {
			if m.Site == in.To {
				expected = m.Member
			}
		}
		if expected == "" {
			return nil, fmt.Errorf("spec.routing.strait.members has no member for site %q", in.To)
		}
		for _, svc := range spec.Routing.Strait.Services {
			add(failoverv1.Step{
				ID: "routing-" + svc.Site, Phase: failoverv1.PhaseRelease, Type: failoverv1.StepRouting, Site: svc.Site,
				Description: fmt.Sprintf("wait for Strait at site %s to route %s/%s to member %s only", svc.Site, svc.Namespace, svc.Name, expected),
				Routing: &failoverv1.RoutingStep{
					Service:  failoverv1.ObjectKey{Namespace: svc.Namespace, Name: svc.Name},
					Expected: expected,
					Timeout:  *spec.Timeouts.Routing.DeepCopy(),
				},
			})
		}
	}

	return ledger(in, steps)
}

// ledger builds the SiteFailover of a plan's steps.
func ledger(in Inputs, steps []failoverv1.Step) (*failoverv1.SiteFailover, error) {
	seen := map[string]bool{}
	for _, s := range steps {
		if seen[s.ID] {
			return nil, fmt.Errorf("step ID %q is repeated", s.ID)
		}
		seen[s.ID] = true
	}
	spec := in.Spec
	sf := &failoverv1.SiteFailover{
		TypeMeta: metav1.TypeMeta{APIVersion: failoverv1.GroupVersion.String(), Kind: "SiteFailover"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      in.Run,
			Namespace: spec.Ledger.Namespace,
			Labels:    map[string]string{LabelWorkload: in.Workload},
		},
		Spec: failoverv1.SiteFailoverSpec{
			Workload:     failoverv1.WorkloadSnapshot{Name: in.Workload, Spec: *spec.DeepCopy()},
			Mode:         in.Mode,
			From:         in.From,
			To:           in.To,
			Steps:        steps,
			Fingerprints: in.Fingerprints,
			AcceptBehind: in.AcceptBehind,
		},
		Status: failoverv1.SiteFailoverStatus{FollowUps: in.FollowUps},
	}
	return sf, nil
}

// deferrable tells whether the steps of a site can wait for it ([RFC#0002]):
// every site but to, and but from in a Planned run.
func deferrable(req driver.Request, site string) bool {
	if site == "" || site == req.To {
		return false
	}
	return !(req.Mode == failoverv1.ModePlanned && site == req.From)
}

// commitMessage is the message of the run's commit. It names the run, so a
// renamed run gets a new one.
func commitMessage(workload, from, to string, mode failoverv1.Mode, run string) string {
	return fmt.Sprintf("tack: %s primary %s to %s (%s)\n\nRun %s, mode %s.", workload, from, to, strings.ToLower(string(mode)), run, mode)
}

// fingerprint reads the fingerprint of a site's cluster. The site has just
// answered its check, so a read that gets no answer, or a 5xx or 429, is a
// blip: it is repeated with the pauses of the site's checks, up to 3 reads
// in all. A read whose last try got no answer returns a
// kube.UnreachableError.
func (e *Env) fingerprint(ctx context.Context, site string) (string, error) {
	c, err := e.Clients.Client(site)
	if err != nil {
		return "", err
	}
	waits := e.ReachWaits
	if waits == nil {
		waits = DefaultReachWaits
	}
	for n := 1; ; n++ {
		uid, err := kube.Fingerprint(ctx, c)
		switch {
		case err == nil:
			if n > 1 {
				e.printf("  answered  site %s, the read of its cluster's identity, on try %d of %d\n", site, n, len(waits)+1)
			}
			return uid, nil
		case !kube.Transient(err) || ctx.Err() != nil:
			return "", err
		case n > len(waits) && kube.NoAnswer(err):
			return "", &kube.UnreachableError{Err: fmt.Errorf("no answer to %d reads: %w", n, err)}
		case n > len(waits):
			return "", fmt.Errorf("%d reads: %w", n, err)
		}
		e.printf("  retry     site %s, the read of its cluster's identity, try %d of %d (%v); next in %s\n", site, n, len(waits)+1, err, waits[n-1])
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(waits[n-1]):
		}
	}
}

// Fingerprint returns the fingerprint the run recorded for a site: in its
// spec when the site answered the plan, else in its status once a process
// read it. ok is false when neither has it.
func Fingerprint(sf *failoverv1.SiteFailover, site string) (uid string, ok bool) {
	for _, list := range [][]failoverv1.SiteFingerprint{sf.Spec.Fingerprints, sf.Status.Fingerprints} {
		for _, f := range list {
			if f.Site == site {
				return f.KubeSystemUID, true
			}
		}
	}
	return "", false
}

func stepID(verb, site string, obj failoverv1.ObjectRef) string {
	return strings.ToLower(fmt.Sprintf("%s-%s-%s-%s", verb, site, obj.Kind, obj.Name))
}

func refString(o failoverv1.ObjectRef) string {
	return fmt.Sprintf("%s %s/%s", o.Kind, o.Namespace, o.Name)
}

func uniqueOwners(owners map[failoverv1.ObjectRef]failoverv1.ObjectKey) []failoverv1.ObjectKey {
	set := map[failoverv1.ObjectKey]bool{}
	for _, k := range owners {
		set[k] = true
	}
	var out []failoverv1.ObjectKey
	for k := range set {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func siteFields(changes []failoverv1.GitChange, site string) []failoverv1.ObjectField {
	var out []failoverv1.ObjectField
	for _, c := range changes {
		if c.Site == site {
			out = append(out, failoverv1.ObjectField{Object: c.Object, Field: c.Field})
		}
	}
	return out
}
