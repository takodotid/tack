package cnpg

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	failoverv1 "github.com/takodotid/tack/api/v1"
	"github.com/takodotid/tack/internal/driver"
	"github.com/takodotid/tack/internal/engine"
)

// RFC0010 Requirements 3 and 4: each patch names only its field, and each
// condition reads what CloudNativePG and Flux leave on the objects.
func TestHibernationConditionsReadTheObjects(t *testing.T) {
	w := spec3()
	w.Timeouts.Flux = &metav1.Duration{Duration: time.Minute}
	hibernated := map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{AnnotationHibernation: "on"}},
		"spec":     map[string]any{"pgbouncer": map[string]any{"paused": true}},
		"status": map[string]any{"conditions": []any{
			map[string]any{"type": "ContinuousArchiving", "status": "True"},
			map[string]any{"type": "cnpg.io/hibernation", "status": "True"},
		}},
	}
	running := map[string]any{"status": map[string]any{"conditions": []any{
		map[string]any{"type": "cnpg.io/hibernation", "status": "False"},
	}}}
	holds := func(s failoverv1.Step, obj map[string]any) bool {
		for _, c := range s.Wait.Conditions {
			got, err := engine.JSONPath(obj, c.JSONPath)
			if err != nil {
				t.Fatalf("step %s: %v", s.ID, err)
			}
			if (c.Operator == failoverv1.OpEquals) != (got == c.Value) {
				return false
			}
		}
		return true
	}
	for _, mode := range []failoverv1.Mode{failoverv1.ModeHibernate, failoverv1.ModeRehydrate} {
		h, err := Driver{}.Hibernation(w, "a", mode)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range h.Steps {
			if s.Patch == nil {
				continue
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(s.Patch.Merge), &body); err != nil {
				t.Fatalf("step %s: %v", s.ID, err)
			}
			if len(body) != 1 {
				t.Errorf("step %s patches %v", s.ID, body)
			}
		}
		waits := append(append(h.Kept, h.After...), h.Steps...)
		for _, s := range waits {
			if s.Wait == nil {
				continue
			}
			want, other := hibernated, running
			if mode == failoverv1.ModeRehydrate {
				want, other = running, hibernated
			}
			if !holds(s, want) || holds(s, other) {
				t.Errorf("%s: step %s does not tell the two states apart", mode, s.ID)
			}
		}
		if len(h.Fields) != 2 {
			t.Errorf("%s: fields %v", mode, h.Fields)
		}
	}
}

// A site without a Pooler gets only the Cluster's steps.
func TestHibernationWithoutPooler(t *testing.T) {
	w := spec3()
	w.Timeouts.Flux = &metav1.Duration{Duration: time.Minute}
	w.Sites[0].CNPG.Pooler = nil
	h, err := Driver{}.Hibernation(w, "a", failoverv1.ModeHibernate)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range append(append(h.Steps, h.Kept...), h.After...) {
		if strings.Contains(s.ID, "pause") {
			t.Errorf("step %s at a site without a Pooler", s.ID)
		}
	}
}

// RFC0010 Requirement 10.
func TestSiteLossNotesFromNotHibernated(t *testing.T) {
	r := driver.Request{From: "a", To: "b", Mode: failoverv1.ModeSiteLoss}
	for _, tt := range []struct {
		name  string
		from  driver.SiteState
		noted bool
	}{
		{"answers, not hibernated", driver.SiteState{Name: "a", Reachable: true, Facts: map[string]string{factCluster: "pg-a"}}, true},
		{"answers, hibernated", driver.SiteState{Name: "a", Reachable: true, Facts: map[string]string{factCluster: "pg-a", factHibernation: "on"}}, false},
		{"lost", driver.SiteState{Name: "a"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			n := hibernationNote(&driver.Topology{Sites: []driver.SiteState{tt.from}}, r)
			if (n != "") != tt.noted || tt.noted && !strings.Contains(n, "tack hibernate a") {
				t.Errorf("note %q", n)
			}
		})
	}
}
