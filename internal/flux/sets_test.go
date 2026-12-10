package flux

import (
	"context"
	"slices"
	"testing"

	"github.com/takodotid/tack/internal/driver"
)

// RFC0010 Requirement 6: GitSets reports the fields that the rendered
// objects set, by key, so an annotation key with dots and slashes is one
// key.
func TestGitSets(t *testing.T) {
	ks := renderKustomization("./clusters/a")
	f := New(fakeClients{renderClient(ks)})
	set, err := f.GitSets(context.Background(), "a", ksKey, []driver.Field{
		{Object: clusterRef, Path: []string{"metadata", "annotations", "cnpg.io/hibernation"}},
		{Object: clusterRef, Path: []string{"metadata", "annotations", "example.org/site"}},
		{Object: poolerRef, Path: []string{"spec", "pgbouncer", "paused"}},
		{Object: poolerRef, Path: []string{"spec", "instances"}},
	}, repoDir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		refString(clusterRef) + ": metadata.annotations.example.org/site",
		refString(poolerRef) + ": spec.instances",
	}
	if !slices.Equal(set, want) {
		t.Errorf("GitSets = %q, want %q", set, want)
	}
}
