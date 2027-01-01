package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/senet/gar-cleanup/internal/engine"
	"github.com/senet/gar-cleanup/internal/k8s/k8stest"
	"github.com/senet/gar-cleanup/internal/registry"
	"github.com/senet/gar-cleanup/internal/registry/gartest"
	artifactregistry "google.golang.org/api/artifactregistry/v1"
)

func TestVersionCommand(t *testing.T) {
	// Capture stdout since the version command uses fmt.Printf
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	cmd := newRootCmd()
	cmd.SetArgs([]string{"version"})

	if err := cmd.Execute(); err != nil {
		os.Stdout = oldStdout
		t.Fatalf("version command failed: %v", err)
	}

	w.Close()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	os.Stdout = oldStdout

	output := buf.String()
	if !strings.Contains(output, "gar-cleanup") {
		t.Errorf("version output should contain 'gar-cleanup', got: %s", output)
	}
}

func TestRunCommand_MissingProject(t *testing.T) {
	// Ensure env var is not set
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	cmd := newRootCmd()
	cmd.SetArgs([]string{"run", "--project", "", "--policy", ""})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error when project is empty (GAR client creation should fail)")
	}
}

func TestRunCommand_InvalidPolicyFile(t *testing.T) {
	cmd := newRootCmd()
	cmd.SetArgs([]string{"run", "--project", "test-project", "--policy", "/nonexistent/policy.yaml"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for nonexistent policy file")
	}
}

// fakeRegistry holds an app with an old and a new multi-arch image, a release,
// a leftover, and a signature.
func fakeRegistry(t *testing.T) *gartest.Server {
	t.Helper()
	srv := gartest.New(t)
	srv.PageSize = 3
	srv.PollsUntilDone = 1
	srv.Repositories = []*artifactregistry.Repository{
		{Name: "projects/p/locations/us/repositories/docker", Format: "DOCKER", Mode: "STANDARD_REPOSITORY"},
		{Name: "projects/p/locations/us/repositories/maven", Format: "MAVEN", Mode: "STANDARD_REPOSITORY"},
	}
	add := func(digest string, age int, parts []string, tags ...string) *artifactregistry.DockerImage {
		img := &artifactregistry.DockerImage{
			Name:       "projects/p/locations/us/repositories/docker/dockerImages/team/app@" + digest,
			Uri:        "us-docker.pkg.dev/p/docker/team/app@" + digest,
			MediaType:  "application/vnd.oci.image.manifest.v1+json",
			UploadTime: time.Now().AddDate(0, 0, -age).Format(time.RFC3339Nano),
			Tags:       tags,
		}
		for _, part := range parts {
			img.MediaType = "application/vnd.oci.image.index.v1+json"
			img.ImageManifests = append(img.ImageManifests, &artifactregistry.ImageManifest{Digest: part})
		}
		srv.Images = append(srv.Images, img)
		return img
	}
	add("new-amd64", 40, nil)
	add("new-index", 40, []string{"new-amd64"}, "main")
	add("old-amd64", 60, nil)
	add("old-index", 60, []string{"old-amd64"}, "build-7")
	add("release", 400, nil, "v1.2.3")
	add("leftover", 60, nil)
	add("signature", 400, nil).ArtifactType = "application/vnd.dev.cosign.artifact.sig.v1+json"
	return srv
}

func TestRunCommand_AgainstRegistry(t *testing.T) {
	everything := []string{"leftover", "new-amd64", "new-index", "old-amd64", "old-index", "release", "signature"}
	kept := []string{"new-amd64", "new-index", "release", "signature"}

	for _, tc := range []struct {
		name   string
		dryRun string
		args   []string
		left   []string
		err    string
	}{
		{name: "default", dryRun: "false", left: everything},
		{name: "live, but the policy is a dry run", dryRun: "true", args: []string{"--live", "--no-k8s-guard"}, left: everything},
		{name: "live without the guard", dryRun: "false", args: []string{"--live"}, left: everything, err: "--no-k8s-guard"},
		{name: "live", dryRun: "false", args: []string{"--live", "--no-k8s-guard"}, left: kept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "policy.yaml")
			content := "keep: 1\nmax_age: 30d\nprotect_tags: [\"^v[0-9]\"]\ndelete_untagged: true\ndry_run: " + tc.dryRun + "\n"
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			srv := fakeRegistry(t)
			client, err := registry.NewGARClient("p", "us", srv.Options()...)
			if err != nil {
				t.Fatal(err)
			}

			cmd := newRootCmd(engine.WithRegistry(client))
			cmd.SetArgs(append([]string{"run", "--project", "p", "--location", "us", "--policy", path}, tc.args...))
			err = cmd.Execute()
			if (err == nil) != (tc.err == "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("got error %v, want %q", err, tc.err)
			}
			if got := srv.Digests(); !slices.Equal(got, tc.left) {
				t.Errorf("left in the registry: %v, want %v", got, tc.left)
			}
		})
	}
}

func TestRunCommand_WithKubernetesGuard(t *testing.T) {
	everything := []string{"leftover", "new-amd64", "new-index", "old-amd64", "old-index", "release", "signature"}
	onlyOldInUse := []string{"new-amd64", "new-index", "old-amd64", "old-index", "release", "signature"}
	cronJob := `{"spec": {"jobTemplate": {"spec": {"template": {"spec": {"containers": [{"image": "us-docker.pkg.dev/p/docker/team/app:build-7"}]}}}}}}`
	platform := `{"status": {"containerStatuses": [{"imageID": "us-docker.pkg.dev/p/docker/team/app@old-amd64"}]}}`
	unrelated := `{"spec": {"containers": [{"image": "registry.k8s.io/pause:3.10"}]}}`

	for _, tc := range []struct {
		name               string
		resource, workload string
		fail               map[string]int
		args               []string
		left               []string
		err                string
	}{
		{name: "named by tag in a CronJob", resource: "batch/v1/cronjobs", workload: cronJob, args: []string{"--live"}, left: onlyOldInUse},
		{name: "platform image on a node", resource: "v1/pods", workload: platform, args: []string{"--live"}, left: onlyOldInUse},
		{name: "not in use", resource: "v1/pods", workload: unrelated, args: []string{"--live"}, left: []string{"new-amd64", "new-index", "release", "signature"}},
		{name: "dry run", resource: "v1/pods", workload: unrelated, left: everything},
		{name: "not allowed to list", resource: "v1/pods", workload: unrelated, fail: map[string]int{"jobs": 403}, args: []string{"--live"}, left: everything, err: "listing jobs"},
		{name: "unknown context", resource: "v1/pods", workload: unrelated, args: []string{"--live", "--k8s-context", "typo"}, left: everything, err: "typo"},
		{name: "with --no-k8s-guard", resource: "v1/pods", workload: unrelated, args: []string{"--live", "--no-k8s-guard"}, left: everything, err: "no-k8s-guard"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "policy.yaml")
			content := "keep: 1\nmax_age: 30d\nprotect_tags: [\"^v[0-9]\"]\ndelete_untagged: true\ndry_run: false\n"
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			srv := fakeRegistry(t)
			client, err := registry.NewGARClient("p", "us", srv.Options()...)
			if err != nil {
				t.Fatal(err)
			}
			cluster := k8stest.New(t)
			cluster.Fail = tc.fail
			cluster.Add(t, tc.resource, tc.workload)
			kubeconfig := k8stest.Kubeconfig(t, "", map[string]*k8stest.Server{"prod": cluster})

			cmd := newRootCmd(engine.WithRegistry(client))
			cmd.SetArgs(append([]string{"run", "--project", "p", "--location", "us", "--policy", path,
				"--kubeconfig", kubeconfig, "--k8s-context", "prod"}, tc.args...))
			err = cmd.Execute()
			if (err == nil) != (tc.err == "") || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("got error %v, want %q", err, tc.err)
			}
			if got := srv.Digests(); !slices.Equal(got, tc.left) {
				t.Errorf("left in the registry: %v, want %v", got, tc.left)
			}
		})
	}
}

func TestRootCommand_Help(t *testing.T) {
	cmd := newRootCmd()
	buf := new(bytes.Buffer)
	cmd.SetOut(buf)
	cmd.SetArgs([]string{"--help"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("help command failed: %v", err)
	}

	output := buf.String()
	if !strings.Contains(output, "gar-cleanup") {
		t.Errorf("help output should contain 'gar-cleanup', got: %s", output)
	}
}

func TestRunCommand_DefaultFlags(t *testing.T) {
	cmd := newRootCmd()
	runCmd, _, err := cmd.Find([]string{"run"})
	if err != nil {
		t.Fatalf("could not find 'run' subcommand: %v", err)
	}

	// Check default flag values
	policyFlag := runCmd.Flags().Lookup("policy")
	if policyFlag == nil {
		t.Fatal("--policy flag not found")
	}
	if policyFlag.DefValue != "policy.yaml" {
		t.Errorf("expected --policy default 'policy.yaml', got %q", policyFlag.DefValue)
	}

	liveFlag := runCmd.Flags().Lookup("live")
	if liveFlag == nil {
		t.Fatal("--live flag not found")
	}
	if liveFlag.DefValue != "false" {
		t.Errorf("expected --live default 'false', got %q", liveFlag.DefValue)
	}

	locationFlag := runCmd.Flags().Lookup("location")
	if locationFlag == nil {
		t.Fatal("--location flag not found")
	}
	if locationFlag.DefValue != "us-central1" {
		t.Errorf("expected --location default 'us-central1', got %q", locationFlag.DefValue)
	}
}
