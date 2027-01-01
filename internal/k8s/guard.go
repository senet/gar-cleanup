// Package k8s finds out which images Kubernetes workloads use, so that they are
// never deleted, whatever the policy says.
package k8s

import "context"

// Guard finds the images that Kubernetes workloads use.
type Guard interface {
	// InUse returns the images in use. It must return an error if it can't see
	// all of them, because the engine may delete whatever is missing.
	InUse(ctx context.Context) (*Images, error)
}

// NoopGuard is a Guard that never protects any image. The engine treats it as
// no guard at all.
type NoopGuard struct{}

// InUse returns an empty set.
func (NoopGuard) InUse(context.Context) (*Images, error) {
	return &Images{}, nil
}

var (
	_ Guard = NoopGuard{}
	_ Guard = (*ClusterGuard)(nil)
)
