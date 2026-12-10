package cnpg

import (
	"fmt"

	failoverv1 "github.com/takodotid/tack/api/v1"
	"github.com/takodotid/tack/internal/driver"
)

// AnnotationHibernation hibernates a Cluster when "on": CloudNativePG
// deletes its Pods and keeps its PVCs ([RFC#0010]).
const AnnotationHibernation = "cnpg.io/hibernation"

// factHibernation is the Cluster's hibernation annotation.
const factHibernation = "hibernation"

// hibernationCondition is the status of the Cluster's condition
// cnpg.io/hibernation.
const hibernationCondition = `{.status.conditions[?(@.type=="cnpg.io/hibernation")].status}`

var (
	pathHibernation = []string{"metadata", "annotations", AnnotationHibernation}
	pathPaused      = []string{"spec", "pgbouncer", "paused"}
)

// Hibernation implements driver.Hibernator ([RFC#0010] Requirements 3
// and 4).
func (Driver) Hibernation(w *failoverv1.WorkloadSpec, site string, mode failoverv1.Mode) (*driver.Hibernation, error) {
	s := siteByName(w, site)
	if s == nil || s.CNPG == nil {
		return nil, fmt.Errorf("site %q is not in the workload", site)
	}
	b := &builder{w: w}
	cluster := ClusterRef(s)
	name := s.CNPG.Cluster.Name
	h := &driver.Hibernation{}
	on, yes := jsonString("on"), "true"
	switch mode {
	case failoverv1.ModeHibernate:
		h.Fields = append(h.Fields, driver.Field{Object: cluster, Path: pathHibernation, Value: &on})
		b.patch("hibernate-"+site, s, cluster, "hibernate Cluster "+name+": CloudNativePG deletes its Pods and keeps its volumes",
			fmt.Sprintf(`{"metadata":{"annotations":{%s:"on"}}}`, jsonString(AnnotationHibernation)))
		if s.CNPG.Pooler != nil {
			h.Fields = append(h.Fields, driver.Field{Object: PoolerRef(s), Path: pathPaused, Value: &yes})
			b.patch("pause-"+site, s, PoolerRef(s), "pause Pooler "+s.CNPG.Pooler.Name+": PgBouncer disconnects from PostgreSQL and holds its clients",
				`{"spec":{"pgbouncer":{"paused":true}}}`)
		}
		h.Steps, b.steps = b.steps, nil
		flux := w.Timeouts.Flux.Duration
		b.wait("kept-hibernate-"+site, s, cluster, "check that Flux kept the hibernation of Cluster "+name, flux,
			cond(`{.metadata.annotations.cnpg\.io/hibernation}`, failoverv1.OpEquals, "on"))
		if s.CNPG.Pooler != nil {
			b.wait("kept-pause-"+site, s, PoolerRef(s), "check that Flux kept the pause of Pooler "+s.CNPG.Pooler.Name, flux,
				cond("{.spec.pgbouncer.paused}", failoverv1.OpEquals, yes))
		}
		h.Kept, b.steps = b.steps, nil
		b.wait("wait-hibernated-"+site, s, cluster, "wait until Cluster "+name+" is hibernated", w.Timeouts.Demotion.Duration,
			cond(hibernationCondition, failoverv1.OpEquals, "True"))
		h.After = b.steps
	case failoverv1.ModeRehydrate:
		h.Fields = append(h.Fields, driver.Field{Object: cluster, Path: pathHibernation})
		b.patch("rehydrate-"+site, s, cluster, "rehydrate Cluster "+name+": remove its hibernation, so CloudNativePG runs its Pods again",
			fmt.Sprintf(`{"metadata":{"annotations":{%s:null}}}`, jsonString(AnnotationHibernation)))
		b.wait("wait-rehydrated-"+site, s, cluster, "wait until Cluster "+name+" is no longer hibernated", w.Timeouts.Promotion.Duration,
			cond(hibernationCondition, failoverv1.OpNotEquals, "True"))
		if s.CNPG.Pooler != nil {
			h.Fields = append(h.Fields, driver.Field{Object: PoolerRef(s), Path: pathPaused})
			b.patch("unpause-"+site, s, PoolerRef(s), "resume Pooler "+s.CNPG.Pooler.Name+": remove its pause",
				`{"spec":{"pgbouncer":{"paused":null}}}`)
		}
		h.Steps = b.steps
	default:
		return nil, fmt.Errorf("mode %q neither hibernates nor rehydrates", mode)
	}
	return h, nil
}

// hibernationNote is the note of a site-loss plan whose from site answers
// and is not hibernated ([RFC#0010] Requirement 10).
func hibernationNote(t *driver.Topology, r driver.Request) string {
	from, ok := t.Site(r.From)
	if !ok || !from.Reachable || from.Facts[factHibernation] == "on" {
		return ""
	}
	return fmt.Sprintf("warning: site %s answers, and its Cluster %s is not hibernated. If it still runs, stop it first: tack hibernate %s",
		from.Name, from.Facts[factCluster], from.Name)
}
