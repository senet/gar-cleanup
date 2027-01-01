package k8s_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/senet/gar-cleanup/internal/k8s"
	"github.com/senet/gar-cleanup/internal/k8s/k8stest"
)

func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

func pod(name, image string) string {
	return fmt.Sprintf(`{"kind": "Pod", "metadata": {"namespace": "default", "name": %q}, "spec": {"containers": [{"image": %q}]}}`, name, image)
}

func inUse(t *testing.T, cfg k8s.Config) (*k8s.Images, error) {
	t.Helper()
	guard, err := k8s.NewClusterGuard(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return guard.InUse(context.Background())
}

func TestClusterGuard_FindsImagesOfEveryWorkload(t *testing.T) {
	template := func(image string) string {
		return `"template": {"metadata": {"labels": {"image": "label"}}, "spec": {"containers": [{"image": "` + image + `"}]}}`
	}
	srv := k8stest.New(t)
	srv.Add(t, "v1/pods", `{"spec": {
		"containers": [{"image": "r/container:1", "env": [{"name": "image", "value": "r/env:1"}]}],
		"initContainers": [{"image": "r/init:1"}],
		"ephemeralContainers": [{"image": "r/debug:1"}],
		"volumes": [{"name": "model", "image": {"reference": "r/volume:1", "pullPolicy": "Always"}}]
	}, "status": {
		"containerStatuses": [{"image": "r/status:1", "imageID": "r/container@`+digest("a")+`",
			"volumeMounts": [{"name": "model", "volumeStatus": {"image": {"imageRef": "r/volume@`+digest("b")+`"}}}]}],
		"initContainerStatuses": [{"image": "", "imageID": "r/init@`+digest("c")+`"}]
	}}`)
	srv.Add(t, "v1/podtemplates", `{`+template("r/podtemplate:1")+`}`)
	srv.Add(t, "v1/replicationcontrollers", `{"spec": {`+template("r/rc:1")+`}}`)
	srv.Add(t, "apps/v1/controllerrevisions", `{"data": {"spec": {`+template("r/revision:1")+`}}}`)
	srv.Add(t, "apps/v1/daemonsets", `{"spec": {`+template("r/daemonset:1")+`}}`)
	srv.Add(t, "apps/v1/deployments", `{"spec": {`+template("r/deployment:1")+`}}`)
	srv.Add(t, "apps/v1/replicasets", `{"spec": {"replicas": 0, `+template("r/replicaset:1")+`}}`)
	srv.Add(t, "apps/v1/statefulsets", `{"spec": {`+template("r/statefulset:1")+`}}`)
	srv.Add(t, "batch/v1/cronjobs", `{"kind": "CronJob", "metadata": {"namespace": "ops", "name": "nightly"},
		"spec": {"suspend": true, "jobTemplate": {"spec": {`+template("r/cronjob:1")+`}}}}`)
	srv.Add(t, "batch/v1/jobs", `{"spec": {`+template("r/job:1")+`}}`)

	images, err := inUse(t, k8s.Config{Kubeconfig: k8stest.Kubeconfig(t, "prod", map[string]*k8stest.Server{"prod": srv})})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"container", "init", "debug", "volume", "status", "podtemplate", "rc", "revision",
		"daemonset", "deployment", "replicaset", "statefulset", "cronjob", "job"} {
		if _, ok := images.Tag(name, "1"); !ok {
			t.Errorf("image %s:1 isn't in use", name)
		}
	}
	for _, c := range []string{"a", "b", "c"} {
		if _, ok := images.Digest(digest(c)); !ok {
			t.Errorf("digest %s isn't in use", c)
		}
	}
	if want := 14 + 3; images.Len() != want {
		t.Errorf("got %d references, want %d", images.Len(), want)
	}
	if user, _ := images.Tag("cronjob", "1"); user != "prod: CronJob ops/nightly" {
		t.Errorf("got user %q", user)
	}
}

func TestClusterGuard_ReadsEveryPage(t *testing.T) {
	for _, expire := range []bool{false, true} {
		t.Run(fmt.Sprintf("expire=%v", expire), func(t *testing.T) {
			srv := k8stest.New(t)
			srv.PageSize, srv.Expire = 2, expire
			for i := range 5 {
				srv.Add(t, "v1/pods", pod(fmt.Sprint(i), fmt.Sprintf("r/app:%d", i)))
			}
			images, err := inUse(t, k8s.Config{Kubeconfig: k8stest.Kubeconfig(t, "c", map[string]*k8stest.Server{"c": srv})})
			if err != nil {
				t.Fatal(err)
			}
			if images.Len() != 5 {
				t.Errorf("got %d references, want 5", images.Len())
			}
		})
	}
}

func TestClusterGuard_Contexts(t *testing.T) {
	servers := map[string]*k8stest.Server{}
	for _, name := range []string{"prod", "staging", "dev"} {
		servers[name] = k8stest.New(t)
		servers[name].Add(t, "v1/pods", pod("app", "r/app:"+name))
	}
	path := k8stest.Kubeconfig(t, "dev", servers)
	noCurrent := k8stest.Kubeconfig(t, "", servers)
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)
	t.Setenv("KUBERNETES_SERVICE_HOST", "") // even if the tests run in a cluster

	for _, tc := range []struct {
		name string
		cfg  k8s.Config
		want []string
		err  string
	}{
		{name: "nothing", err: "no cluster"},
		{name: "contexts", cfg: k8s.Config{Contexts: []string{"prod", "staging"}}, want: []string{"prod", "staging"}},
		{name: "current context", cfg: k8s.Config{Kubeconfig: path}, want: []string{"dev"}},
		{name: "file and context", cfg: k8s.Config{Kubeconfig: noCurrent, Contexts: []string{"prod"}}, want: []string{"prod"}},
		{name: "no current context", cfg: k8s.Config{Kubeconfig: noCurrent}, err: "no current context"},
		{name: "unknown context", cfg: k8s.Config{Contexts: []string{"prod", "production"}}, err: `no context "production"`},
		{name: "empty context", cfg: k8s.Config{Contexts: []string{""}}, err: `no context ""`},
		{name: "missing file", cfg: k8s.Config{Kubeconfig: "/does/not/exist"}, err: "no such file"},
		{name: "empty file", cfg: k8s.Config{Kubeconfig: empty}, err: "no current context"},
		{name: "not in a cluster", cfg: k8s.Config{InCluster: true}, err: "gar-cleanup runs in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			guard, err := k8s.NewClusterGuard(tc.cfg)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("got error %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			images, err := guard.InUse(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for name := range servers {
				if _, ok := images.Tag("app", name); ok {
					got = append(got, name)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("read clusters %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClusterGuard_FailsUnlessItSeesEverything(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*k8stest.Server)
		err   string
	}{
		{name: "one resource is forbidden", setup: func(s *k8stest.Server) { s.Fail = map[string]int{"cronjobs": http.StatusForbidden} }, err: "listing cronjobs"},
		{name: "one resource is missing", setup: func(s *k8stest.Server) { s.Fail = map[string]int{"replicasets": http.StatusNotFound} }, err: "listing replicasets"},
		{name: "the API fails", setup: func(s *k8stest.Server) { s.Fail = map[string]int{"pods": http.StatusInternalServerError} }, err: "listing pods"},
		{name: "unreachable", setup: func(s *k8stest.Server) { s.URL = "https://127.0.0.1:1" }, err: "listing pods"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			good, bad := k8stest.New(t), k8stest.New(t)
			good.Add(t, "v1/pods", pod("app", "r/app:1"))
			bad.Add(t, "v1/pods", pod("app", "r/app:1"))
			tc.setup(bad)
			path := k8stest.Kubeconfig(t, "", map[string]*k8stest.Server{"good": good, "bad": bad})

			images, err := inUse(t, k8s.Config{Kubeconfig: path, Contexts: []string{"good", "bad"}})
			if err == nil || !strings.Contains(err.Error(), `cluster "bad": `+tc.err) {
				t.Errorf("got error %v, want %q", err, tc.err)
			}
			if images != nil {
				t.Error("got images from a guard that failed")
			}
		})
	}

	t.Run("no workloads", func(t *testing.T) {
		_, err := inUse(t, k8s.Config{Kubeconfig: k8stest.Kubeconfig(t, "c", map[string]*k8stest.Server{"c": k8stest.New(t)})})
		if err == nil || !strings.Contains(err.Error(), "no workloads at all") {
			t.Errorf("got error %v", err)
		}
	})
}

// The guard fails if it may not list a resource, so the role must name them all.
func TestRBACManifestMatchesWorkloads(t *testing.T) {
	manifest, err := os.ReadFile("../../kubernetes/guard-rbac.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var granted []string
	for _, m := range regexp.MustCompile(`(?m)^    resources: \[(.*)\]$`).FindAllStringSubmatch(string(manifest), -1) {
		granted = append(granted, strings.Split(m[1], ", ")...)
	}
	slices.Sort(granted)
	if want := k8s.WorkloadResources(); !slices.Equal(granted, want) {
		t.Errorf("the manifest grants %v, want %v", granted, want)
	}
}
