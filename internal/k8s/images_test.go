package k8s_test

import (
	"testing"

	"github.com/senet/gar-cleanup/internal/k8s"
)

func TestImages(t *testing.T) {
	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	for _, tc := range []struct {
		name       string
		ref        string
		image, tag string
		byTag      bool
		byDigest   bool
	}{
		{name: "tag", ref: "us-docker.pkg.dev/p/docker/app:v1", image: "app", tag: "v1", byTag: true},
		{name: "another tag", ref: "us-docker.pkg.dev/p/docker/app:v1", image: "app", tag: "v2"},
		{name: "no tag means latest", ref: "us-docker.pkg.dev/p/docker/app", image: "app", tag: "latest", byTag: true},
		{name: "a port is not a tag", ref: "mirror:5000/app", image: "app", tag: "latest", byTag: true},
		{name: "a port and a tag", ref: "mirror:5000/app:v1", image: "app", tag: "v1", byTag: true},
		{name: "nested name", ref: "us-docker.pkg.dev/p/docker/team/app:v1", image: "team/app", tag: "v1", byTag: true},
		{name: "name in another folder", ref: "us-docker.pkg.dev/p/docker/team/app:v1", image: "other/app", tag: "v1"},
		{name: "longer name", ref: "us-docker.pkg.dev/p/docker/my-app:v1", image: "app", tag: "v1"},
		{name: "gcr.io", ref: "gcr.io/p/team/app:v1", image: "team/app", tag: "v1", byTag: true},
		{name: "full path", ref: "us-docker.pkg.dev/p/docker/app:v1", image: "us-docker.pkg.dev/p/docker/app", tag: "v1", byTag: true},
		{name: "digest", ref: "us-docker.pkg.dev/p/docker/app@" + digest, image: "app", tag: "latest", byDigest: true},
		{name: "tag and digest", ref: "us-docker.pkg.dev/p/docker/app:v1@" + digest, image: "app", tag: "v1", byDigest: true},
		{name: "Docker's image ID", ref: "docker-pullable://us-docker.pkg.dev/p/docker/app@" + digest, image: "app", tag: "latest", byDigest: true},
		{name: "digest alone", ref: digest, image: "app", tag: "latest", byDigest: true},
		{name: "empty", ref: "", image: "", tag: "latest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var images k8s.Images
			images.Add(tc.ref, "someone")
			if user, ok := images.Tag(tc.image, tc.tag); ok != tc.byTag || (ok && user != "someone") {
				t.Errorf("Tag(%q, %q) = %q, %v, want %v", tc.image, tc.tag, user, ok, tc.byTag)
			}
			if _, ok := images.Digest(digest); ok != tc.byDigest {
				t.Errorf("Digest() = %v, want %v", ok, tc.byDigest)
			}
		})
	}
}
