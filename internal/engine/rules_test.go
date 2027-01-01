package engine_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/senet/gar-cleanup/internal/engine"
	"github.com/senet/gar-cleanup/internal/k8s"
	"github.com/senet/gar-cleanup/internal/policy"
	"github.com/senet/gar-cleanup/internal/registry"
)

const day = 24 * time.Hour

func daysOld(n int) time.Time { return time.Now().Add(-time.Duration(n) * day) }

// runLive runs a live cleanup of one repository. It returns the deleted
// digests in the order in which they were deleted.
func runLive(t *testing.T, pol *policy.Policy, fake *registry.FakeClient, opts ...engine.Option) ([]string, error) {
	t.Helper()
	fake.Repos = []string{"repo"}
	cfg := engine.Config{Project: "proj", Location: "us-central1", WithoutK8sGuard: true}
	eng, err := engine.New(cfg, mustPolicy(t, pol), append(opts, engine.WithRegistry(fake))...)
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	err = eng.Run(context.Background())
	return fake.Deleted, err
}

func images(imgs ...registry.Image) *registry.FakeClient {
	return &registry.FakeClient{Images: map[string][]registry.Image{"repo": imgs}}
}

func assertDeleted(t *testing.T, got []string, want ...string) {
	t.Helper()
	got = slices.Sorted(slices.Values(got))
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("deleted %v, want %v", got, want)
	}
}

func TestRules_PolicyDryRunOverridesLive(t *testing.T) {
	fake := images(registry.Image{Digest: "old", PushedAt: daysOld(90)})
	deleted, err := runLive(t, &policy.Policy{DeleteUntagged: true, DryRun: true}, fake)
	if err != nil {
		t.Fatal(err)
	}
	assertDeleted(t, deleted)
}

func TestRules_UntaggedImagesDoNotUseKeepSlots(t *testing.T) {
	var imgs []registry.Image
	for i := range 10 {
		imgs = append(imgs, registry.Image{Digest: fmt.Sprintf("untagged-%d", i), PushedAt: daysOld(1)})
	}
	for i := range 3 {
		imgs = append(imgs, registry.Image{Digest: fmt.Sprintf("tagged-%d", i), Tags: []string{fmt.Sprintf("build-%d", i)}, PushedAt: daysOld(60 + i)})
	}

	t.Run("delete_untagged", func(t *testing.T) {
		deleted, err := runLive(t, &policy.Policy{KeepCount: 2, MaxAge: "30d", DeleteUntagged: true}, images(imgs...))
		if err != nil {
			t.Fatal(err)
		}
		if len(deleted) != 11 || !slices.Contains(deleted, "tagged-2") {
			t.Errorf("expected the 10 untagged images and tagged-2 deleted, got %v", deleted)
		}
	})
	t.Run("keep untagged", func(t *testing.T) {
		deleted, err := runLive(t, &policy.Policy{KeepCount: 2, MaxAge: "30d"}, images(imgs...))
		if err != nil {
			t.Fatal(err)
		}
		assertDeleted(t, deleted, "tagged-2")
	})
}

func TestRules_UntaggedImagesHaveTheirOwnKeepSlots(t *testing.T) {
	deleted, err := runLive(t, &policy.Policy{KeepCount: 1, MaxAge: "30d"}, images(
		registry.Image{Digest: "tagged", Tags: []string{"main"}, PushedAt: daysOld(40)},
		registry.Image{Digest: "untagged-new", PushedAt: daysOld(50)},
		registry.Image{Digest: "untagged-old", PushedAt: daysOld(60)},
	))
	if err != nil {
		t.Fatal(err)
	}
	assertDeleted(t, deleted, "untagged-old")
}

func TestRules_KeepAppliesToEachImageName(t *testing.T) {
	deleted, err := runLive(t, &policy.Policy{KeepCount: 1, MaxAge: "30d"}, images(
		registry.Image{Repository: "repo/busy", Digest: "busy-new", Tags: []string{"b2"}, PushedAt: daysOld(40)},
		registry.Image{Repository: "repo/busy", Digest: "busy-old", Tags: []string{"b1"}, PushedAt: daysOld(41)},
		registry.Image{Repository: "repo/quiet", Digest: "quiet", Tags: []string{"q1"}, PushedAt: daysOld(300)},
	))
	if err != nil {
		t.Fatal(err)
	}
	assertDeleted(t, deleted, "busy-old")
}

func TestRules_MultiArch(t *testing.T) {
	// The platform images are newer and older than the index, and one of them
	// is also part of an index of its own.
	multiArch := func(tag string, age int) []registry.Image {
		return []registry.Image{
			{Digest: tag + "-arm64", PushedAt: daysOld(age + 1)},
			{Digest: tag + "-index", Tags: []string{tag}, PushedAt: daysOld(age), Children: []string{tag + "-amd64", tag + "-nested"}},
			{Digest: tag + "-nested", PushedAt: daysOld(age - 1), Children: []string{tag + "-arm64"}},
			{Digest: tag + "-amd64", PushedAt: daysOld(age - 1)},
		}
	}
	all := func(tag string) []string {
		return []string{tag + "-index", tag + "-nested", tag + "-amd64", tag + "-arm64"}
	}
	old, recent := multiArch("old", 60), multiArch("new", 40)

	for _, tc := range []struct {
		name           string
		deleteUntagged bool
		opts           []engine.Option
		want           []string
	}{
		{name: "delete_untagged", deleteUntagged: true, want: all("old")},
		{name: "keep untagged", want: all("old")},
		{name: "platform image in use", deleteUntagged: true,
			opts: []engine.Option{engine.WithGuard(&fakeGuard{digests: map[string]bool{"old-amd64": true}})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pol := &policy.Policy{KeepCount: 1, MaxAge: "30d", DeleteUntagged: tc.deleteUntagged}
			deleted, err := runLive(t, pol, images(append(slices.Clone(old), recent...)...), tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			assertDeleted(t, deleted, tc.want...)
			// Deleting a part first would leave a broken image behind if the
			// run then stopped.
			if len(tc.want) > 0 && (slices.Index(deleted, "old-index") > slices.Index(deleted, "old-amd64") ||
				slices.Index(deleted, "old-nested") > slices.Index(deleted, "old-arm64")) {
				t.Errorf("a part was deleted before its image: %v", deleted)
			}
		})
	}
}

func TestRules_FailedDeletion(t *testing.T) {
	fake := images(
		registry.Image{Digest: "index", Tags: []string{"old"}, PushedAt: daysOld(60), Children: []string{"part"}},
		registry.Image{Digest: "part", PushedAt: daysOld(60)},
		registry.Image{Digest: "other", PushedAt: daysOld(60)},
	)
	denied := errors.New("permission denied")
	fake.DeleteErrors = map[string]error{"index": denied}

	deleted, err := runLive(t, &policy.Policy{MaxAge: "30d", DeleteUntagged: true}, fake)
	if !errors.Is(err, denied) || !strings.Contains(err.Error(), "index") {
		t.Errorf("expected the run to report the failed deletion, got %v", err)
	}
	// The index is still there, so its part must be too. The rest goes on.
	assertDeleted(t, deleted, "other")
}

func TestRules_UnknownPushTimeIsNotOld(t *testing.T) {
	deleted, err := runLive(t, &policy.Policy{MaxAge: "30d"}, images(
		registry.Image{Digest: "undated", Tags: []string{"main"}},
	))
	if err != nil {
		t.Fatal(err)
	}
	assertDeleted(t, deleted)
}

func TestRules_SameImagesChosenWhateverTheListingOrder(t *testing.T) {
	pushed := daysOld(60)
	a := registry.Image{Digest: "a", Tags: []string{"a"}, PushedAt: pushed}
	b := registry.Image{Digest: "b", Tags: []string{"b"}, PushedAt: pushed}
	for _, order := range [][]registry.Image{{a, b}, {b, a}} {
		deleted, err := runLive(t, &policy.Policy{KeepCount: 1, MaxAge: "30d"}, images(order...))
		if err != nil {
			t.Fatal(err)
		}
		assertDeleted(t, deleted, "b")
	}
}

func TestRules_LiveRunNeedsK8sGuardOrConsent(t *testing.T) {
	pol := mustPolicy(t, &policy.Policy{MaxAge: "30d"})
	guard := &fakeGuard{}
	for _, tc := range []struct {
		name string
		cfg  engine.Config
		opts []engine.Option
		want error
	}{
		{name: "live", want: engine.ErrNoK8sGuard},
		{name: "live with a guard that does nothing", opts: []engine.Option{engine.WithGuard(k8s.NoopGuard{})}, want: engine.ErrNoK8sGuard},
		{name: "live with consent", cfg: engine.Config{WithoutK8sGuard: true}},
		{name: "live with a guard", opts: []engine.Option{engine.WithGuard(guard)}},
		{name: "dry run", cfg: engine.Config{DryRun: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := engine.New(tc.cfg, pol, append(tc.opts, engine.WithRegistry(images()))...); !errors.Is(err, tc.want) {
				t.Errorf("got error %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRules_UntaggedImagesThatAreNotLeftovers(t *testing.T) {
	deleted, err := runLive(t, &policy.Policy{DeleteUntagged: true}, images(
		registry.Image{Digest: "leftover", PushedAt: daysOld(2)},
		registry.Image{Digest: "signature", PushedAt: daysOld(90), Attached: true},
		registry.Image{Digest: "build-in-progress", PushedAt: time.Now().Add(-time.Hour)},
		registry.Image{Digest: "undated"},
	))
	if err != nil {
		t.Fatal(err)
	}
	assertDeleted(t, deleted, "leftover")
}

func TestRules_SameDigestUnderTwoNames(t *testing.T) {
	// "a" keeps its index and so its part. "b" has only an old copy of the part.
	deleted, err := runLive(t, &policy.Policy{KeepCount: 1, DeleteUntagged: true}, images(
		registry.Image{Repository: "a", Digest: "index", Tags: []string{"v1"}, PushedAt: daysOld(90), Children: []string{"part"}},
		registry.Image{Repository: "a", Digest: "part", PushedAt: daysOld(90)},
		registry.Image{Repository: "b", Digest: "part", PushedAt: daysOld(90)},
	))
	if err != nil {
		t.Fatal(err)
	}
	assertDeleted(t, deleted, "part")
}

func TestRules_StopsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fake := images(registry.Image{Digest: "old", PushedAt: daysOld(90)})
	fake.Repos = []string{"repo"}
	eng, err := engine.New(engine.Config{WithoutK8sGuard: true}, mustPolicy(t, &policy.Policy{DeleteUntagged: true}), engine.WithRegistry(fake))
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, want context.Canceled", err)
	}
	assertDeleted(t, fake.Deleted)
}
