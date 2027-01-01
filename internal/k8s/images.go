package k8s

import "strings"

// Images is a set of images that workloads use. The zero value is empty.
type Images struct {
	digests map[string]string            // digest to one of its users
	tags    map[string]map[string]string // tag to image name to one of its users
}

// Add records that user, a description of a workload, uses the image that ref
// names: name, name:tag, name@digest, name:tag@digest or a digest alone.
func (i *Images) Add(ref, user string) {
	if ref == "" {
		return
	}
	name, digest, hasDigest := strings.Cut(ref, "@")
	if !hasDigest && strings.HasPrefix(ref, "sha256:") {
		digest, hasDigest = ref, true
	}
	if hasDigest {
		// Kubernetes ignores the tag when there is a digest.
		if i.digests == nil {
			i.digests = make(map[string]string)
		}
		if _, ok := i.digests[digest]; !ok {
			i.digests[digest] = user
		}
		return
	}

	// A colon before the last slash belongs to the registry's port.
	tag := "latest"
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name, tag = name[:colon], name[colon+1:]
	}
	if i.tags == nil {
		i.tags = make(map[string]map[string]string)
	}
	if i.tags[tag] == nil {
		i.tags[tag] = make(map[string]string)
	}
	if _, ok := i.tags[tag][name]; !ok {
		i.tags[tag][name] = user
	}
}

// Digest reports whether a workload uses the image with this digest, under any
// name, and returns one of the workloads that do.
func (i *Images) Digest(digest string) (user string, ok bool) {
	user, ok = i.digests[digest]
	return user, ok
}

// Tag reports whether a workload names an image by this tag, and returns one of
// the workloads that do. image is the image's name within its repository.
//
// The registry and repository that the workload names don't count: the same
// image can also be pulled through gcr.io, a virtual repository or a mirror.
// So an image of the same name and tag in another repository matches too.
func (i *Images) Tag(image, tag string) (user string, ok bool) {
	for name, user := range i.tags[tag] {
		if name == image || strings.HasSuffix(name, "/"+image) {
			return user, true
		}
	}
	return "", false
}

// Len returns the number of different references in the set.
func (i *Images) Len() int {
	n := len(i.digests)
	for _, names := range i.tags {
		n += len(names)
	}
	return n
}
