# Architecture

## Platform Overview

`gar-cleanup` is a Go binary that manages the lifecycle of container images stored in **Google Artifact Registry (GAR)**. It is a policy-driven tool designed to run as a scheduled **Cloud Run Job**.

> This document describes the target design. The BigQuery writer isn't built yet, so audit events go to the log only. The Cloud Run Job in `terraform/` doesn't use the Kubernetes guard yet. See the delivery plan below.

The system is designed to provide:
- **Policy-as-code** image retention rules (YAML, reviewed via PR)
- **Kubernetes guard** to prevent deletion of images actively in use by workloads
- **BigQuery audit trail** for cost attribution and compliance
- **Dry-run by default** for safe operation

---

## System Diagrams

### Cleanup Execution Flow

![Cleanup Execution Flow](cleanup_execution_flow.svg)

### Image Lifecycle Platform Architecture

![Image Lifecycle Platform Architecture](image_lifecycle_platform_architecture.svg)

---

## Five-Phase Delivery Plan

| Phase | Scope | Status |
|-------|-------|--------|
| **1 – Core Engine** | Go binary, Cobra CLI, policy engine, engine orchestration, dry-run mode | ✅ Done |
| **2 – K8s Guard** | client-go integration; protect images that workloads use | ✅ Done, tested against a Kubernetes API server, not on GKE |
| **3 – Real GAR Client** | Artifact Registry REST API calls via google.golang.org/api | ✅ Done, tested against a stand-in server |
| **4 – BigQuery Audit** | Stream deletion events to BQ for dashboards | 🔲 Not built (`BigQueryWriter` returns an error; `LogWriter` active) |
| **5 – Multi-region** | Iterate over multiple GAR locations and registries | 🔲 Planned |

---

## Component Map

```
cmd/gar-cleanup/
  main.go             ← Cobra CLI: `run` and `version` subcommands

internal/
  policy/
    policy.go         ← YAML policy loading, tag regex protection, duration parsing
    policy_test.go    ← Policy validation and evaluation tests
  registry/
    registry.go       ← Client interface (ListRepositories, ListImages, DeleteImage)
    gar.go            ← GARClient (Artifact Registry REST API) + FakeClient for tests
    gartest/          ← Stand-in Artifact Registry server for tests
  engine/
    engine.go         ← Orchestrates inventory → evaluation → delete → audit
    engine_test.go    ← Engine tests using FakeClient
  k8s/
    guard.go          ← Guard interface, NoopGuard
    images.go         ← Set of images in use, matched by digest or by name and tag
    cluster.go        ← ClusterGuard: reads the workloads of one or more clusters (client-go)
    k8stest/          ← Stand-in Kubernetes API server for tests
  audit/
    audit.go          ← Writer interface, LogWriter (active), BigQueryWriter stub (→ phase 4)

kubernetes/
  guard-rbac.yaml     ← Role that lets the guard list workloads

terraform/
  main.tf             ← Service account, Cloud Run Job, Scheduler, BigQuery table
  variables.tf        ← Input variables
  outputs.tf          ← Output values

policy.yaml           ← Default policy (dry_run: true, keep: 10, max_age: 30d)
```

---

## Key Architectural Decisions

### 1. Dry-run by default
The policy file defaults to `dry_run: true`. Live deletions need an explicit `--live` flag **and** `dry_run: false` in the policy. If the policy leaves `dry_run` out, it is `true`.

### 2. Policy-as-code
`policy.yaml` is committed to the repository and changes go through pull request review. The policy is mounted into the Cloud Run Job at runtime (via Secret Manager volume in production).

### 3. Functional options for testability
The `Engine` accepts `WithRegistry`, `WithGuard`, and `WithAuditor` options so all external dependencies can be replaced with fakes in unit tests — no mocking frameworks required.

### 4. Interface-first design
`registry.Client`, `k8s.Guard`, and `audit.Writer` are Go interfaces. The production implementations (GAR API, client-go, BigQuery) are replaced by stubs/fakes during testing without any changes to the engine.

### 5. Cloud Run Job (not a long-running service)
The cleanup task has a defined start and end. Cloud Run Jobs provide exactly-once execution semantics, built-in retries, and native IAM integration — a better fit than a Deployment or Cloud Function.

---

## Authentication Design

```
Cloud Scheduler → HTTP POST → Cloud Run Job
                                    ↓
                          google_service_account "gar-cleanup"
                                    ↓
                    ┌───────────────┼───────────────┐
                    ↓               ↓               ↓
          artifactregistry    container.cluster  bigquery.data
          .repoAdmin          Viewer             Editor
```

Authentication uses **Workload Identity** — the Cloud Run Job runs as the `gar-cleanup` service account and receives short-lived tokens automatically. No key files are stored or rotated manually.

For local development, `gcloud auth application-default login` provides equivalent credentials.

The guard connects with a kubeconfig or an in-cluster service account. `roles/container.clusterViewer` only lets the account sign in to GKE clusters; permission to list workloads comes from `kubernetes/guard-rbac.yaml`, applied to each cluster.

---

## Policy Engine Design

```
LoadFile(path) → Policy{
  keep:            int           // retain N most-recent tagged images per image name
  max_age:         duration      // delete images older than this
  protect_tags:    []*regexp     // never delete matching tags
  delete_untagged: bool          // delete digests with no tags
  dry_run:         bool          // policy-level dry-run override, true if left out
}
```

### Evaluation order (per image, newest-first)

1. **K8s guard** — if a workload uses the digest, a per-platform image it points to, or one of its tags, `actionK8sProtect`
2. **Untagged** — if attached to another image (a signature or SBOM) or less than a day old, `actionRetain`; otherwise, if `delete_untagged: true`, `actionDelete`
3. **Protected tag** — if any tag matches `protect_tags`, `actionRetain`
4. **Keep count** — if among the `keep` newest with the same image name, `actionRetain`. Tagged and untagged images are ranked separately, and the untagged parts of a multi-arch image aren't ranked
5. **Max age** — if pushed before cutoff, `actionDelete`. An unknown push time doesn't count as old
6. **Default** — `actionRetain`

### Multi-arch images

A multi-arch image is an index that points to per-platform images, which usually have no tags. `registry.Image.Children` lists them, and the registry client must fill it in or fail: Artifact Registry returns them as `imageManifests` on a `DockerImage`.

Images are processed parents first. When an image is retained, protected, or fails to delete, everything it points to is retained as well. An index is therefore never left without its parts.

---

## Artifact Registry Client

`GARClient` uses the official Go library for the Artifact Registry REST API (`google.golang.org/api/artifactregistry/v1`).

| Step | API method | Notes |
|------|------------|-------|
| List repositories | `repositories.list` | Keeps Docker repositories in standard mode |
| List images | `dockerImages.list` | If a multi-arch image comes without its parts, it reads the image on its own, and fails the repository if they are still missing |
| Check | `dockerImages.get` | Right before a deletion; a changed set of tags stops it |
| Delete | `packages.versions.delete` | `force=true` only for images that were listed with tags |
| Wait | `operations.get` | A deletion counts only once the operation has finished without an error |

Tags are not removed separately. `force=true` deletes the image and its tags in one step, so a failure leaves both in place. An untagged image is deleted without `force`, so the API refuses if it has been tagged in the meantime.

An artifact counts as attached to another image if the API reports an `artifactType` for it. Such artifacts stay after their image is deleted.

---

## Kubernetes Guard

`ClusterGuard` lists ten built-in resources in every cluster it is given: Pods, PodTemplates, ReplicationControllers, ControllerRevisions, DaemonSets, Deployments, ReplicaSets, StatefulSets, CronJobs and Jobs. Pods alone aren't enough: a CronJob between runs, a workload scaled to zero and the version that a rollback returns to have none.

It uses client-go's dynamic client and collects image fields by name at any depth, rather than through typed structs. Typed structs drop fields that are newer than the library, such as the digest of an image volume in a Pod's status (Kubernetes 1.36).

| Case | What happens |
|------|--------------|
| Image named by digest, or reported by a node | Matched by digest, under any image name |
| Image named by tag | Matched by tag and by image name within the repository. The registry and repository are ignored, because `gcr.io`, virtual repositories and mirrors serve the same image under another path |
| Node reports one platform of a multi-arch image | The multi-arch image that points to it is kept, with all its parts |
| Cluster unreachable, or any of the resources can't be listed | The run stops: missing information would look like "no image is in use" |
| Cluster without any workload | The run stops, because it is more likely the wrong cluster |
| Long live run | Before a deletion, the clusters are read again if the last reading is over five minutes old. If that fails, the run stops |

A live run can't start without a guard, unless `--no-k8s-guard` accepts that.

---

## Observability Design

| Signal | Implementation | Phase |
|--------|---------------|-------|
| Structured logs | `log/slog` JSON to Cloud Logging | ✅ Now |
| Audit events (dry-run) | `LogWriter` → Cloud Logging | ✅ Now |
| Audit events (live) | `BigQueryWriter` → BQ table | Phase 4 |
| Metrics | Cloud Monitoring via Cloud Run built-ins | Phase 5 |
| Alerting | BQ scheduled query → Cloud Monitoring | Phase 5 |

All log lines include `project`, `location`, `mode`, `repository`, `digest`, and `reason` fields for easy filtering in Cloud Logging.
