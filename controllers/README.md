# Gecko Controllers

The controllers module contains the Kubernetes-style reconciliation controllers that drive the Gecko lifecycle. Each controller is independently deployable as a subcommand of the `gecko-controllers` binary.

## Reconciliation Model

Gecko controllers follow the same reconciliation loop pattern used by Kubernetes itself, built on top of [controller-runtime](https://pkg.go.dev/sigs.k8s.io/controller-runtime):

1. **Watch** a resource type (e.g., `Cluster`, `NodePool`) for changes
2. **Enqueue** a `reconcile.Request` when a create, update, or delete event occurs
3. **Reconcile** — compare desired state (`.spec`) against current state (`.status`), take action to converge, and update status
4. **Requeue** to retry later if the desired state isn't yet reached

This approach is:
- **Declarative** — controllers react to desired state, not imperative commands
- **Level-triggered** — reconciliation is idempotent; it doesn't matter *what* changed, the controller always computes the full diff from current state
- **Eventually consistent** — if a reconcile fails, it requeues and retries until convergence

Gecko controllers use controller-runtime's `Manager`, `Reconciler` interface, and caching client to watch resources from the platform API, applying the same operator pattern used across the Kubernetes ecosystem.

## Architecture Overview

```mermaid
graph TD
    A[Cluster CR] -->|reconciles| B[placement]
    A -->|reconciles| C[version-resolution]
    A -->|reconciles| L[slug]
    A ---|has .status| K((Cluster .status))

    B -->|writes PlacementResult| K
    C -->|writes VersionResolution| K
    L -->|writes Spec.Slug + label| A

    K -->|PlacementResult + VR + Slug| D[hc-controller]

    E[NodePool CR] -->|reconciles| G[nodepoolvrresolution]
    G -->|VersionResolution| F[nodepool-controller]
    F -.->|reads parent Cluster status| K

    D --> X[Gecko Firestore transport]
    F --> X

    subgraph T[Cross-cluster transport]
        direction LR
        S[(Firestore<br/>specs)]
        I[kube-applier-gcp]
        J[Kubernetes API]
        ST[(Firestore<br/>status)]
    end

    X -->|writes desires<br/>datastore.user| S
    S -.->|snapshot listeners<br/>datastore.viewer| I
    I -->|apply/read/delete| J
    J -->|observed resource state| I
    I -->|writes status<br/>datastore.user| ST
    ST -->|read status<br/>datastore.viewer| X

    style K fill:#f5a623,color:#fff
    style B fill:#4a90d9,color:#fff
    style C fill:#4a90d9,color:#fff
    style L fill:#4a90d9,color:#fff
    style D fill:#e07b39,color:#fff
    style F fill:#e07b39,color:#fff
    style G fill:#4a90d9,color:#fff
    style X fill:#e07b39,color:#fff
    style S fill:#50b83c,color:#fff
    style ST fill:#50b83c,color:#fff
    style I fill:#9b59b6,color:#fff
    style J fill:#9b59b6,color:#fff
```

## Controllers

### placement

Reconciles `Cluster` resources. Selects an eligible management cluster and DNS base domain for newly created clusters.

- Discovers management clusters dynamically from GCP Secret Manager (secrets labeled `mc-registration=true`)
- Filters by `mode=active`, caches results for 30s
- Round-robins across eligible MCs and configured DNS domains
- Writes `Status.PlacementResult` (ManagementClusterName, BaseDomain)

### slug

Reconciles `Cluster` resources. Allocates each cluster a DNS slug that makes the cluster's DNS names — `<safeName>-<slug>.<baseDomain>` — unique across all clusters (GCP-1572: the literal `user` slug, namespaced cluster names, and the 17-character safeName truncation could otherwise collide, silently crossing DNS zones, routes, and certificates between clusters).

- The slug is the first 8 hex characters of the SHA-256 of the cluster UID, persisted exactly once in the private `spec.slug` and the `gcp.managed.openshift.io/dns-slug` label; it is never recomputed.
- Collision treatment uses the label as a reservation: the controller writes its candidate slug to the label, verifies through the uncached API reader that no other cluster holds the same `<safeName, slug>` segment, and tie-breaks by UID (lowest UID keeps the slug; losers extend theirs with a discriminator character). Clusters mid-deletion still count — they own DNS records until teardown finishes.
- Clusters whose DNS was already published (`status.hostedClusterResult.apiEndpoint` set) are backfilled with `user` verbatim, the slug their names already use; `user` is not valid hex, so it never interacts with hash allocation.
- Reports the `SlugComputed` condition. Deletion is never gated on a slug.

Once every cluster carries a persisted slug, the transitional `user` fallback in the hc manifest builder will be removed.

### version-resolution

Reconciles `Cluster` resources. Resolves the requested release image from the cluster-scoped `Version` catalog populated by version-sync.

- Reads the Version named after the requested release and checks its channel-group membership
- Writes `Status.VersionResolution` (ReleaseVersion, ReleaseImage, CincinnatiChannel, ChannelGroup)
- Pins the image once resolved for a version and channel group, even if the catalog changes or removes the release
- Retains the existing CVO channel calculation; fleet authorization may advance that channel without changing the pinned image
- Catalog rejection is terminal for the current spec generation: publishing or changing a Version does not retry a rejected Cluster; change the spec or recreate the resource to submit another attempt
- Reports `VersionNotFoundInCatalog` or `VersionNotInChannelGroup` for unavailable releases; API and cache errors remain retryable

Before promoting the resolver deployment:

- [ ] Verify version-sync is healthy and the environment's Channels are configured.
- [ ] Confirm the catalog contains the required releases, channel-group memberships, and release images.

An empty catalog blocks new or changed requests. Rejected Cluster requests require a spec change or recreation after the catalog is corrected. Initial NodePool installs retry the exact release stored in their spec until it is published in the requested channel. Catalog rejection before submission of an approved NodePool upgrade remains terminal for the current generation. There is no fallback to a different release.

### nodepool-vr (NodePool Version Resolution)

Reconciles `NodePool` resources using the same catalog lookup, channel membership checks, and image pinning as version-resolution. An omitted or empty initial version inherits and pins the parent control plane's exact version before image resolution or dispatch. Use the observed parent version when available, otherwise its exact installation target; wait and retry if neither is resolved. Explicit versions require a complete release and are preserved. During initial installation, both inherited and explicit versions use the stored spec as the source of truth and retry catalog misses or channel mismatches across restarts without requiring a spec change. An approved upgrade rejected before submission retains the coordinator's terminal failure behavior: catalog recovery alone does not reapprove that generation. Once pinned, later parent or catalog updates cannot move the target. Upgrades continue to require an exact release. It preserves the existing default channel group (`candidate`); clusters default to `stable`. Neither resolver queries an external release source. version-sync remains responsible for synchronizing the catalog from its configured source: Cincinnati (`--source-type=cincinnati`, default) or the release controller (`--source-type=release-controller`).

### hc-controller (HostedCluster Controller)

Reconciles `Cluster` resources. Builds and applies HostedCluster manifests to the assigned management cluster.

**Readiness gates (must pass before applying):**
1. Placement ready (`Status.PlacementResult.ManagementClusterName` set)
2. Version resolution ready (`Status.VersionResolution` set)
3. Version match (resolved version matches `Spec.Release.Version`)
4. Slug allocated (`Spec.Slug` set; clusters wait behind `SlugNotComputed` until the slug-controller allocates or backfills one)

Builds HyperShift HostedCluster manifests from the cluster spec (GCP platform fields, workload identity, service accounts, networking) and applies them via the transport layer. Tracks `ResourcesApplied`, `HostedClusterAvailable`, and `ApiCertificateReady` conditions.

**Ingress capability.** Ingress is enabled only when `spec.platform.gcp.workloadIdentity.serviceAccountsRef.ingressEmail` is set. HyperShift treats `spec.capabilities` as immutable, so existing clusters (no ingress email) keep `Ingress` in the disabled list and are not changed. An Ingress-enabled cluster also gets `spec.platform.gcp.delegation.acmeChallengeTarget` pointing at `_acme-challenge.ingress.<cluster>-<slug>.<baseDomain>`, which lets the management-cluster cert-manager solve the `*.apps` DNS-01 challenge through the control plane operator's CNAME.

**Ingress default certificate.** The certificate is staged:
1. The HostedCluster is created with Ingress enabled and the ACME delegation target, but no certificate.
2. Once HyperShift reports `GCPACMECNAMEAvailable=True`, a cert-manager `Certificate` (`ingress-default-cert`) is added for `*.apps.in.<cluster>-<slug>.<baseDomain>`.
3. Once that Certificate is `Ready`, `spec.operatorConfiguration.ingressOperator.defaultCertificate.name` references it. HyperShift copies the secret into the control plane namespace and reports `IngressDefaultCertificateSynced`.

Tracks `IngressCredentialsReady`, `IngressCertificateReady`, and `IngressDefaultCertificateReady`. When either HyperShift ingress condition is `False`, the cluster is not reported as available.

**Spanner-backed etcd (socketcd).** With `--spanner-etcd-enabled` (Helm `spannerEtcd.enabled`, off by default), new clusters are created with `Unmanaged` etcd and the contract from the [socketcd design](https://github.com/openshift-online/socketcd/blob/main/docs/design.md): the `gcp.managed.openshift.io/spanner-enabled` annotation, an `https://spanner-etcd:2379` endpoint, and the client Secret `<name>-spanner-etcd-client`. socketcd then provisions the Spanner backend, TLS and adapter.
- HyperShift does not allow the etcd management type to change, so the choice is recorded once in the private annotation `private.orlop.gcp.managed.openshift.io/etcd-backend` (`spanner` or `managed`) and followed from then on. A recorded choice never changes when the flag does.
- With the flag on, a cluster with no record is recorded as `Managed` if its HostedCluster already exists or resources were already dispatched for it, and as `Spanner` otherwise.
- With the flag off no backend is selected or recorded, and a cluster without a record uses `Managed` etcd. A cluster reconciled while the flag was off that has not applied anything yet is still unrecorded, so it is selected as `Spanner` if the flag is turned on later.
- A record is corrected only if it contradicts the live HostedCluster's `spec.etcd.managementType`; `Unmanaged` counts as Spanner only if the HostedCluster carries the opt-in annotation. This is the one backend write that can happen with the flag off, for example for a socketcd-backed HostedCluster that lost its record.
- The controller registers the cluster's `SpannerEtcd` as a read-only target (`Observe`) and tracks it in the private `EtcdBackendReady` condition, with socketcd's reason and message. A reported failure keeps `HostedClusterAvailable` `False` with the fixed reason `EtcdBackendNotReady`; socketcd's text stays on the private condition. socketcd reports every stage that is not ready, provisioning included, as failing, so a temporary socketcd error on a running cluster (a failed apply, an adapter Deployment rollout) briefly sets `HostedClusterAvailable` to `False` while the API is still serving, and control-plane upgrades cannot start until it clears. `Unknown` only means the `SpannerEtcd` has not been read yet, and does not block availability.
- Management clusters need socketcd installed, and kube-applier needs to be able to read `spanneretcds`. Until then `EtcdBackendReady` stays `Unknown`.
- Turn the flag on in a later rollout than the one that deploys this version. The controller runs without leader election and rolls out with `maxSurge: 1`, so an older pod, which ignores the record, can apply a `Managed` HostedCluster for a cluster a newer pod just recorded as `spanner`. The correction repairs the record afterwards, but that cluster stays `Managed`.

### nodepool-controller

Reconciles `NodePool` resources. Builds and applies NodePool manifests to the management cluster where the parent cluster is placed.

**Readiness gates:**
1. Cluster placement ready (reads parent cluster's `Status.PlacementResult`)
2. NodePool version resolution ready (`Status.VersionResolution` set)
3. Version match (resolved version matches `Spec.Release.Version`)

Tracks `NodePoolResourcesApplied`, `NodePoolAvailable`, and `NodePoolHealthy` conditions.

## Transport Layer

The transport layer abstracts how manifests are delivered to management clusters. Controllers never apply directly to MCs.

```mermaid
sequenceDiagram
    participant C as Gecko controller
    participant S as Firestore specs
    participant KA as kube-applier-gcp
    participant MC as Management Cluster
    participant T as Firestore status

    C->>S: Write Apply/Read/DeleteDesire docs
    KA->>S: Open persistent snapshot listeners
    S-->>KA: Desire change
    KA->>MC: Apply/read/delete resource
    MC-->>KA: Resource state
    KA->>T: Write status documents
    C->>T: Read status during reconciliation
    T-->>C: Conditions + resource status
```

The `transport.Client` interface supports:
- `Apply` — writes one ApplyDesire and one ReadDesire per resource to the `specs` database
- `GetStatus` — reads status conditions and observed resource content from the `status` database
- `Delete` / `GetDeleteStatus` / `CleanupDeleteDesires` — writes and observes the asynchronous deletion flow

Implementations:
- **Firestore** (`client/transport/firestore/`) — production implementation using paired Firestore databases per MC
- **Mock** (`client/transport/mock/`) — in-memory implementation for unit tests

## Key Design Patterns

### Desire Documents
Controllers express intent (Apply/Read/Delete desires) in the `specs` database rather than applying directly. A separate `kube-applier-gcp` service on each MC watches that database with Firestore snapshot listeners, processes desires asynchronously, and writes feedback to the `status` database. This decouples the control plane from management clusters.

### Finalizer-Based Async Deletion
1. `Delete()` enqueues DeleteDesire documents
2. Controller requeues while deletion is pending; `GetDeleteStatus()` reads
   DeleteDesire and ApplyDesire documents from `specs` and, when DeleteDesires
   exist, matching status documents from `status`.
3. `CleanupDeleteDesires()` removes the DeleteDesire spec documents; the
   kube-applier-gcp status-cleanup path removes the corresponding status
   documents so retained status records are reaped.
4. Finalizer is removed, allowing Kubernetes garbage collection to complete

### Requeue Strategy
- **15 seconds** — while waiting for dependencies or async operations (pending state)
- **5 minutes** — after successful reconciliation (stable state)

## Directory Structure

```text
controllers/
  cmd/                    # Subcommand entry points (one per controller)
  client/transport/       # Transport interface + Firestore/mock implementations
  hc/                     # HostedCluster controller + manifest building
  nodepool/               # NodePool controller + manifest building
  nodepoolvrresolution/   # NodePool version-resolution controller
  placement/              # Placement controller + dynamic MC selector
  slug/                   # DNS slug allocation controller
  versionresolution/      # Cluster catalog resolver + Cincinnati client used by version-sync
  util/                   # Shared packages (constants, errors, logger, setup)
  main.go                 # Root cobra command
```

## Running

```bash
# Build
make build

# Run a specific controller
./bin/gecko-controllers placement \
  --secretmanager-project my-gcp-project \
  --hc-dns-domains example.com,backup.example.com

./bin/gecko-controllers hc --log-level debug

./bin/gecko-controllers slug

# Common flags (all controllers)
--log-level {debug,info,warn,error}   # default: info
--log-format {json,text}              # default: json
--workers N                           # concurrent reconciliations, default: 10
--orlop-url URL                       # optional, uses in-cluster config if empty
```
