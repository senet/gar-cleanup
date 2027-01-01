# gar-cleanup

> **Policy-driven cleanup of stale container images in Google Artifact Registry.**

> [!WARNING]
> **Preview: a live run deletes images for good.** A live run refuses to start until you name the Kubernetes clusters that use your images, or pass `--no-k8s-guard`. The Artifact Registry client is tested against a stand-in server, not against a live registry, and the guard hasn't been tried on GKE. Read the dry run before you delete anything. See [Status](#status).

`gar-cleanup` is a Go command-line tool that is being built to run as a scheduled **Cloud Run Job**: you define retention rules in YAML, and it applies them to your **Google Artifact Registry (GAR)** repositories.

[![CI](https://github.com/senet/gar-cleanup/actions/workflows/ci.yml/badge.svg)](https://github.com/senet/gar-cleanup/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.24+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![GCP](https://img.shields.io/badge/Google%20Cloud-Artifact%20Registry-4285F4?logo=google-cloud&logoColor=white)](https://cloud.google.com/artifact-registry)

## Status

| Part | State |
|------|-------|
| CLI and YAML policy loading | Working |
| Rule evaluation | Working |
| Audit events as structured logs | Working |
| Artifact Registry client (list and delete) | Working against a stand-in server; not yet tried on a live registry |
| Kubernetes guard (keep images that workloads use) | Working against a Kubernetes API server; not yet tried on GKE |
| BigQuery audit trail | Not built: audit events go to the log only |
| Terraform | Draft: no container image is published for the Cloud Run Job |

The delivery plan is in [ARCHITECTURE.md](ARCHITECTURE.md#five-phase-delivery-plan).

If you need age-based or keep-most-recent cleanup today, use Artifact Registry's built-in [cleanup policies](https://docs.cloud.google.com/artifact-registry/docs/repositories/cleanup-policy-overview). This project adds protection for images that Kubernetes workloads use, and aims to add an audit trail.

## Features

- **Kubernetes guard:** images that your clusters use are kept, whatever the policy says
- **Policy-as-code:** retention rules in `policy.yaml`, reviewed via pull request
- **Dry-run by default:** a live run needs both `--live` and `dry_run: false` in the policy
- **Multi-arch aware:** the per-platform images of a multi-arch image stay for as long as it does
- **Careful deletions:** an image is checked again just before it is deleted, and skipped with an error if its tags have changed
- **Tag protection:** tags that match your `protect_tags` patterns are kept; the sample policy covers `v1.2.3`, `stable` and `production`

Planned:

- **BigQuery audit trail:** record every deletion

## Install

On Linux or macOS, this downloads the release, verifies its checksum and installs the binary in `/usr/local/bin`. On a Mac without `sha256sum`, use `shasum -a 256` instead.

```bash
VERSION=v0.2.0
FILE=gar-cleanup_$(uname -s | tr A-Z a-z)_$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/').tar.gz
URL=https://github.com/senet/gar-cleanup/releases/download/$VERSION

curl -fsSLO "$URL/$FILE" && curl -fsSLO "$URL/checksums.txt" &&
  grep " $FILE\$" checksums.txt | sha256sum -c - &&
  tar -xzf "$FILE" gar-cleanup &&
  sudo install gar-cleanup /usr/local/bin/

gar-cleanup version
```

For Windows, get the zip file from the [releases page](https://github.com/senet/gar-cleanup/releases). To build from source, run `make build`, which writes `bin/gar-cleanup`.

## Quick Start

```bash
# Get the sample policy
curl -fsSLO https://raw.githubusercontent.com/senet/gar-cleanup/v0.2.0/policy.yaml

# Sign in with an account that can read the repositories
gcloud auth application-default login

# Dry-run: logs what it would delete, and deletes nothing.
# Repeat --k8s-context for every cluster that uses these images.
gar-cleanup run \
  --project my-gcp-project \
  --location us-central1 \
  --policy policy.yaml \
  --k8s-context my-cluster
```

To delete for real, check the dry run's log first. Then set `dry_run: false` in the policy, and add `--live` to the command.

`gar-cleanup` covers the standard Docker repositories in one location. It skips virtual and remote repositories and other formats. Deleting needs the Artifact Registry Repository Administrator role (`roles/artifactregistry.repoAdmin`).

## Kubernetes Guard

The guard reads the workloads of each cluster you name and keeps every image they use. It can only protect what it can see, so name **every** cluster that pulls from these repositories.

```bash
# Contexts from $KUBECONFIG or ~/.kube/config, one for each cluster
gar-cleanup run ... --k8s-context prod --k8s-context staging

# The current context of another kubeconfig file
gar-cleanup run ... --kubeconfig ./prod.kubeconfig

# The cluster that gar-cleanup itself runs in
gar-cleanup run ... --k8s-in-cluster
```

**What it keeps.** Images named or run by Pods, Deployments, ReplicaSets, StatefulSets, DaemonSets, Jobs, CronJobs, ReplicationControllers and PodTemplates in all namespaces. That includes init and ephemeral containers, image volumes, workloads scaled to zero, suspended CronJobs, and the earlier versions that `kubectl rollout undo` can return to.

**How it matches.**

- By digest, under any image name. If a node runs one platform of a multi-arch image, the whole multi-arch image is kept.
- By tag, if the image name within the repository is the same. The registry and repository don't have to match, because the same image can also be pulled through `gcr.io`, a virtual repository or a mirror. So `dev/api:v1` is kept too while a cluster uses `prod/api:v1`.

**When it stops the run.** If a cluster can't be reached, refuses access to any of these resources or has no workloads at all, the run stops with an error instead of treating its images as unused. A live run reads the clusters again when its information is more than five minutes old.

**What it can't see.**

- Clusters you didn't name, and other users of the registry such as Cloud Run, Compute Engine, CI jobs and developers' machines
- Images named only in custom resources, such as an Argo `CronWorkflow` or a Tekton `Task`, or in a container's environment variables or arguments, while no Pod uses them
- Helm releases and Git revisions that the cluster no longer holds

Protect those with `protect_tags`.

**Access.** The guard only lists workloads. [`kubernetes/guard-rbac.yaml`](kubernetes/guard-rbac.yaml) has a role with exactly that; set the account's name in it and apply it to each cluster. On GKE, the account also needs `roles/container.clusterViewer` to sign in, and the kubeconfig needs [`gke-gcloud-auth-plugin`](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/cluster-access-for-kubectl). Kubernetes 1.21 or later is required.

If no cluster uses the repositories, pass `--no-k8s-guard` instead.

## Policy File

Edit `policy.yaml` to configure retention rules:

```yaml
dry_run: true          # a live run needs false here and the --live flag

keep: 10               # retain the 10 most-recently pushed tagged images of each image name
max_age: 30d           # delete other images older than 30 days

protect_tags:          # these tags are NEVER deleted
  - "^v\\d+\\.\\d+\\.\\d+$"   # semver releases
  - "^stable$"
  - "^production$"

delete_untagged: true  # delete images with no tags once they are a day old
```

How the rules work together:

- `keep` counts tagged images for each image name, such as `my-repo/api`. With `delete_untagged: false`, the 10 newest untagged images are kept as well.
- The per-platform images of a multi-arch image follow it: they are kept while it is kept, even if they have no tags.
- Untagged images less than a day old are kept, because they may belong to a build that is still being pushed. Signatures, SBOMs and other artifacts attached to an image are kept too, even after that image is gone.
- If a deletion fails, the run carries on with the other images, then exits with an error.
- Unknown keys, a negative `keep` and a `max_age` that isn't a positive duration are errors, so a typo can't switch off a rule. If `dry_run` is left out, it is `true`.

Policy changes must go through a pull request — the policy is applied on the next scheduled run.

## Development

**Requirements:** Go 1.24+

```bash
# Build
make build

# Run tests
make test

# Coverage report
make cover
```

## Deployment

The Terraform in `terraform/` is a draft. Before you apply it, build and push your own container image and set `image`, because the default is a placeholder and this repository has no Dockerfile yet. The job only does dry runs, because its arguments leave out `--live`. It doesn't use the Kubernetes guard yet: for that, its container image needs a kubeconfig and `gke-gcloud-auth-plugin`, and its arguments need `--k8s-context`. Keep it to dry runs until then, unless no cluster uses the repositories.

```bash
cd terraform
terraform init
terraform plan -var="project_id=my-gcp-project" -var="image=YOUR_IMAGE"
```

It defines:
- A `gar-cleanup` service account, with project-wide Artifact Registry repo admin (narrow this before real use)
- A Cloud Run Job that executes the cleanup binary
- A Cloud Scheduler job that triggers it daily at 02:00 UTC
- A BigQuery table for audit events (nothing is written to it yet)

See [ARCHITECTURE.md](ARCHITECTURE.md) for full design documentation.

## Commands

| Command | Description |
|---------|-------------|
| `gar-cleanup run` | Execute a cleanup run (dry-run by default) |
| `gar-cleanup version` | Print version, commit, and build date |

### `run` flags

| Flag | Default | Description |
|------|---------|-------------|
| `--policy` | `policy.yaml` | Path to YAML policy file |
| `--project` | `$GOOGLE_CLOUD_PROJECT` | GCP project ID |
| `--location` | `us-central1` | GAR location |
| `--live` | `false` | Allow deletions, if the policy also sets `dry_run: false` |
| `--k8s-context` | | Keep the images that the cluster of this kubeconfig context uses; repeat it for every cluster |
| `--kubeconfig` | `$KUBECONFIG` or `~/.kube/config` | Kubeconfig file; without `--k8s-context`, its current context is used |
| `--k8s-in-cluster` | `false` | Keep the images that the cluster gar-cleanup runs in uses |
| `--no-k8s-guard` | `false` | Allow `--live` without checking which images Kubernetes workloads use; can't be combined with the three flags above |

## Architecture

See [ARCHITECTURE.md](ARCHITECTURE.md) for the full design, component map, and delivery phases.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md).

## Security

To report a vulnerability, see [.github/SECURITY.md](.github/SECURITY.md). **Do not open a public issue.**

## License

Apache 2.0 — see [LICENSE](LICENSE).

---

<sub>**Related topics:** container image lifecycle, Google Artifact Registry cleanup, GCP cost optimization, Kubernetes image garbage collection, container retention policy, Cloud Run scheduled jobs, DevOps automation, SRE tooling, infrastructure as code, policy-as-code</sub>
