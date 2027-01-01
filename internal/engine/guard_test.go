package engine_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/senet/gar-cleanup/internal/engine"
	"github.com/senet/gar-cleanup/internal/k8s"
	"github.com/senet/gar-cleanup/internal/policy"
	"github.com/senet/gar-cleanup/internal/registry"
)

// answers is a Guard that gives the next answer each time it is asked, and
// repeats the last one. A nil answer is a failure.
type answers struct {
	refs  [][]string
	asked int
}

func (a *answers) InUse(context.Context) (*k8s.Images, error) {
	refs := a.refs[min(a.asked, len(a.refs)-1)]
	a.asked++
	if refs == nil {
		return nil, errors.New("cluster is unreachable")
	}
	images := &k8s.Images{}
	for _, ref := range refs {
		images.Add(ref, "a workload")
	}
	return images, nil
}

// wantError checks that err contains want, or is nil if want is empty.
func wantError(t *testing.T, err error, want string) {
	t.Helper()
	if (err == nil) != (want == "") || (err != nil && !strings.Contains(err.Error(), want)) {
		t.Errorf("got error %v, want %q", err, want)
	}
}

func TestGuard_KeepsImagesNamedByTag(t *testing.T) {
	const name = "projects/p/locations/us/repositories/docker/dockerImages/"
	app := func(digest string, children []string, tags ...string) registry.Image {
		return registry.Image{Name: name + "team/app@" + digest, Repository: "us-docker.pkg.dev/p/docker/team/app",
			Digest: digest, Children: children, Tags: tags, PushedAt: daysOld(90)}
	}
	other := app("other", nil, "v1")
	other.Name, other.Repository = name+"other/app@other", "us-docker.pkg.dev/p/docker/other/app"

	for _, ref := range []string{"us-docker.pkg.dev/p/docker/team/app:v1", "gcr.io/p/team/app:v1", "us-docker.pkg.dev/p/virtual/team/app:v1"} {
		t.Run(ref, func(t *testing.T) {
			guard := &answers{refs: [][]string{{ref}}}
			deleted, err := runLive(t, &policy.Policy{MaxAge: "30d", DeleteUntagged: true},
				images(app("index", []string{"amd64"}, "v1", "build-7"), app("amd64", nil), app("old", nil, "v0"), other),
				engine.WithGuard(guard))
			if err != nil {
				t.Fatal(err)
			}
			assertDeleted(t, deleted, "old", "other")
		})
	}
}

func TestGuard_IsAskedAgainDuringALongRun(t *testing.T) {
	pushed := daysOld(90) // the same for all, so that the order is a, b, c
	old := func(digest string) registry.Image {
		return registry.Image{Digest: digest, PushedAt: pushed}
	}
	for _, tc := range []struct {
		name   string
		answer []string
		want   []string
		err    string
	}{
		{name: "an image came into use", answer: []string{"app@b"}, want: []string{"a", "c", "d"}},
		{name: "the cluster became unreachable", err: "cluster is unreachable", want: []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &registry.FakeClient{
				Repos:  []string{"one", "two"},
				Images: map[string][]registry.Image{"one": {old("a"), old("b"), old("c")}, "two": {old("d")}},
			}
			// The first answer starts the run, the second comes before "a".
			guard := &answers{refs: [][]string{{"app:1"}, {"app:1"}, tc.answer}}
			eng, err := engine.New(engine.Config{}, mustPolicy(t, &policy.Policy{DeleteUntagged: true}),
				engine.WithRegistry(fake), engine.WithGuard(guard), engine.WithInUseMaxAge(0))
			if err != nil {
				t.Fatal(err)
			}
			wantError(t, eng.Run(context.Background()), tc.err)
			assertDeleted(t, fake.Deleted, tc.want...)
			if tc.err != "" && guard.asked != 3 {
				t.Errorf("asked the guard %d times, want the run to stop at the first failure", guard.asked)
			}
		})
	}

	t.Run("not while the answer is fresh, or in a dry run", func(t *testing.T) {
		for _, cfg := range []engine.Config{{}, {DryRun: true}} {
			guard := &answers{refs: [][]string{{"app:1"}}}
			opts := []engine.Option{engine.WithRegistry(images(old("a"), old("b"))), engine.WithGuard(guard)}
			if cfg.DryRun {
				opts = append(opts, engine.WithInUseMaxAge(0))
			}
			eng, err := engine.New(cfg, mustPolicy(t, &policy.Policy{DeleteUntagged: true}), opts...)
			if err != nil {
				t.Fatal(err)
			}
			wantError(t, eng.Run(context.Background()), "")
			if guard.asked != 1 {
				t.Errorf("DryRun=%v: asked the guard %d times, want 1", cfg.DryRun, guard.asked)
			}
		}
	})
}
