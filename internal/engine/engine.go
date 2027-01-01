// Package engine implements the core image cleanup logic.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/senet/gar-cleanup/internal/audit"
	"github.com/senet/gar-cleanup/internal/k8s"
	"github.com/senet/gar-cleanup/internal/policy"
	"github.com/senet/gar-cleanup/internal/registry"
)

// Config holds engine runtime configuration.
type Config struct {
	Project    string
	Location   string
	DryRun     bool
	PolicyFile string
	// WithoutK8sGuard allows a live run that can't tell which images Kubernetes
	// workloads use.
	WithoutK8sGuard bool
}

// ErrNoK8sGuard is returned for a live run without a Kubernetes guard, unless
// Config.WithoutK8sGuard allows it.
var ErrNoK8sGuard = errors.New("no Kubernetes guard is configured, so images that running workloads use could be deleted")

// untaggedGrace is how long an untagged image is left alone. Multi-arch builds
// push their per-platform images first, and the image that points to them later.
const untaggedGrace = 24 * time.Hour

// Engine orchestrates the cleanup run: inventory → policy evaluation →
// K8s guard → delete/audit.
type Engine struct {
	cfg      Config
	policy   *policy.Policy
	registry registry.Client
	guard    k8s.Guard
	auditor  audit.Writer
}

// New creates an Engine. In production the registry client is a GARClient;
// in tests a FakeClient can be injected via the options below. The run is live
// only if both cfg and the policy allow it.
func New(cfg Config, pol *policy.Policy, opts ...Option) (*Engine, error) {
	if pol.DryRun && !cfg.DryRun {
		slog.Warn("the policy sets dry_run: true, so nothing will be deleted")
		cfg.DryRun = true
	}

	e := &Engine{
		cfg:     cfg,
		policy:  pol,
		auditor: audit.LogWriter{},
	}

	for _, o := range opts {
		o(e)
	}

	if _, noop := e.guard.(k8s.NoopGuard); noop {
		e.guard = nil
	}
	if e.guard == nil && !cfg.DryRun && !cfg.WithoutK8sGuard {
		return nil, ErrNoK8sGuard
	}

	if e.registry == nil {
		client, err := registry.NewGARClient(cfg.Project, cfg.Location)
		if err != nil {
			return nil, fmt.Errorf("creating GAR client: %w", err)
		}
		e.registry = client
	}

	return e, nil
}

// Option is a functional option for Engine.
type Option func(*Engine)

// WithRegistry injects a custom registry client (used in tests).
func WithRegistry(c registry.Client) Option {
	return func(e *Engine) { e.registry = c }
}

// WithGuard injects a custom K8s guard (used in tests).
func WithGuard(g k8s.Guard) Option {
	return func(e *Engine) { e.guard = g }
}

// WithAuditor injects a custom audit writer (used in tests).
func WithAuditor(a audit.Writer) Option {
	return func(e *Engine) { e.auditor = a }
}

// Run executes a full cleanup cycle.
func (e *Engine) Run(ctx context.Context) error {
	mode := "dry-run"
	if !e.cfg.DryRun {
		mode = "live"
	}
	slog.InfoContext(ctx, "starting cleanup run",
		"project", e.cfg.Project,
		"location", e.cfg.Location,
		"mode", mode,
		"policy_file", e.cfg.PolicyFile,
	)

	// Phase 1: build K8s protected set.
	var protected map[string]bool
	if e.guard == nil {
		slog.WarnContext(ctx, "no Kubernetes guard: images that running workloads use are not protected")
	} else {
		var err error
		if protected, err = e.guard.ProtectedDigests(ctx); err != nil {
			return fmt.Errorf("building K8s protected set: %w", err)
		}
		slog.InfoContext(ctx, "K8s protected digests", "count", len(protected))
	}

	// Phase 2: list repositories.
	parent := fmt.Sprintf("projects/%s/locations/%s", e.cfg.Project, e.cfg.Location)
	repos, err := e.registry.ListRepositories(ctx, parent)
	if err != nil {
		return fmt.Errorf("listing repositories: %w", err)
	}
	slog.InfoContext(ctx, "found repositories", "count", len(repos))

	var totalDeleted, totalProtected, totalSkipped int
	var failures []error

	for _, repo := range repos {
		deleted, prot, skipped, err := e.processRepo(ctx, repo, protected)
		if err != nil {
			slog.ErrorContext(ctx, "error processing repository", "repo", repo, "error", err)
			failures = append(failures, err)
		}
		totalDeleted += deleted
		totalProtected += prot
		totalSkipped += skipped
		if ctx.Err() != nil {
			break // stopped or out of time: the error is already in failures
		}
	}

	slog.InfoContext(ctx, "cleanup run complete",
		"mode", mode,
		"deleted", totalDeleted,
		"k8s_protected", totalProtected,
		"retained", totalSkipped,
	)
	if len(failures) > 0 {
		return fmt.Errorf("cleanup finished with errors: %w", errors.Join(failures...))
	}
	return nil
}

// processRepo applies policy to a single repository. It returns the number of
// images deleted, K8s-protected and retained, and an error that joins the
// deletions that failed. An image that couldn't be deleted counts as retained.
func (e *Engine) processRepo(ctx context.Context, repo string, protected map[string]bool) (deleted, k8sProtected, retained int, err error) {
	images, err := e.registry.ListImages(ctx, repo)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("listing images in %q: %w", repo, err)
	}

	var failures []error
	needed := make(map[string]bool) // children of the images that stay, by key

	for _, d := range e.plan(images, protected) {
		img := d.image
		if err := ctx.Err(); err != nil {
			failures = append(failures, fmt.Errorf("%s: stopped before the end: %w", repo, err))
			break
		}

		if d.action == actionDelete && !needed[key(img, img.Digest)] {
			err := e.deleteImage(ctx, repo, img, d.reason)
			if err == nil {
				deleted++
				continue
			}
			slog.ErrorContext(ctx, "failed to delete image", "repository", repo, "digest", img.Digest, "error", err)
			failures = append(failures, fmt.Errorf("%s: %w", repo, err))
		}

		// The image stays, so everything it points to must stay too. plan puts
		// parents first, so none of its children has been deleted yet.
		for _, child := range img.Children {
			needed[key(img, child)] = true
		}
		if d.action != actionK8sProtect {
			retained++
			continue
		}

		k8sProtected++
		slog.InfoContext(ctx, "image protected by K8s guard",
			"digest", img.Digest, "tags", img.Tags)
		if err := e.auditor.Write(ctx, audit.Event{
			Timestamp:    time.Now(),
			Registry:     "gar",
			Repository:   repo,
			Digest:       img.Digest,
			Tags:         img.Tags,
			SizeBytes:    img.SizeBytes,
			Reason:       d.reason,
			DryRun:       e.cfg.DryRun,
			K8sProtected: true,
		}); err != nil {
			slog.WarnContext(ctx, "audit write failed", "error", err)
		}
	}

	return deleted, k8sProtected, retained, errors.Join(failures...)
}

type imageAction int

const (
	actionRetain imageAction = iota
	actionDelete
	actionK8sProtect
)

// decision is the policy's verdict on one image, before the images that point
// to it are taken into account.
type decision struct {
	image  registry.Image
	reason string
	action imageAction
}

// key identifies a digest within img's own image name. The same digest can
// exist under several names, and each copy is deleted on its own.
func key(img registry.Image, digest string) string {
	return img.Repository + "@" + digest
}

// plan evaluates every image and returns the decisions with each multi-arch
// image ahead of its children.
func (e *Engine) plan(images []registry.Image, protected map[string]bool) []decision {
	// Rank newest first, so we keep the N most recent.
	sortByPushedAtDesc(images)

	isChild := make(map[string]bool)
	for _, img := range images {
		for _, child := range img.Children {
			isChild[key(img, child)] = true
		}
	}

	// Each image name has its own keep slots. Untagged images have separate
	// ones, so they can't push tagged images out. The untagged parts of a
	// multi-arch image get none: they stay or go with the image itself.
	type slots struct {
		name   string
		tagged bool
	}
	used := make(map[slots]int)
	cutoff := time.Now().Add(-e.policy.MaxAgeDuration())

	decisions := make([]decision, 0, len(images))
	for _, img := range images {
		tagged := len(img.Tags) > 0
		withinKeep := false
		if tagged || !isChild[key(img, img.Digest)] {
			group := slots{img.Repository, tagged}
			withinKeep = used[group] < e.policy.KeepCount
			used[group]++
		}
		reason, action := e.evaluateImage(img, withinKeep, cutoff, protected)
		decisions = append(decisions, decision{img, reason, action})
	}
	return parentsFirst(decisions)
}

func (e *Engine) evaluateImage(img registry.Image, withinKeep bool, cutoff time.Time, protected map[string]bool) (reason string, action imageAction) {
	// K8s guard takes precedence. A node may report the platform image it runs
	// rather than the multi-arch image it was deployed from, so either counts.
	if protected[img.Digest] {
		return "k8s_in_use", actionK8sProtect
	}
	for _, child := range img.Children {
		if protected[child] {
			return "k8s_in_use", actionK8sProtect
		}
	}

	if len(img.Tags) == 0 {
		if img.Attached {
			return "attached_artifact", actionRetain
		}
		if img.PushedAt.IsZero() || time.Since(img.PushedAt) < untaggedGrace {
			return "recent_untagged", actionRetain
		}
		if e.policy.DeleteUntagged {
			return "untagged", actionDelete
		}
	}

	// Any semver-protected tag means retain.
	for _, tag := range img.Tags {
		if e.policy.IsProtectedTag(tag) {
			return "protected_tag", actionRetain
		}
	}

	// Keep the N most-recent images.
	if withinKeep {
		return "within_keep_count", actionRetain
	}

	// Delete if older than max_age. A missing push time isn't proof of age.
	if e.policy.MaxAgeDuration() > 0 && !img.PushedAt.IsZero() && img.PushedAt.Before(cutoff) {
		return "exceeds_max_age", actionDelete
	}

	return "retained", actionRetain
}

func (e *Engine) deleteImage(ctx context.Context, repo string, img registry.Image, reason string) error {
	if err := e.registry.DeleteImage(ctx, img, e.cfg.DryRun); err != nil {
		return fmt.Errorf("deleting digest %s: %w", img.Digest, err)
	}

	if err := e.auditor.Write(ctx, audit.Event{
		Timestamp:  time.Now(),
		Registry:   "gar",
		Repository: repo,
		Digest:     img.Digest,
		Tags:       img.Tags,
		SizeBytes:  img.SizeBytes,
		Reason:     reason,
		DryRun:     e.cfg.DryRun,
	}); err != nil {
		slog.WarnContext(ctx, "audit write failed", "error", err)
	}

	return nil
}

// sortByPushedAtDesc sorts images newest-first in-place. Ties are broken by
// digest, so a live run selects the same images as the dry run before it.
func sortByPushedAtDesc(images []registry.Image) {
	sort.Slice(images, func(i, j int) bool {
		if !images[i].PushedAt.Equal(images[j].PushedAt) {
			return images[i].PushedAt.After(images[j].PushedAt)
		}
		return images[i].Digest < images[j].Digest
	})
}

// parentsFirst reorders decisions so that every image comes before the images
// it points to, and otherwise keeps their order.
func parentsFirst(decisions []decision) []decision {
	parents := make(map[string][]int)
	for i, d := range decisions {
		for _, child := range d.image.Children {
			k := key(d.image, child)
			parents[k] = append(parents[k], i)
		}
	}

	ordered := make([]decision, 0, len(decisions))
	visited := make([]bool, len(decisions))
	var visit func(i int)
	visit = func(i int) {
		if visited[i] {
			return
		}
		visited[i] = true
		for _, parent := range parents[key(decisions[i].image, decisions[i].image.Digest)] {
			visit(parent)
		}
		ordered = append(ordered, decisions[i])
	}
	for i := range decisions {
		visit(i)
	}
	return ordered
}
