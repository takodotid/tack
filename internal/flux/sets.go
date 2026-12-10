package flux

import (
	"context"
	"fmt"

	failoverv1 "github.com/takodotid/tack/api/v1"
	"github.com/takodotid/tack/internal/driver"
)

// GitSets renders the Kustomization ks at site from the repository checked
// out at dir, as Flux would, and returns each of fields that the rendered
// objects set, as "<object>: <field>" ([RFC#0010] Requirement 6). An object
// the render lacks sets no field.
func (f *Flux) GitSets(ctx context.Context, site string, ks failoverv1.ObjectKey, fields []driver.Field, dir string) ([]string, error) {
	c, err := f.Clients.Client(site)
	if err != nil {
		return nil, err
	}
	k, err := getKind(ctx, c, KustomizationGVK, ks)
	if err != nil {
		return nil, err
	}
	var refs []failoverv1.ObjectRef
	for _, fd := range fields {
		refs = append(refs, fd.Object)
	}
	r, err := render(ctx, c, k, dir, refs)
	if err != nil {
		return nil, err
	}
	var set []string
	for _, fd := range fields {
		obj, ok := r.Objects[refID(fd.Object)]
		if !ok {
			continue
		}
		var p path
		for _, key := range fd.Path {
			p = p.child(key)
		}
		if _, ok := lookup(obj.Object, p); ok {
			set = append(set, fmt.Sprintf("%s: %s", refString(fd.Object), fd))
		}
	}
	return set, nil
}
