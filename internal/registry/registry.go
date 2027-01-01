// Package registry defines the interface for container registry operations.
package registry

import (
	"context"
	"time"
)

// Image represents a registry image with its tags and digest.
type Image struct {
	// Name is the registry's own identifier for the image, which the client
	// uses to delete it.
	Name string
	// Repository is the full repository path, e.g.
	// us-central1-docker.pkg.dev/my-project/my-repo/my-image
	Repository string
	// Digest is the content-addressable sha256 digest.
	Digest string
	// Children are the digests this image points to: the per-platform images of
	// a multi-arch image. They usually have no tags of their own.
	Children []string
	// Attached is true for signatures, SBOMs and similar artifacts that refer to
	// another image. They usually have no tags, but aren't leftovers.
	Attached bool
	// Tags associated with this digest.
	Tags []string
	// PushedAt is the time the image was pushed.
	PushedAt time.Time
	// SizeBytes is the compressed image size in bytes.
	SizeBytes int64
}

// Package returns the image's name within its repository, such as my-image or
// team/my-image. If Name doesn't say, it returns the full path.
func (img Image) Package() string {
	if _, image, _, err := parseName(img.Name); err == nil {
		return image
	}
	return img.Repository
}

// Client is the interface for interacting with a container registry.
type Client interface {
	// ListRepositories returns all repository paths under the given parent.
	ListRepositories(ctx context.Context, parent string) ([]string, error)
	// ListImages returns all images in a repository. It must fill in Children
	// for every multi-arch image, or return an error if it can't, because the
	// engine would otherwise delete the per-platform images as untagged.
	ListImages(ctx context.Context, repository string) ([]Image, error)
	// DeleteImage removes an image and its tags from the registry, in one step so
	// that a failure leaves both in place. It must fail if the image's tags have
	// changed since it was listed, because the policy judged the old ones.
	// If dryRun is true, the deletion is logged but not executed.
	DeleteImage(ctx context.Context, img Image, dryRun bool) error
}
