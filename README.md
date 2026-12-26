# gar-cleanup

> **Policy-driven cleanup of stale container images in Google Artifact Registry.**

> [!WARNING]
> **Preview: this version does not list or delete any images.** The policy engine and CLI work, but the Artifact Registry client, the Kubernetes guard and the BigQuery audit writer are stubs. Every run, including `--live`, finds 0 repositories and exits successfully. See [Status](#status).

`gar-cleanup` is a Go command-line tool that is being built to run as a scheduled **Cloud Run Job**: you define retention rules in YAML, and it applies them to your **Google Artifact Registry (GAR)** repositories.

[![CI](https://github.com/senet/gar-cleanup/actions/workflows/ci.yml/badge.svg)](https://github.com/senet/gar-cleanup/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.24+-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![GCP](https://img.shields.io/badge/Google%20Cloud-Artifact%20Registry-4285F4?logo=google-cloud&logoColor=white)](https://cloud.google.com/artifact-registry)

## Status

| Part | State |
|------|-------|
| CLI and YAML policy loading | Working |
| Rule evaluation | Works against an in-memory registry |
| Audit events as structured logs | Working |
| Artifact Registry client (list, untag, delete) | Stub: returns no repositories and makes no API calls |
| Kubernetes guard (keep images that workloads use) | Stub: protects nothing |
| BigQuery audit trail | Stub: logs a line, writes no rows |
| Terraform | Draft: no container image is published for the Cloud Run Job |

The delivery plan is in [ARCHITECTURE.md](ARCHITECTURE.md#five-phase-delivery-plan).

If you need age-based or keep-most-recent cleanup today, use Artifact Registry's built-in [cleanup policies](https://docs.cloud.google.com/artifact-registry/docs/repositories/cleanup-policy-overview). This project aims to add protection for images that running workloads use, and an audit trail.

## Features

- **Policy-as-code:** retention rules in `policy.yaml`, reviewed via pull request
- **Dry-run by default:** a live run needs both `--live` and `dry_run: false` in the policy
- **Multi-arch aware:** the per-platform images of a multi-arch image stay for as long as it does
- **Tag protection:** tags that match your `protect_tags` patterns are kept; the sample policy covers `v1.2.3`, `stable` and `production`

Planned:

- **Artifact Registry client:** list, untag and delete real images
- **Kubernetes guard:** keep images that Pods and ReplicaSets use
- **BigQuery audit trail:** record every deletion

## Quick Start

```bash
# Build
make build

# Dry-run (reads policy.yaml; finds 0 repositories until the client is built)
./bin/gar-cleanup run \
  --project my-gcp-project \
  --location us-central1 \
  --policy policy.yaml
```

A live run needs both `--live` and `dry_run: false` in the policy. It deletes nothing in this version.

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

delete_untagged: true  # delete digests with no tags immediately
```

How the rules work together:

- `keep` counts tagged images for each image name, such as `my-repo/api`. With `delete_untagged: false`, the 10 newest untagged images are kept as well.
- The per-platform images of a multi-arch image follow it: they are kept while it is kept, even if they have no tags.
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

The Terraform in `terraform/` is a draft. Before you apply it, build and push your own container image and set `image`, because the default is a placeholder and this repository has no Dockerfile yet. The job deletes nothing until the Artifact Registry client is built.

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
| `--live` | `false` | Allow deletions, if the policy also sets `dry_run: false` (deletes nothing in this version) |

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
