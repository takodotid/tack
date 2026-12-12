//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"
)

// TestHibernateAndRehydrate stops the primary's site with tack hibernate on
// real CloudNativePG and Flux, and starts it again with tack rehydrate
// ([RFC#0010] Requirements 3 to 5). It runs after the scenarios of
// e2e_test.go, at the site that is primary then.
func TestHibernateAndRehydrate(t *testing.T) {
	site := ""
	for _, s := range sites {
		if jsonpath(t, s, "cluster", clusterName(s), "{.spec.replica.primary}") == clusterName(s) {
			site = s
		}
	}
	if site == "" {
		t.Fatal("no site declares itself primary")
	}
	cluster, pooler := clusterName(site), poolerName(site)
	out := tackOK(t, "hibernate", site, "-f", workload, "--dry-run")
	for _, want := range []string{"hibernate-" + site, "pause-" + site, "reconcile-" + site, "kept-hibernate-" + site, "wait-hibernated-" + site, "Nothing was changed"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q", want)
		}
	}

	run := createdRun(t, tackOK(t, "hibernate", site, "-f", workload, "--yes"))
	if state, reason := runStatus(latestRun(t, site)); state != "Succeeded" {
		t.Fatalf("run %s: state %s, reason %s", run, state, reason)
	}
	if got := jsonpath(t, site, "cluster", cluster, `{.metadata.annotations.cnpg\.io/hibernation}`); got != "on" {
		t.Errorf("hibernation %q, want on", got)
	}
	if got := jsonpath(t, site, "pooler", pooler, "{.spec.pgbouncer.paused}"); got != "true" {
		t.Errorf("Pooler paused %q, want true", got)
	}
	// The field belongs to Tack's field manager, which Flux's cleanup leaves.
	managers := kubectl(t, site, "-n", ns, "get", "cluster", cluster, "--show-managed-fields", "-o",
		`jsonpath={range .metadata.managedFields[*]}{.manager}={.fieldsV1}{"\n"}{end}`)
	owned := false
	for _, l := range strings.Split(managers, "\n") {
		if strings.Contains(l, `f:cnpg.io/hibernation`) {
			if !strings.HasPrefix(l, "tack=") {
				t.Errorf("hibernation managed by %s", strings.SplitN(l, "=", 2)[0])
			}
			owned = true
		}
	}
	if !owned {
		t.Errorf("no field manager owns the hibernation:\n%s", managers)
	}
	// The Pooler's Pods carry the Cluster's label too: only the instances stop.
	var instances []string
	for _, p := range strings.Fields(kubectl(t, site, "-n", ns, "get", "pods", "-l", "cnpg.io/cluster="+cluster, "-o", "name")) {
		if !strings.Contains(p, pooler) {
			instances = append(instances, p)
		}
	}
	if len(instances) > 0 {
		t.Errorf("Pods of a hibernated Cluster: %v", instances)
	}

	tackOK(t, "rehydrate", site, "-f", workload, "--yes")
	if state, reason := runStatus(latestRun(t, site)); state != "Succeeded" {
		t.Fatalf("rehydrate: state %s, reason %s", state, reason)
	}
	// A removed pause reads false: the field has a default.
	if got := jsonpath(t, site, "pooler", pooler, "{.spec.pgbouncer.paused}"); got == "true" {
		t.Error("Pooler still paused after the rehydrate")
	}
	eventually(t, 5*time.Minute, "site "+site+" is a healthy primary again", func() string {
		p := jsonpath(t, site, "cluster", cluster, "{.status.phase}")
		ip := jsonpath(t, site, "cluster", cluster, "{.status.instancesReportedState.*.isPrimary}")
		if p != "Cluster in healthy state" || !strings.Contains(ip, "true") {
			return "phase " + p + ", isPrimary " + ip
		}
		return ""
	})
	psql(t, site, "create table if not exists marks (id text primary key)")
	psql(t, site, "insert into marks values ('after-rehydrate') on conflict do nothing")
}
