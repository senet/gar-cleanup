package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	artifactregistry "google.golang.org/api/artifactregistry/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

const (
	listPageSize  = 1000 // the API's maximum
	deleteTimeout = 5 * time.Minute
)

// GARClient is a Google Artifact Registry implementation of Client, on top of
// the Artifact Registry REST API.
type GARClient struct {
	svc *artifactregistry.Service
	// pollInterval is the first wait between checks on a deletion. It doubles
	// up to maxPollInterval.
	pollInterval    time.Duration
	maxPollInterval time.Duration
}

// NewGARClient creates a GARClient for the given GCP project and location.
// Authentication uses Application Default Credentials (the service account on
// Cloud Run, gcloud ADC locally), unless opts say otherwise.
func NewGARClient(project, location string, opts ...option.ClientOption) (*GARClient, error) {
	if project == "" {
		return nil, errors.New("project must not be empty")
	}
	if location == "" {
		return nil, errors.New("location must not be empty")
	}
	svc, err := artifactregistry.NewService(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("connecting to Artifact Registry: %w", err)
	}
	return &GARClient{svc: svc, pollInterval: 500 * time.Millisecond, maxPollInterval: 5 * time.Second}, nil
}

// ListRepositories returns the resource names of the Docker repositories under
// parent (projects/<project>/locations/<location>). It leaves out virtual and
// remote repositories, which serve images that are managed elsewhere.
func (c *GARClient) ListRepositories(ctx context.Context, parent string) ([]string, error) {
	var repos []string
	err := c.svc.Projects.Locations.Repositories.List(parent).PageSize(listPageSize).
		Pages(ctx, func(page *artifactregistry.ListRepositoriesResponse) error {
			for _, r := range page.Repositories {
				if r.Format != "DOCKER" || r.Mode == "VIRTUAL_REPOSITORY" || r.Mode == "REMOTE_REPOSITORY" {
					slog.InfoContext(ctx, "skipping repository", "repository", r.Name, "format", r.Format, "mode", r.Mode)
					continue
				}
				repos = append(repos, r.Name)
			}
			return nil
		})
	return repos, err
}

// ListImages returns all tagged and untagged images in a repository, given its
// resource name.
func (c *GARClient) ListImages(ctx context.Context, repository string) ([]Image, error) {
	var images []Image
	err := c.svc.Projects.Locations.Repositories.DockerImages.List(repository).PageSize(listPageSize).
		Pages(ctx, func(page *artifactregistry.ListDockerImagesResponse) error {
			for _, d := range page.DockerImages {
				img, err := c.toImage(ctx, d)
				if err != nil {
					return err
				}
				images = append(images, img)
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	return images, nil
}

func (c *GARClient) toImage(ctx context.Context, d *artifactregistry.DockerImage) (Image, error) {
	_, _, digest, err := parseName(d.Name)
	if err != nil {
		return Image{}, err
	}

	// Without its parts, a multi-arch image would leave them looking unused.
	if isIndex(d.MediaType) && len(d.ImageManifests) == 0 {
		full, err := c.svc.Projects.Locations.Repositories.DockerImages.Get(d.Name).Context(ctx).Do()
		if err != nil {
			return Image{}, fmt.Errorf("reading the parts of multi-arch image %s: %w", d.Uri, err)
		}
		if len(full.ImageManifests) == 0 {
			return Image{}, fmt.Errorf("the registry doesn't say which images multi-arch image %s points to", d.Uri)
		}
		d.ImageManifests = full.ImageManifests
	}
	var children []string
	for _, m := range d.ImageManifests {
		if m.Digest == "" {
			return Image{}, fmt.Errorf("multi-arch image %s has a part without a digest", d.Uri)
		}
		children = append(children, m.Digest)
	}

	// The zero time stands for unknown, which the engine never treats as old.
	var pushedAt time.Time
	if t, err := time.Parse(time.RFC3339, d.UploadTime); err == nil {
		pushedAt = t
	} else {
		slog.WarnContext(ctx, "image has no readable upload time", "image", d.Uri, "upload_time", d.UploadTime)
	}

	return Image{
		Name:       d.Name,
		Repository: strings.TrimSuffix(d.Uri, "@"+digest),
		Digest:     digest,
		Children:   children,
		Attached:   d.ArtifactType != "",
		Tags:       d.Tags,
		PushedAt:   pushedAt,
		SizeBytes:  d.ImageSizeBytes,
	}, nil
}

func isIndex(mediaType string) bool {
	return mediaType == "application/vnd.oci.image.index.v1+json" ||
		mediaType == "application/vnd.docker.distribution.manifest.list.v2+json"
}

// parseName splits the resource name of a Docker image,
// <repository>/dockerImages/<image>@<digest>. The image may contain slashes,
// escaped or not.
func parseName(name string) (repository, image, digest string, err error) {
	repository, rest, ok := strings.Cut(name, "/dockerImages/")
	image, digest, ok2 := strings.Cut(rest, "@")
	if !ok || !ok2 || repository == "" || image == "" || digest == "" {
		return "", "", "", fmt.Errorf("unexpected image name %q", name)
	}
	if image, err = url.PathUnescape(image); err != nil {
		return "", "", "", fmt.Errorf("unexpected image name %q: %w", name, err)
	}
	return repository, image, digest, nil
}

// DeleteImage deletes an image together with its tags, and waits until it is
// gone. It deletes nothing if the image's tags are no longer the listed ones.
func (c *GARClient) DeleteImage(ctx context.Context, img Image, dryRun bool) error {
	if dryRun {
		slog.InfoContext(ctx, "[dry-run] would delete image",
			"image", img.Repository, "digest", img.Digest, "tags", img.Tags)
		return nil
	}

	repository, image, digest, err := parseName(img.Name)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, deleteTimeout)
	defer cancel()

	current, err := c.svc.Projects.Locations.Repositories.DockerImages.Get(img.Name).Context(ctx).Do()
	if isNotFound(err) {
		slog.InfoContext(ctx, "image is already gone", "image", img.Repository, "digest", img.Digest)
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking its tags: %w", err)
	}
	if !sameTags(current.Tags, img.Tags) {
		return fmt.Errorf("its tags changed during the run, from %q to %q", img.Tags, current.Tags)
	}

	// force also deletes the tags. Without it the API refuses to delete a tagged
	// image, which is what we want for one that had no tags a moment ago.
	slog.InfoContext(ctx, "deleting image", "image", img.Repository, "digest", img.Digest, "tags", img.Tags)
	version := fmt.Sprintf("%s/packages/%s/versions/%s", repository, url.PathEscape(image), digest)
	op, err := c.svc.Projects.Locations.Repositories.Packages.Versions.Delete(version).
		Force(len(img.Tags) > 0).Context(ctx).Do()
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return c.wait(ctx, op)
}

// wait blocks until a long-running operation finishes, and returns its error.
func (c *GARClient) wait(ctx context.Context, op *artifactregistry.Operation) error {
	interval := c.pollInterval
	for !op.Done {
		select {
		case <-ctx.Done():
			return fmt.Errorf("deletion started, but its result is unknown: %w", ctx.Err())
		case <-time.After(interval):
		}
		interval = min(2*interval, c.maxPollInterval)

		next, err := c.svc.Projects.Locations.Operations.Get(op.Name).Context(ctx).Do()
		if err != nil {
			return fmt.Errorf("deletion started, but its result is unknown: %w", err)
		}
		op = next
	}
	if op.Error != nil {
		return fmt.Errorf("the registry refused: %s (code %d)", op.Error.Message, op.Error.Code)
	}
	return nil
}

func isNotFound(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound
}

func sameTags(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// FakeClient is an in-memory Client for use in tests.
type FakeClient struct {
	Repos  []string
	Images map[string][]Image
	// DeleteErrors makes DeleteImage fail for the given digests.
	DeleteErrors map[string]error
	// Deleted records digest strings passed to DeleteImage.
	Deleted []string
}

func (f *FakeClient) ListRepositories(_ context.Context, _ string) ([]string, error) {
	return f.Repos, nil
}

func (f *FakeClient) ListImages(_ context.Context, repository string) ([]Image, error) {
	return f.Images[repository], nil
}

func (f *FakeClient) DeleteImage(_ context.Context, img Image, dryRun bool) error {
	if !dryRun {
		if err := f.DeleteErrors[img.Digest]; err != nil {
			return err
		}
		f.Deleted = append(f.Deleted, img.Digest)
	}
	return nil
}

// Compile-time interface checks.
var _ Client = (*FakeClient)(nil)
var _ Client = (*GARClient)(nil)
