package registry_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/senet/gar-cleanup/internal/registry"
	"github.com/senet/gar-cleanup/internal/registry/gartest"
	artifactregistry "google.golang.org/api/artifactregistry/v1"
	"google.golang.org/api/option"
)

const repo = "projects/p/locations/us/repositories/r"

func dockerImage(image, digest string, tags ...string) *artifactregistry.DockerImage {
	return &artifactregistry.DockerImage{
		Name:       repo + "/dockerImages/" + image + "@" + digest,
		Uri:        "us-docker.pkg.dev/p/r/" + image + "@" + digest,
		Tags:       tags,
		MediaType:  "application/vnd.oci.image.manifest.v1+json",
		UploadTime: "2026-01-02T03:04:05.678Z",
	}
}

func newClient(t *testing.T, srv *gartest.Server) *registry.GARClient {
	t.Helper()
	c, err := registry.NewGARClient("p", "us", srv.Options()...)
	if err != nil {
		t.Fatalf("NewGARClient: %v", err)
	}
	c.SetPollInterval(time.Millisecond)
	return c
}

func listed(t *testing.T, c *registry.GARClient) []registry.Image {
	t.Helper()
	images, err := c.ListImages(context.Background(), repo)
	if err != nil {
		t.Fatalf("ListImages: %v", err)
	}
	return images
}

func TestNewGARClient_NeedsProjectAndLocation(t *testing.T) {
	for _, tc := range [][2]string{{"", "us"}, {"p", ""}} {
		if _, err := registry.NewGARClient(tc[0], tc[1], option.WithoutAuthentication()); err == nil {
			t.Errorf("expected an error for project %q and location %q", tc[0], tc[1])
		}
	}
}

func TestGARClient_ListRepositories(t *testing.T) {
	srv := gartest.New(t)
	srv.PageSize = 2
	srv.Repositories = []*artifactregistry.Repository{
		{Name: "a", Format: "DOCKER", Mode: "STANDARD_REPOSITORY"},
		{Name: "maven", Format: "MAVEN", Mode: "STANDARD_REPOSITORY"},
		{Name: "virtual", Format: "DOCKER", Mode: "VIRTUAL_REPOSITORY"},
		{Name: "remote", Format: "DOCKER", Mode: "REMOTE_REPOSITORY"},
		{Name: "b", Format: "DOCKER"},
	}
	repos, err := newClient(t, srv).ListRepositories(context.Background(), "projects/p/locations/us")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(repos, []string{"a", "b"}) {
		t.Errorf("got %v, want the two standard Docker repositories", repos)
	}
}

func TestGARClient_ListImages(t *testing.T) {
	srv := gartest.New(t)
	srv.PageSize = 2
	index := dockerImage("team/app", "sha256:index", "v1", "latest")
	index.MediaType = "application/vnd.oci.image.index.v1+json"
	index.ImageSizeBytes = 42
	index.ImageManifests = []*artifactregistry.ImageManifest{{Digest: "sha256:amd64"}, {Digest: "sha256:arm64"}}
	signature := dockerImage("team/app", "sha256:sig")
	signature.ArtifactType = "application/vnd.dev.cosign.artifact.sig.v1+json"
	undated := dockerImage("team/app", "sha256:arm64")
	undated.UploadTime = ""
	srv.Images = []*artifactregistry.DockerImage{index, dockerImage("team/app", "sha256:amd64"), undated, signature}

	images := listed(t, newClient(t, srv))
	if len(images) != 4 {
		t.Fatalf("got %d images, want 4 from two pages", len(images))
	}
	want := registry.Image{
		Name:       repo + "/dockerImages/team/app@sha256:index",
		Repository: "us-docker.pkg.dev/p/r/team/app",
		Digest:     "sha256:index",
		Children:   []string{"sha256:amd64", "sha256:arm64"},
		Tags:       []string{"v1", "latest"},
		PushedAt:   time.Date(2026, 1, 2, 3, 4, 5, 678e6, time.UTC),
		SizeBytes:  42,
	}
	if !reflect.DeepEqual(images[0], want) {
		t.Errorf("got  %+v\nwant %+v", images[0], want)
	}
	if !images[2].PushedAt.IsZero() {
		t.Errorf("an unknown upload time must stay zero, got %v", images[2].PushedAt)
	}
	if !images[3].Attached || images[1].Attached {
		t.Error("only the signature is attached to another image")
	}
}

func TestGARClient_ListImages_IndexWithoutParts(t *testing.T) {
	srv := gartest.New(t)
	index := dockerImage("app", "sha256:index", "v1")
	index.MediaType = "application/vnd.docker.distribution.manifest.list.v2+json"
	srv.Images = []*artifactregistry.DockerImage{index}
	c := newClient(t, srv)

	if _, err := c.ListImages(context.Background(), repo); err == nil {
		t.Error("expected an error when the parts of a multi-arch image are unknown")
	}

	srv.OnGet = func(img *artifactregistry.DockerImage) {
		img.ImageManifests = []*artifactregistry.ImageManifest{{Digest: "sha256:amd64"}}
	}
	if images := listed(t, c); !slices.Equal(images[0].Children, []string{"sha256:amd64"}) {
		t.Errorf("expected the parts from the image itself, got %v", images[0].Children)
	}
}

func TestGARClient_DeleteImage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		image  *artifactregistry.DockerImage
		setup  func(*gartest.Server)
		dryRun bool
		gone   bool
		err    string
	}{
		{name: "tagged", image: dockerImage("app", "sha256:a", "v1", "v2"), gone: true},
		{name: "untagged", image: dockerImage("app", "sha256:a"), gone: true},
		{name: "nested name", image: dockerImage("team/app", "sha256:a", "v1"), gone: true},
		{name: "nested name, escaped", image: dockerImage("team%2Fapp", "sha256:a", "v1"), gone: true},
		{name: "slow", image: dockerImage("app", "sha256:a"), gone: true,
			setup: func(s *gartest.Server) { s.PollsUntilDone = 3 }},
		{name: "dry run", image: dockerImage("app", "sha256:a"), dryRun: true},
		{name: "refused while running", image: dockerImage("app", "sha256:a", "v1"), err: "still referenced",
			setup: func(s *gartest.Server) {
				s.PollsUntilDone = 2
				s.Refuse = map[string]string{"sha256:a": "still referenced"}
			}},
		{name: "tag moved onto it", image: dockerImage("app", "sha256:a", "old"), err: "tags changed",
			setup: func(s *gartest.Server) {
				s.OnGet = func(img *artifactregistry.DockerImage) { img.Tags = []string{"old", "production"} }
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := gartest.New(t)
			srv.Images = []*artifactregistry.DockerImage{tc.image, dockerImage("other", "sha256:a", "v1")}
			if tc.setup != nil {
				tc.setup(srv)
			}
			c := newClient(t, srv)

			err := c.DeleteImage(context.Background(), listed(t, c)[0], tc.dryRun)
			if (err == nil) != (tc.err == "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("got error %v, want %q", err, tc.err)
			}
			// The same digest under another name must never be touched.
			left := len(srv.Digests())
			if tc.gone && (left != 1 || !strings.Contains(srv.Images[0].Name, "/other@")) {
				t.Errorf("expected only the other image to be left, got %d images", left)
			}
			if !tc.gone && left != 2 {
				t.Errorf("expected both images to be left, got %d", left)
			}
			if tc.dryRun && len(srv.Requests()) != 1 {
				t.Errorf("a dry run must not call the API: %v", srv.Requests())
			}
		})
	}
}

func TestGARClient_DeleteImage_TaggedAfterCheck(t *testing.T) {
	srv := gartest.New(t)
	srv.Images = []*artifactregistry.DockerImage{dockerImage("app", "sha256:a")}
	c := newClient(t, srv)
	img := listed(t, c)[0]

	// The check still sees no tags, but one arrives before the deletion.
	srv.Images[0].Tags = []string{"production"}
	srv.OnGet = func(img *artifactregistry.DockerImage) { img.Tags = nil }
	if err := c.DeleteImage(context.Background(), img, false); err == nil {
		t.Error("expected the registry to refuse")
	}
	if len(srv.Digests()) != 1 {
		t.Error("the image must still be there")
	}
}

func TestGARClient_DeleteImage_AlreadyGone(t *testing.T) {
	srv := gartest.New(t)
	srv.Images = []*artifactregistry.DockerImage{dockerImage("app", "sha256:a")}
	c := newClient(t, srv)
	img := listed(t, c)[0]
	srv.Images = nil
	if err := c.DeleteImage(context.Background(), img, false); err != nil {
		t.Errorf("an image that is already gone is not an error: %v", err)
	}
}

func TestGARClient_DeleteImage_Stopped(t *testing.T) {
	srv := gartest.New(t)
	srv.PollsUntilDone = 1 << 30
	srv.Images = []*artifactregistry.DockerImage{dockerImage("app", "sha256:a")}
	c := newClient(t, srv)
	img := listed(t, c)[0]
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := c.DeleteImage(ctx, img, false); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("expected an unknown result, got %v", err)
	}
}

// --- FakeClient ---

func TestFakeClient_ListRepositories(t *testing.T) {
	f := &registry.FakeClient{
		Repos: []string{"repo1", "repo2"},
	}
	repos, err := f.ListRepositories(context.Background(), "parent")
	if err != nil {
		t.Fatalf("ListRepositories() returned error: %v", err)
	}
	if len(repos) != 2 {
		t.Errorf("expected 2 repos, got %d", len(repos))
	}
}

func TestFakeClient_ListImages(t *testing.T) {
	now := time.Now()
	f := &registry.FakeClient{
		Images: map[string][]registry.Image{
			"repo1": {
				{Digest: "sha256:aaa", Tags: []string{"v1"}, PushedAt: now},
				{Digest: "sha256:bbb", PushedAt: now},
			},
		},
	}
	images, err := f.ListImages(context.Background(), "repo1")
	if err != nil {
		t.Fatalf("ListImages() returned error: %v", err)
	}
	if len(images) != 2 {
		t.Errorf("expected 2 images, got %d", len(images))
	}
}

func TestFakeClient_ListImages_UnknownRepo(t *testing.T) {
	f := &registry.FakeClient{
		Images: map[string][]registry.Image{},
	}
	images, err := f.ListImages(context.Background(), "nonexistent")
	if err != nil {
		t.Fatalf("ListImages() returned error: %v", err)
	}
	if len(images) != 0 {
		t.Errorf("expected 0 images for unknown repo, got %d", len(images))
	}
}

func TestFakeClient_DeleteImage_Live(t *testing.T) {
	f := &registry.FakeClient{}
	err := f.DeleteImage(context.Background(), registry.Image{Digest: "sha256:aaa"}, false)
	if err != nil {
		t.Fatalf("DeleteImage() returned error: %v", err)
	}
	if len(f.Deleted) != 1 || f.Deleted[0] != "sha256:aaa" {
		t.Errorf("expected Deleted=[sha256:aaa], got %v", f.Deleted)
	}
}

func TestFakeClient_DeleteImage_DryRun(t *testing.T) {
	f := &registry.FakeClient{}
	err := f.DeleteImage(context.Background(), registry.Image{Digest: "sha256:aaa"}, true)
	if err != nil {
		t.Fatalf("DeleteImage() returned error: %v", err)
	}
	if len(f.Deleted) != 0 {
		t.Errorf("expected no deletions in dry-run, got %v", f.Deleted)
	}
}

func TestFakeClient_MultipleOperations(t *testing.T) {
	f := &registry.FakeClient{}
	ctx := context.Background()

	_ = f.DeleteImage(ctx, registry.Image{Digest: "sha256:aaa"}, false)
	_ = f.DeleteImage(ctx, registry.Image{Digest: "sha256:bbb"}, false)

	if len(f.Deleted) != 2 {
		t.Errorf("expected 2 deletions, got %d", len(f.Deleted))
	}
}

// --- Interface checks ---

func TestGARClient_ImplementsClientInterface(t *testing.T) {
	var _ registry.Client = (*registry.GARClient)(nil)
}

func TestFakeClient_ImplementsClientInterface(t *testing.T) {
	var _ registry.Client = (*registry.FakeClient)(nil)
}
