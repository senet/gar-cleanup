package k8s_test

import (
	"context"
	"errors"
	"testing"

	"github.com/senet/gar-cleanup/internal/k8s"
)

func TestNoopGuard_ProtectedDigests(t *testing.T) {
	g := k8s.NoopGuard{}
	digests, err := g.ProtectedDigests(context.Background())
	if err != nil {
		t.Fatalf("NoopGuard.ProtectedDigests() returned error: %v", err)
	}
	if len(digests) != 0 {
		t.Errorf("expected empty map, got %v", digests)
	}
}

func TestNoopGuard_ImplementsGuardInterface(t *testing.T) {
	var _ k8s.Guard = k8s.NoopGuard{}
}

func TestClusterGuard_FailsUntilImplemented(t *testing.T) {
	// An empty set without an error would look like "no image is in use".
	g := &k8s.ClusterGuard{Kubeconfigs: []string{"/path/to/kubeconfig"}}
	if _, err := g.ProtectedDigests(context.Background()); !errors.Is(err, k8s.ErrNotImplemented) {
		t.Errorf("got error %v, want ErrNotImplemented", err)
	}
}

func TestClusterGuard_ImplementsGuardInterface(t *testing.T) {
	var _ k8s.Guard = (*k8s.ClusterGuard)(nil)
}
