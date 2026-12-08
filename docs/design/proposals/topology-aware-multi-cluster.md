# Topology-aware selection of a Ceph cluster (multi-cluster StorageClass)

**Original authors:** Marcin Janowski ([@WMP](https://github.com/WMP)),
Devin Ridge ([@dridge93](https://github.com/dridge93)).

**Status:** proposal for upstream review. Supersedes the closed design PR
[#5986](https://github.com/ceph/ceph-csi/pull/5986) and implementation PR
[#6116](https://github.com/ceph/ceph-csi/pull/6116) for issue
[#5177](https://github.com/ceph/ceph-csi/issues/5177).

<!-- markdownlint-disable MD013 -->
<!-- markdownlint-enable MD013 -->

- [Introduction](#introduction)
- [Use case](#use-case)
- [Goals and non-goals](#goals-and-non-goals)
- [How it works today](#how-it-works-today)
- [Proposal](#proposal)
- [Configuration model](#configuration-model)
- [Cluster selection](#cluster-selection)
- [Volume binding mode](#volume-binding-mode)
- [Per-operation behaviour](#per-operation-behaviour)
- [Per-cluster secrets](#per-cluster-secrets)
- [Per-cluster secrets — security model](#per-cluster-secrets--security-model)
- [Driver coverage](#driver-coverage)
- [Nodes without topology labels](#nodes-without-topology-labels)
- [Backward compatibility and upgrade](#backward-compatibility-and-upgrade)
- [Lab validation](#lab-validation-5177-test-reports)
- [Test plan](#test-plan)
- [Open questions](#open-questions)
- [Phased PR plan](#phased-pr-plan)
- [Credits and references](#credits-and-references)

## Introduction

Ceph-CSI talks to exactly one Ceph cluster per StorageClass: the `clusterID`
parameter of the StorageClass names one entry of the `ceph-csi-config`
ConfigMap. Topology aware provisioning exists today, but only *inside* that one
cluster, by choosing between pools (`topologyConstrainedPools`).

This document proposes that one StorageClass can front **several independent
Ceph clusters**, each serving one or more topology domains (for example
Kubernetes zones). When a volume is provisioned, Ceph-CSI picks the cluster that
serves the topology of the node where the consuming Pod was scheduled. From
that moment on the volume belongs to that cluster: every later operation
(attach, expand, snapshot, clone, delete) already finds it through the
`clusterID` that is encoded in the volume ID.

## Use case

One Kubernetes cluster spans several failure domains ("zones"). Each zone has
its own, independent Ceph cluster. There is no stretch mode and no mirroring
between them. Users want a single StorageClass, so that the same StatefulSet
manifest works in every zone, and the PVC lands on the Ceph cluster of the zone
its Pod runs in.

Reported users of this layout in the discussion so far: moskalev
([#5986 comment](https://github.com/ceph/ceph-csi/pull/5986#issuecomment-4072385118)),
WMP
([#5986 comment](https://github.com/ceph/ceph-csi/pull/5986#issuecomment-4185056742)),
dimm0
([#5986 comment](https://github.com/ceph/ceph-csi/pull/5986#issuecomment-4095230479)),
dridge93 (running a fork in production, #5177), akaitux (fork, #6116) and
RaminNietzsche (3-zone lab, #5177).

### What this feature gives, and what it does not

This feature gives **blast-radius isolation**, not storage HA:

- A problem in one Ceph cluster (failed upgrade, misconfiguration, data loss)
  affects only the volumes and the zone of that cluster.
- Zones stay operationally independent, and Ceph clusters can be upgraded one
  after another.

It does **not** replicate data between zones. If the Ceph cluster of a zone is
down, the PVCs of that zone stay unusable (Pods stay `Pending` on the PV node
affinity) and they are *not* moved to another cluster. Applications that need
to survive a zone loss must replicate their own data across zones (this is how
the users above run PostgreSQL, Elasticsearch and MinIO), or use RBD mirroring
outside the scope of this document. In a 3-zone lab test, stateless Pods
rescheduled to the surviving zones, PVC-backed Pods of the failed zone stayed
`Pending` until it returned, and provisioning in the other zones kept working
(RaminNietzsche's reports,
[1/4](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201091466) and
[2/4](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201094043),
TC-09A/B; and
[the earlier PoC write-up](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7063813750)).

### Why a single Ceph cluster with device-class pools does not fit

travisn asked
([#5986](https://github.com/ceph/ceph-csi/pull/5986#issuecomment-3968851287),
[#5986](https://github.com/ceph/ceph-csi/pull/5986#issuecomment-4078261099))
whether the existing `topologyConstrainedPools` feature, with one pool per zone
on zone-local OSDs (device classes), already solves this. For *data placement*
it does: data stays in the zone and a single StorageClass works. It does not
meet the requirements of this use case because the **control plane** of that
single Ceph cluster is still shared:

- The monitors form one quorum across all zones. A zone that is cut off from
  the quorum loses access to *all* its volumes, even those whose data is local
  (moskalev,
  [#5986](https://github.com/ceph/ceph-csi/pull/5986#issuecomment-4087119334)).
  Keeping a zone alive on its own needs stretch mode or an equivalent, which
  these users want to avoid.
- Latency and clock drift between distant zones affects the whole cluster
  (the same comment; WMP plans a zone about 2000 km away).
- One misconfiguration, one failed upgrade or one data-loss bug affects every
  zone at once. With one Ceph cluster per zone the blast radius is one zone and
  upgrades can be staged ([#5772](https://github.com/ceph/ceph-csi/issues/5772)
  was cited as an example of a risky upgrade).

If none of this matters for a deployment, `topologyConstrainedPools` on a single
cluster remains the simpler and recommended option. This proposal does not
change it.

## Goals and non-goals

Goals:

1. One StorageClass can provision on several Ceph clusters, chosen from the
   topology of the selected node.
1. Every later operation on the volume stays on the cluster that created it, and
   the PV can only be used from nodes in the topology of that cluster
   (`PV.spec.nodeAffinity`).
1. Per-cluster credentials work end to end (create, delete, expand, snapshot,
   stage), without giving the node plugin the provisioner's admin credentials.
1. One design for RBD and CephFS, with the NFS and NVMe-oF consequences stated
   (Rakshith-R,
   [#5986](https://github.com/ceph/ceph-csi/pull/5986#issuecomment-4205447100)).
1. Existing single-cluster StorageClasses and PVs keep working unchanged.
1. A clear error when no cluster serves the requested topology (acceptance
   criterion 7 of #5177).

Non-goals (for now):

- Moving or replicating a volume between clusters.
- Choosing a cluster by anything other than topology (capacity, load, ...).
- A "default cluster" for nodes whose topology matches nothing.
- Changes to the Kubernetes CSI sidecars (see
  [Per-cluster secrets](#per-cluster-secrets) for a possible follow-up).

## How it works today

This section lists the facts of the current code that the proposal relies on
(commit `c5f1cd0`, `devel` as of 2026-12-02).

- **Node topology.** With `--domainlabels=<labels>` the node plugin reads the
  node labels and advertises them in `NodeGetInfo` as
  `topology.<driver-name>/<label-name>` segments, for example
  `topology.rbd.csi.ceph.com/zone`
  ([`internal/util/topology.go#L41`](https://github.com/ceph/ceph-csi/blob/c5f1cd0a5f4536fe080e112617a4e8341d01f5d2/internal/util/topology.go#L41),
  [`internal/csi-common/nodeserver-default.go#L48`](https://github.com/ceph/ceph-csi/blob/c5f1cd0a5f4536fe080e112617a4e8341d01f5d2/internal/csi-common/nodeserver-default.go#L48)).
  If any requested label is missing on the node, the call fails
  (`topology.go#L100`) and the RBD and CephFS node plugins exit
  (`internal/rbd/driver/driver.go#L168`, `internal/cephfs/driver.go#L167`).
- **Segment keys differ per driver.** The prefix contains the driver name, so
  RBD and CephFS advertise different keys for the same label. The existing
  matching code compares only the part after `/`
  (`extractDomainsFromlabels`, `topology.go#L247`).
- **Single-cluster pool selection.** `FindPoolAndTopology` walks `Preferred`
  in order and then `Requisite`, and takes the first pool that matches any
  entry (`topology.go#L189-L215`). For pools this is harmless, because every
  candidate lives in the same cluster.
- **The cluster is required and fixed by the StorageClass.** RBD
  `CreateVolume` rejects a request without `clusterID`
  (`internal/rbd/controllerserver.go#L84`), CephFS does the same
  (`internal/cephfs/store/volumeoptions.go#L188`), and so do the group snapshot
  validators (`internal/cephfs/groupcontrollerserver.go#L65`).
- **The cluster is encoded in the volume ID.** The volume ID contains the
  `clusterID` (see [clusterid-mapping.md](./clusterid-mapping.md)). Later
  operations decode it and read the monitors from the ConfigMap, for example
  `GenVolFromVolID` (`internal/rbd/rbd_util.go#L1499`). This is the mechanism
  that keeps a PVC "bound" to its cluster; this proposal does not need to change
  it.
- **The PV topology comes from the driver.** `CreateVolumeResponse` carries
  `AccessibleTopology` when the driver set `rbdVol.Topology`
  (`internal/rbd/controllerserver.go#L361`; CephFS
  `internal/cephfs/controllerserver.go#L287`), and the external-provisioner
  turns it into `PV.spec.nodeAffinity`.
- **Restore from snapshot is already pinned for pools.**
  `updateTopologyConstraints` matches the snapshot's pool against the
  requested topology (`internal/rbd/rbd_journal.go#L453-L472`).
- **CephFS has no topology provisioning today.** `topologyConstrainedPools`
  is rejected for CephFS (`internal/cephfs/store/volumeoptions.go#L349`),
  the journal code has a TODO (`internal/cephfs/store/fsjournal.go#L201-L205`),
  and the CephFS identity server does not advertise
  `VOLUME_ACCESSIBILITY_CONSTRAINTS` (RBD does, `internal/rbd/identityserver.go#L58`).
- **Secrets come from the sidecars.** The `csi.storage.k8s.io/*-secret-*`
  StorageClass parameters are resolved by the external sidecars and arrive in
  `req.Secrets`. They are static per StorageClass, and the RPCs for delete,
  expand and snapshot carry only the volume ID, not a volume context.
  There is already a precedent for the driver reading secrets by itself from a
  reference in the ConfigMap, selected by the `clusterID` of the volume:
  `controllerPublishSecretRef` and `nodePublishSecretRef` in
  `api/deploy/kubernetes/csi-config-map.go#L23-L70`,
  `util.GetControllerPublishSecrets` (`internal/util/util.go#L402`), and
  `rbd/nodeserver.go#L1064-L1069`, which use `k8s.GetSecret`
  (`internal/util/k8s/secrets.go#L157`). See also
  [non-graceful-node-shutdown.md](./non-graceful-node-shutdown.md).
- **What Ceph-CSI copies into the PV.** `util.GetVolumeContext` copies *all*
  StorageClass parameters except `topologyConstrainedPools` into the volume
  context (`internal/util/util.go#L283-L295`).
- **How the external-provisioner builds the topology request.** With delayed
  binding (`WaitForFirstConsumer`) and no `--strict-topology`, `Requisite`
  lists the topologies of all nodes (or of `allowedTopologies`) and `Preferred`
  is the same list rotated so that the **selected node's topology is first**;
  with `--strict-topology`, both contain only the selected node's topology. With
  `Immediate` binding, `--immediate-topology=false` sends no requirements;
  otherwise `Preferred` is rotated by a hash of the PVC name
  ([`pkg/controller/topology.go`](https://github.com/kubernetes-csi/external-provisioner/blob/master/pkg/controller/topology.go#L283-L316),
  [README, "Topology support"](https://github.com/kubernetes-csi/external-provisioner#topology-support)).
  Confirmed against external-provisioner **v6.3.0** (pinned in
  `deploy/rbd/kubernetes/csi-rbdplugin-provisioner.yaml` and CephFS/NFS/NVMe-oF
  provisioner manifests).

## Proposal

### Configuration model

Two models have been discussed. Both end in the same behaviour: pick one cluster
by topology, then continue with a plain `clusterID`.

#### Option A: a `clusterIDs` StorageClass parameter (WMP, #5986 / branch `feature/topology-aware-volume-accessibility`)

The StorageClass lists the candidate clusters, each with its topology labels,
pool, file system and secrets, as a YAML list stored in one string parameter
(the first implementation used a comma separated list, the current one a
block-scalar YAML list). The monitors stay in the ConfigMap
(`internal/util/csiconfig.go#L302-L440` and `examples/rbd/topology-storageclass.yaml`
on that branch).

```yaml
parameters:
  clusterIDs: |
    - clusterID: cluster-a
      pool: replicapool
      csi.storage.k8s.io/provisioner-secret-name: secret-a
      topologyDomainLabels:
        - topology.rbd.csi.ceph.com/zone: zone-a
    - clusterID: cluster-b
      ...
```

Pros: self-contained in one object; no change to the ConfigMap schema; already
implemented and tested for RBD and CephFS.

Cons:

- A StorageClass is immutable, so adding or retiring a Ceph cluster needs a new
  StorageClass, and PVCs of the old one cannot be moved to it.
- Cluster topology and credentials are duplicated in every StorageClass, while
  the cluster definition (monitors) lives in the ConfigMap. Two places describe
  one cluster.
- The topology key in the StorageClass is driver specific
  (`topology.rbd.csi.ceph.com/zone`), so the same list cannot be reused for
  CephFS.
- `StorageClass.parameters` is `map[string]string`, so structured data has to be
  embedded as YAML inside a string, which the volume context then has to
  filter out again.
- It changes the meaning of the StorageClass in a way that
  Rakshith-R asked to avoid (do not overload `clusterID`-style parameters with
  lists).

#### Option B: dedicated topology ConfigMap and `topologyGroup` (revision)

An earlier draft of this proposal put `topologyGroup` and `topologyDomainLabels`
on each entry of the existing `ceph-csi-config` ConfigMap. Per review feedback
([PR #6788](https://github.com/ceph/ceph-csi/pull/6788), @Madhu-1), **topology
metadata should live in a separate ConfigMap** so a bad or incomplete topology
object cannot break single-cluster provisioning that only reads
`ceph-csi-config`.

Rakshith-R's intent still applies: a StorageClass parameter names the topology
group; the driver matches domain labels and binds the volume to one `clusterID`
([#5986 comment](https://github.com/ceph/ceph-csi/pull/5986#issuecomment-4205447100)).
The maintainer suggested naming that parameter **`topologyGroup`**, not
`topologyID`; this document uses `topologyGroup`.

**Object split (three layers):**

1. **`ceph-csi-config`** (unchanged role): per-cluster monitors, subvolume
   groups, `readAffinity`, publish-secret references, RBD/NFS/NVMe-oF blocks —
   everything that is already there today (`api/deploy/kubernetes/csi-config-map.go`).
1. **`ceph-csi-topology-config`** (**[UNCERTAIN]**: final name; must not collide
   with operator/Rook conventions): lists **topology groups** and their members.
   Each member references a `clusterID` that must already exist in
   `ceph-csi-config`. It does **not** duplicate monitors or reinvents
   StorageClass parameters (see table below).
1. **StorageClass / snapshot classes**: driver parameters users set per class
   (`pool`, encryption, NFS/NVMe-oF knobs) plus `topologyGroup` instead of
   `clusterID` for multi-cluster classes.

**Topology ConfigMap schema** (`topology.json` in the ConfigMap data key,
**[UNCERTAIN]** whether the key name matches `config.json` style):

```json
{
  "topologyGroups": [
    {
      "name": "zones",
      "members": [
        {
          "clusterID": "cluster-a",
          "topologyDomainLabels": [ {"zone": "zone-a"} ],
          "provisionerSecretRef": {"name": "secret-a", "namespace": "ceph-csi"},
          "nodeStageSecretRef":   {"name": "node-a",   "namespace": "ceph-csi"}
        },
        {
          "clusterID": "cluster-b",
          "topologyDomainLabels": [ {"zone": "zone-b"}, {"zone": "zone-c"} ]
        }
      ]
    }
  ]
}
```

**StorageClass** (no `clusterID`; one new parameter):

```yaml
parameters:
  topologyGroup: zones
  pool: replicapool
  # dataPool, fsName, encryption, NFS/NVMe-oF parameters stay here — see table
```

Semantics:

- `topologyGroup` selects one object in `topologyGroups[]` by `name`.
- Each **member** references `clusterID` for monitors and cluster options in
  `ceph-csi-config` (`internal/util/csiconfig.go`). If the ID is missing there,
  provisioning fails with a clear error (misconfiguration).
- `topologyDomainLabels` is a list of alternatives (OR). Inside one item, all
  keys must match (AND).
- Keys are label names *without* the driver prefix (`zone`), like
  `extractDomainsFromlabels` (`internal/util/topology.go`).
- The driver writes the chosen `clusterID` into the volume context and volume ID.

**Failure isolation:** if `ceph-csi-topology-config` is missing, invalid JSON,
or inconsistent, only StorageClasses that set `topologyGroup` fail. Classes with
a plain `clusterID` and legacy `ceph-csi-config` entries keep working.

**Deployment / Helm / csi-operator** (**[UNCERTAIN]** — needs operator review):

- Mount the topology ConfigMap alongside `ceph-csi-config` on controller and
  node plugins (second volume + read-only mount path).
- New flag or env var, for example `--topology-config=/etc/ceph-csi-topology/topology.json`
  (**[UNCERTAIN]**: exact flag name).
- Rook and **ceph-csi-operator** would generate both objects: cluster monitors
  in `ceph-csi-config`, zone→cluster mapping in `ceph-csi-topology-config`.
  Whether the operator owns one merged CRD or two ConfigMaps is an open question
  (see [Open questions](#open-questions)).

Pros:

- Blast radius of topology misconfiguration is limited to topology classes.
- `ceph-csi-config` stays the single place for Ceph cluster endpoints.
- Readable StorageClasses without YAML-in-a-string (Option A problem).
- Same topology group entry can target RBD, CephFS, and later NFS / NVMe-oF.

Cons:

- Two ConfigMaps to deploy and keep consistent (`clusterID` in both).
- Operator/Rook work is larger than adding optional fields to one map.

#### StorageClass vs topology ConfigMap vs `ceph-csi-config`

Administrators should not copy StorageClass parameters into the topology
ConfigMap. The table is the intended split for version 1.

| Concern | StorageClass parameters | `ceph-csi-topology-config` | `ceph-csi-config` |
| --- | --- | --- | --- |
| Multi-cluster grouping | `topologyGroup` (replaces `clusterID`) | Group `name` + member list | — |
| Ceph monitors / cluster identity | — | Member `clusterID` (reference only) | `clusterID`, `monitors`, … |
| Topology domain mapping | — | `topologyDomainLabels` per member | — |
| RBD pool / data pool | `pool`, `dataPool` (primary) | Optional per-member override **only** when clusters use different pool names | Optional per-cluster `rbd` defaults **[UNCERTAIN]** |
| CephFS | `fsName`, `volumeNamePrefix`, … | Optional `fsName` override per member if pools differ | `cephfs` block per cluster |
| Encryption / KMS | `encryptionKMS`, secrets in SC | — | — |
| NFS export options | NFS driver SC parameters | — | NFS block per cluster |
| NVMe-oF gateway | NVMe-oF SC parameters | — | NVMe-oF block per cluster |
| Per-cluster CSI secrets | No `*-secret-*` on topology SCs | `provisionerSecretRef`, `nodeStageSecretRef` | Existing publish refs |
| In-pool topology | `topologyConstrainedPools` | — | — |

If every cluster uses the same pool name, the StorageClass `pool` value applies
unchanged. If one zone's cluster uses a different pool, a single optional field
on that **member** overrides the class default for provisioning in that cluster
only — not a second copy of the whole StorageClass.

#### Recommendation: Option B (dedicated topology ConfigMap)

Option B follows #5986 guidance (do not overload `clusterID`, bind each volume
to one cluster, use domain labels) while keeping `ceph-csi-config` stable.
Fork prototypes used optional fields on `ceph-csi-config`; implementation PRs
should migrate to the split above.

The tested code of Option A is still valuable: cluster selection,
`AccessibleTopology`, CephFS capability, secrets, and unit tests should carry
over, with the cluster list read from `ceph-csi-topology-config` instead of the
StorageClass or `ceph-csi-config`. Whether to keep Option A syntax is an open
question; recommendation remains **one** multi-cluster syntax (`topologyGroup`).

### Cluster selection

Today's behaviour of walking all `Preferred` entries and then `Requisite`
entries is wrong for clusters. With delayed binding the external-provisioner
lists *all* zones in `Preferred`, with the selected node's zone first. If the
selected node's zone has no cluster, the loop continues to the next entry and
picks a cluster of a *different* zone; the PV then gets a node affinity for that
zone and the Pod can never run. Observed in the 3-zone lab as test case TC-11
([report 2/4, item e](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201094043);
the loop on that branch is `internal/util/csiconfig.go#L418`). The same fallthrough
exists in the first implementation in #6116 (RaminNietzsche, by reading the
code).

Proposed rules:

1. Candidates are the **members** of the topology group named by the
   StorageClass `topologyGroup` parameter (from `ceph-csi-topology-config`).
1. Use only the **first** entry of `accessibility_requirements.preferred`. The
   CSI spec orders `Preferred` by preference, and the external-provisioner puts
   the selected node first for delayed binding.
1. Match its segments against each candidate: compare label names without the
   driver prefix; within a `topologyDomainLabels` item all keys must match, and a
   candidate matches if any item matches.
1. Exactly one candidate must match. Zero matches: fail with
   `InvalidArgument` and a message that names the topology and the
   `topologyGroup`, for example
   `no Ceph cluster with topologyGroup "zones" serves topology {zone=zone-c}`.
   More than one match: also fail (a ConfigMap error), naming the clusters,
   instead of picking one silently. Use `InvalidArgument` so the
   external-provisioner surfaces a clear FailedScheduling-style event.
1. If `Preferred` is empty, use `Requisite` only when it has exactly one entry;
   otherwise fail with the same kind of error. With v6.3.0 delayed binding this
   should not occur; kept as a defensive check.
1. No fallback to other `Preferred` or `Requisite` entries.

`CreateVolumeResponse.AccessibleTopology` contains *all* topology items of the
selected cluster (a cluster may serve several zones), using the prefixed
segment keys of the calling driver, so `PV.spec.nodeAffinity` allows nodes of
any zone served by that cluster (the first implementation does this:
`internal/rbd/controllerserver.go#L297`, `internal/cephfs/controllerserver.go#L291`
on the WMP branch).

The selected `clusterID` is added to the volume context, so code that reads
`clusterID` from it (for example `rbd/nodeserver.go#L1064`) needs no change.

### Volume binding mode

- **`WaitForFirstConsumer` is required** for topology classes. Only then does the
  request carry the zone of the node that the scheduler has chosen.
- **Immediate binding** gets no meaningful topology from Kubernetes
  (`--immediate-topology=false`, which the RBD provisioner already sets:
  `deploy/rbd/kubernetes/csi-rbdplugin-provisioner.yaml#L118`) or an arbitrary
  one (hash of the PVC name). The driver must not guess: if the request has no
  `accessibility_requirements`, fail with a clear error
  (`topologyGroup requires volumeBindingMode WaitForFirstConsumer`).
- The CephFS provisioner must also run with `--immediate-topology=false`.
  Today the CephFS chart and manifests do not set it, and an Immediate
  CephFS PVC then bound to an arbitrary cluster in the lab (report 2/4, item f).
- **`--strict-topology` and `allowedTopologies` (verified for cluster
  selection):** For `WaitForFirstConsumer`, external-provisioner **v6.3.0**
  builds `accessibility_requirements` in
  [`GenerateAccessibilityRequirements`](https://github.com/kubernetes-csi/external-provisioner/blob/v6.3.0/pkg/controller/topology.go#L168-L308)
  (pinned in `deploy/rbd/kubernetes/csi-rbdplugin-provisioner.yaml`). With a
  selected node, non-strict mode sets `Requisite` from `allowedTopologies` (if
  set) or from aggregated node topologies, then **rotates `Preferred` so the
  selected node's topology is first** (`topology.go#L291-L294`). With
  `--strict-topology`, `Preferred` equals `Requisite` and both list only the
  selected node's topology (`topology.go#L287-L289`); if
  `allowedTopologies` is set, the provisioner errors when the selected node is
  not in that set (`topology.go#L215-L228`) before CSI is called.
  **Cluster selection** therefore still uses only the **first** `Preferred`
  segment, matching delayed binding without strict mode.
  **Caveat:** this is different from in-cluster **pool** selection for
  `topologyConstrainedPools`, which still walks all `Preferred` then
  `Requisite` entries (`internal/util/topology.go#L196-L210`). Combining
  `topologyGroup` with `topologyConstrainedPools` remains rejected in version 1.
  Not covered by multi-cluster CI yet.
- `Immediate` with `--immediate-topology=true` would technically give a hash
  based spread of PVCs over zones, but the Pod may then be unschedulable. Not
  supported in the first version; it can be revisited.

### Per-operation behaviour

The rule for every operation after `CreateVolume`: **the cluster is the one in
the volume ID or snapshot ID; the topology of the request is never used to pick a
different cluster.**

| Operation | Behaviour | Notes |
| --- | --- | --- |
| `CreateVolume` (new) | Select cluster as above; reserve the OMAP entry and create the image or subvolume in that cluster; return `AccessibleTopology` and the volume context with `clusterID`. | `validateVolumeReq` must accept a missing `clusterID` when `topologyGroup` is present. |
| `CreateVolume` from snapshot or volume (restore/clone) | Cluster of the source (decoded from its ID) must equal the selected cluster, otherwise fail with a clear message ("source is in cluster X, which serves topology Y; requested topology is Z"). Never create in another cluster. | Today the lab saw endless retries with `rados: ret=-13` (report 2/4, item d). The RBD pool-based precedent is `rbd_journal.go#L453-L472`. Users restoring with `WaitForFirstConsumer` need the Pod pinned to the source zone, for example with `nodeSelector` or `allowedTopologies`. Document this. |
| `DeleteVolume` | Uses the volume ID; no topology involved. | Needs the cluster secret, see [Per-cluster secrets](#per-cluster-secrets). |
| `ControllerExpandVolume` | Uses the volume ID. | The RPC has no volume context, so the secret must come from the config (below). |
| `NodeStageVolume` / `NodePublishVolume` | Uses the volume ID and the volume context (`clusterID`). | The node plugin needs the node-stage credentials of that cluster. |
| `CreateSnapshot` | Uses the source volume ID. The snapshot is in the cluster of the volume. The `clusterID` parameter in `VolumeSnapshotClass` must be optional, and if present and different from the volume's cluster, it is an error. | Today `clusterID` of the class is compared with the source (`internal/cephfs/controllerserver.go#L854-L859`), which cannot work with one class for several clusters. |
| `DeleteSnapshot` | Uses the snapshot ID. | Per-cluster secret as above. |
| `CreateVolumeGroupSnapshot` | **Single cluster only.** Decode each `source_volume_id` to a `clusterID`. If any differ, fail with `InvalidArgument` and a message such as `volume group snapshot sources span clusters X and Y; multi-cluster group snapshots are not supported`. If all match, use that cluster (and its per-member secrets). `VolumeGroupSnapshotClass` gains optional `topologyGroup` and must not set `clusterID` for topology classes; if both `topologyGroup` and `clusterID` are set, reject. | Today CephFS requires `clusterID` and `fsName` in class parameters (`internal/cephfs/groupcontrollerserver.go#L63-L71`). RBD group snapshots resolve pools and journals per volume inside one cluster (`internal/rbd/group/`). **Group snapshots across clusters cannot work** with one class — there is no single Ceph backend. |
| Volume group replication (csi-addons) | **Out of scope for version 1.** Each protected group is tied to one source cluster; failover destination is configured per `clusterID` in `ceph-csi-config` (`internal/util/csiconfig.go`, replication helpers). A topology class does not imply cross-cluster replication. | **[UNCERTAIN]**: interaction with future multi-cluster VolumeGroupReplicationClass parameters. |
| Volume replication / mirroring (csi-addons) | Out of scope. Unchanged: they already use the volume ID. | **[UNCERTAIN]** whether a multi-cluster class interacts with `clusterid-mapping`. |

### Per-cluster secrets

The sidecars resolve secrets from static StorageClass, VolumeSnapshotClass and PV
parameters, so a single StorageClass cannot name "the secret of whichever cluster
gets selected". In the lab this showed up as per-cluster node-stage and
expand secrets being ignored and silently replaced by the provisioner's secret,
which makes the node plugin read (and use) the provisioner's credentials
([report 2/4, item c](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201094043)).
Rakshith-R rightly called this crucial
([#5986](https://github.com/ceph/ceph-csi/pull/5986#issuecomment-4396533835))
and suggested it may be a Kubernetes CSI feature request instead.

Proposal for the first version, which needs no change in Kubernetes:

1. **Topology StorageClasses and snapshot classes do not set `*-secret-*`
   parameters.** The sidecars then send no secrets.
1. **ConfigMap references per cluster.** Each cluster entry has optional
   secret references (name and namespace only, never the content):
   `provisionerSecretRef` (create, delete, expand, snapshot) and
   `nodeStageSecretRef` (stage). This extends the precedent of
   `controllerPublishSecretRef` and `nodePublishSecretRef`
   (`api/deploy/kubernetes/csi-config-map.go#L23-L70`).
1. **Resolution order** in the driver, for any operation on a volume or
   snapshot with cluster `X`:

    1. secrets in the request, if present (this keeps today's single-cluster
       classes unchanged);
    1. the reference of cluster `X` in the ConfigMap, read with `k8s.GetSecret`;
    1. an optional hint in the volume context (below), for stage only.
1. **Volume context hint (dridge93's idea).** dridge93's branch stores the secret
   name of the selected cluster in the volume context at `CreateVolume`
   (`clusterSecretName`) and uses it at `NodeStageVolume`
   ([#6116, controllerserver.go#L292-L293 at `a217700`](https://github.com/dridge93/ceph-csi/tree/multi-cluster-support),
   and akaitux's analysis of the stage gap in
   [#6116](https://github.com/ceph/ceph-csi/pull/6116#issuecomment-4338818147)).
   It is a simple way to make stage work. It is useful as a **hint** for
   `NodeStageVolume`, because the volume context reaches the node plugin. It is
   not enough on its own, because `DeleteVolume`,
   `ControllerExpandVolume` and snapshot RPCs carry no volume context, so those
   still need item 2. The downside of the hint is that it hardcodes a Secret
   name in an immutable PV attribute, which makes renaming a Secret hard. So the
   ConfigMap reference wins over the hint when both exist, and the hint is
   only used when the ConfigMap has no `nodeStageSecretRef`. Whether to ship the
   hint at all is an open question.
1. **Least privilege.** The node plugin must not need the provisioner's
   (admin-like) credentials. The `nodeStageSecretRef` secret should hold a
   Ceph user with only the capabilities needed to map and mount. In the lab,
   falling back to the provisioner secret gave `EPERM` on CephFS writes with
   typical Rook provisioner caps (report 2/4, item c.3).
1. **RBAC.** To read those secrets, the node plugin ClusterRole needs `get`,
   `list` and `watch` on `secrets` (the deploy manifest has it,
   `deploy/cephfs/kubernetes/csi-nodeplugin-rbac.yaml`; the CephFS chart only
   grants it when `encryptionKMSConfig` is set and `rbac.leastPrivileges` is
   not, `charts/ceph-csi-cephfs/templates/nodeplugin-clusterrole.yaml#L21`,
   report 2/4, item a). The chart should grant it when topology classes are
   used, and should be restricted to the namespace(s) that hold the secrets (a
   `Role` where
   possible) **[UNCERTAIN]**: exact chart structure.
   Note that `k8s.GetSecret` on `devel` does a direct `Get`
   (`internal/util/k8s/secrets.go#L157`; the cache is disabled with a FIXME),
   while the WMP branch is based on an older merge base where it starts an
   informer, which is why `list` and `watch` mattered in the lab.
1. **Errors.** If the secret cannot be read, return the real error (not found,
   forbidden), not "provided secret is empty" (report 2/4, item g).

### Per-cluster secrets — security model

Per-cluster secrets are required so the node plugin never uses the provisioner's
admin credentials ([lab report 2/4, item c](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201094043)).
The functional resolution order is in the list above; this section states
security constraints for review.

1. **Namespace scoping.** `provisionerSecretRef` and `nodeStageSecretRef` must
   name an explicit `namespace`. The driver reads only that namespace via
   `k8s.GetSecret` (`internal/util/k8s/secrets.go#L157`). Secrets should live
   in the ceph-csi or Rook namespace, not kube-system.
1. **Least-privilege RBAC.** Prefer **Role** + RoleBinding in the secret
   namespace over a cluster-wide Secret `list` when possible. Where the chart
   must use a ClusterRole, restrict `resourceNames` to the secret names listed
   in the topology ConfigMap for that release **[UNCERTAIN]**: whether all
   secret names are known at Helm render time).
1. **No cross-cluster reuse.** A secret referenced for `cluster-a` must not
   contain credentials for another cluster. One Kubernetes Secret per Ceph
   cluster per role (provisioner vs node-stage) is the recommended layout.
1. **Missing or forbidden secrets.** Return the API error (`NotFound`,
   `Forbidden`) to the CSI caller; never fall back to another cluster's secret
   or to empty credentials (lab defect **g**).
1. **Rotation.** Changing Secret data does not require a driver restart; the
   driver reads at operation time. Rotating provisioner secrets may leave
   in-flight operations retrying until they succeed with new data.
1. **Logging and leaks.** Controllers already strip secrets from RPC logs
   (`protosanitizer`). Do not log secret names from the topology ConfigMap at
   default verbosity unless needed for support; volume context secret hints
   (if enabled) appear in PV objects — treat PV RBAC as sensitive.

**Possible Kubernetes follow-up** (not a blocker): ask kubernetes-csi to allow
the driver to *return* per-volume secret references, for example in
`CreateVolumeResponse`, that the sidecars would then use for delete, expand,
snapshot and stage. That would remove the need for the driver to read Secrets
itself. A GitHub issue in
[kubernetes-csi/external-provisioner](https://github.com/kubernetes-csi/external-provisioner)
and a short discussion on the kubernetes-csi Slack channel will be opened;
links will be added here once filed. **[UNCERTAIN]**: no existing KEP was
searched.

### Driver coverage

| Driver | In version 1? | What is needed |
| --- | --- | --- |
| RBD | Yes | Cluster selection, relax the `clusterID` requirement, return `AccessibleTopology` (already implemented for pools), secrets as above. |
| CephFS | Yes | The same, plus things RBD already has: advertise `VOLUME_ACCESSIBILITY_CONSTRAINTS` only when the driver has domain labels (so existing deployments without `--domainlabels` keep working; implemented on the WMP branch as `HasTopology`, `internal/cephfs/identityserver.go#L61`), a topology-aware CephFS controller, `--immediate-topology=false`, and per-cluster `fsName` and subvolume group. |
| NFS | **No** (explicitly rejected with a clear error if `topologyGroup` is set) | `internal/nfs/controller/controllerserver.go#L188` forwards `AccessibilityRequirements` to the CephFS controller, so selection would partly work, but the NFS cluster and export configuration are per Ceph cluster and need their own per-cluster settings. **[UNCERTAIN]**: needs an NFS maintainer's view. |
| NVMe-oF | **No** (same) | `internal/nvmeof/controller/controllerserver.go#L178` forwards the topology to the RBD controller, but a gateway group is per cluster and the node plugin connects to a gateway. **[UNCERTAIN]**. |
| NVMe-oF, NFS later | Follow-up | Reuse the same ConfigMap fields. |

This addresses Rakshith-R's wish for one design that is not RBD-only: the
mechanism (ConfigMap, selection, secrets, volume ID pinning) is
driver-agnostic, and version 1 implements it for the two drivers that the
others wrap.

### Nodes without topology labels

- The **controller** (provisioner) plugin never needs topology labels of its
  own node. It must not call `GetTopologyFromDomainLabels` for itself and must
  not exit when its node has no zone label. In the lab, the CephFS provisioner
  crash-looped on a node without the label because the first implementation added
  this call (report 2/4, item b). The CephFS controller advertises the
  capability, based on its flags, not on the label of its node.
- The **node plugin** keeps the current behaviour: if `--domainlabels` is set
  and a label is missing, it fails (`topology.go#L100`). Nodes that must run
  workloads with topology volumes need the labels. DaemonSets that are meant to
  run on unlabelled nodes (for example control planes) should not pass the flag,
  or use node selectors. **[UNCERTAIN]**: whether to soften this to a warning
  plus "no topology" for such nodes. That would change today's behaviour for
  single-cluster users and is probably out of scope.
- A Pod scheduled to a node in a zone that no cluster serves: provisioning
  fails with the error from the selection rules, not a wrong binding.

### Backward compatibility and upgrade

- StorageClasses with `clusterID` (and no `topologyGroup`) behave exactly as today.
  If both are set, `clusterID` wins and a warning is logged, or the request
  is rejected (stricter; avoids silent ambiguity).
- `topologyConstrainedPools` keeps working. Combining it with `topologyGroup`
  (cluster *and* pool by topology) is not supported in version 1; reject the
  combination with a clear error.
- Existing PVs, snapshots and volume IDs are unchanged. The volume ID format
  does not change.
- Legacy `ceph-csi-config` entries are unchanged. Topology groups are optional
  in `ceph-csi-topology-config`.
- New `AccessibleTopology` and the CephFS capability only appear when the
  driver is started with `--domainlabels`.
- Upgrade from `v3.16.2` and downgrade: the lab upgraded PVs and snapshots with
  `helm upgrade` successfully (report 2/4, TC-14), on the first implementation.
  A downgrade after creating multi-cluster volumes is **[UNCERTAIN]**: old
  versions can still decode the volume ID and read `clusterID` from the volume
  context, but this was not tested.

## Lab validation (#5177 test reports)

The scenarios below come from [@RaminNietzsche](https://github.com/RaminNietzsche)'s
multi-zone lab work on
[#5177](https://github.com/ceph/ceph-csi/issues/5177): an early PoC on the
akaitux multi-AZ fork
([comment](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7063813750)),
then four test-report comments against WMP's branch
`feature/topology-aware-volume-accessibility` @ `71c21e11`
([1/4 overview](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201091466),
[2/4 findings](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201094043),
[3/4 upstream e2e](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201096367),
[4/4 build-fix](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201098974)).
Those reports exercised the v1 `clusterIDs` StorageClass format; this proposal
maps the same behaviours and defects to Option B (`topologyGroup` in the
StorageClass, cluster list in the CSI config).

### Lab topology (Phase 2)

One Kubernetes cluster, three logical zones, three independent Rook/Ceph
clusters (no stretch, no mirroring). Workers carry
`topology.kubernetes.io/zone`; the control-plane node has no zone label (this
exposed defect **b**). StorageClasses use
`volumeBindingMode: WaitForFirstConsumer`, node plugins run with
`--domainlabels=topology.kubernetes.io/zone`, and external-provisioner v6.3.0
(for the WMP branch tests, an older v5.x was also used in the earlier PoC).

```mermaid
flowchart TB
  subgraph kindCluster["Kubernetes cluster — 3 zones"]
    CP["1 control-plane<br/>no zone label"]
    WA["worker<br/>topology.kubernetes.io/zone=zone-a"]
    WB["worker<br/>topology.kubernetes.io/zone=zone-b"]
    WC["worker<br/>topology.kubernetes.io/zone=zone-c"]
  end
  CA["Ceph cluster-a<br/>serves zone-a"]
  CB["Ceph cluster-b<br/>serves zone-b"]
  CC["Ceph cluster-c<br/>serves zone-c"]
  WA --> CA
  WB --> CB
  WC --> CC
```

### WaitForFirstConsumer provisioning flow

With delayed binding, the scheduler picks a node first; the external-provisioner
places that node's topology **first** in `accessibility_requirements.preferred`,
but still lists other zones later in `Preferred` (and in `Requisite`). The driver
must therefore use **only the first** `Preferred` entry for cluster selection
(see [Cluster selection](#cluster-selection) and TC-11).

```mermaid
sequenceDiagram
  participant User
  participant API as Kubernetes API
  participant Sched as Scheduler
  participant Prov as external-provisioner
  participant CSI as Ceph-CSI
  participant CM as ceph-csi-config
  participant Ceph as Zone-local Ceph

  User->>API: PVC (WFFC StorageClass, topologyGroup)
  User->>API: Pod scheduled
  Sched->>API: Pod → node in zone-b
  API->>Prov: CreateVolume (selected node, topology req)
  Note over Prov: Preferred = zone-b, zone-a, zone-c, …
  Prov->>CSI: CreateVolume + accessibility_requirements
  CSI->>CM: List clusters for topologyGroup
  CSI->>CSI: Match first Preferred only (zone-b)
  CSI->>Ceph: Create volume in cluster-b
  CSI->>Prov: PV topology + volume context clusterID
  Prov->>API: PV with nodeAffinity for zone-b
```

### Test cases exercised in the lab

| ID | Scenario | Expected outcome (lab) |
| --- | --- | --- |
| TC-01..03 | Per-zone RBD and CephFS provisioning | PV `clusterID` matches zone cluster; backend object only there; `nodeAffinity` on zone segment |
| TC-04 | StatefulSet across three zones | Recreated pod stays in its zone |
| TC-05A/B | Same-zone snapshot, restore, clone | Data checksum matches |
| TC-05C | Cross-zone restore/clone | Must fail clearly; nothing created in wrong cluster (was defect **d**) |
| TC-05D | Per-cluster node-stage / expand secrets | Node plugin must not use provisioner creds (was defect **c**) |
| TC-06 | Online expand | RBD and CephFS |
| TC-07 | Delete / reclaim | No orphan images or subvolumes |
| TC-08 | Nodeplugin restart | Re-stage succeeds |
| TC-09A | One Ceph cluster down | Other zones keep provisioning; zone PVCs Pending until recovery |
| TC-09B | All nodes in one zone down | Same pinning; no volume moves to another cluster |
| TC-10 | Add cluster to ConfigMap | Picked up without driver restart |
| TC-11 | Pod in zone with no configured cluster | Must error, not bind to another zone (was defect **e**) |
| TC-12..13 | Legacy single-cluster classes | Unchanged, including CephFS without `--domainlabels` |
| TC-14 | Upgrade from v3.16.2 | Existing PVCs/snapshots OK; new topology PVCs land in correct cluster |
| TC-15 | 15 PVCs across zones | Each binds in its zone within ~30 s |

### Defects found in fork testing and design response

| ID | Summary (from [2/4](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201094043)) | Response in this proposal / fork stack |
| --- | --- | --- |
| a | CephFS Helm nodeplugin lacks `secrets` RBAC for per-cluster node-stage | Chart grants `get` on secrets when not using least-privilege RBAC; deploy manifest already matched |
| b | CephFS provisioner fatal on control-plane without zone label | Controller does not call `GetTopologyFromDomainLabels` on its own node; capability from `HasTopology()` only when `--domainlabels` is set |
| c | Per-cluster node-stage / expand secrets ignored; node uses provisioner secret | ConfigMap `provisionerSecretRef` / `nodeStageSecretRef`; driver resolution order; optional volume-context hint per dridge93 |
| d | Cross-zone restore: endless `rados: ret=-13` | `ValidateRestoreClusterMatch` with explicit InvalidArgument message |
| e | TC-11: wrong cluster when later `Preferred` zones match | `SelectClusterByTopology` uses first `Preferred` only; unit regression test |
| f | CephFS Immediate binding picks arbitrary cluster | Reject nil topology when `topologyGroup` set; CephFS `--immediate-topology=false` in chart and manifest |
| g | Opaque errors (snapshot secret, unreachable cluster) | Propagate `k8s.GetSecret` errors instead of "provided secret is empty" (RBD follow-up in stack) |

TC-11 root cause (fork walked all `Preferred` segments):

```mermaid
flowchart TD
  req["WFFC PVC, pod pinned to zone-c<br/>clusters configured only for zones a and b"]
  pref["Preferred from external-provisioner:<br/>zone-c first, then zone-a and zone-b"]
  req --> pref
  pref --> cur{"Fork bug: first cluster entry<br/>matching any Preferred segment"}
  cur -->|"zone-a matches"| bug["PV in cluster-a, zone-a affinity<br/>pod never runs"]
  pref --> want{"Fix: only first Preferred entry zone-c"}
  want -->|"no cluster serves zone-c"| err["InvalidArgument:<br/>no cluster for topology"]
```

### Early PoC notes (akaitux fork)

Before the WMP branch tests, the same 3-zone / 3-Ceph layout was run on
`akaitux/ceph-csi-multiaz` (`v3.16.2-multiaz`). Findings that informed this
design: blast-radius isolation (not storage HA) on zone loss; dependency on WFFC
and `Preferred` ordering; per-cluster secrets via volume context; snapshot restore
pinned to source cluster. See the
[PoC comment](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7063813750)
and [write-up](https://dev.to/raminnietzsche/one-kubernetes-cluster-three-zones-three-cephs-we-pulled-the-plug-on-a-zone-4kbg).

Phase 1 on the WMP branch image: upstream `make run-e2e` passed for CephFS/NFS;
full RBD passed after environmental AppArmor/trash-timeout fixes (not branch
regressions) — [3/4](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201096367).
Branch head required restoring `GetControllerExpandSecretRefForCluster` — [4/4](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201098974),
delivered as [WMP/ceph-csi#2](https://github.com/WMP/ceph-csi/pull/2).

## Test plan

Unit tests (new, no cluster needed):

- Selection: first `Preferred` only; zero match; multiple match; multiple zones
  per cluster; multi-key labels; prefix-independent matching for RBD and CephFS
  keys; empty `Preferred`; ConfigMap entries of another `topologyGroup` ignored.
  A table-driven regression test for TC-11 (selected zone has no cluster but
  other zones in `Preferred` do).
- Secret resolution order and errors.
- `validateVolumeReq` with and without `topologyGroup`.
- Existing tests for `topologyConstrainedPools` must keep passing.

E2E (multi-cluster scenarios are not in upstream CI today; Ceph-CSI e2e runs on
one Rook cluster). Re-run the lab matrix above (TC-01..TC-15) on a candidate
implementation using the
[Phase 2 topology](#lab-topology-phase-2). Minimum bar before merge:

1. TC-01..03, TC-04, TC-05A/B/C/D, TC-06..TC-11, TC-14 (map to numbered list in
   [Lab validation](#lab-validation-5177-test-reports)).
1. TC-09A/B zone outage behaviour (acceptance for #5177 item 2).
1. Legacy single-cluster and upgrade (TC-12..14).

Whether CI can host three Ceph clusters is an open question (see below).
An interim option is a separate, manually triggered job, or the documented lab
procedure run by contributors.

## Open questions

1. **Config model.** Is the **separate** `ceph-csi-topology-config` ConfigMap
   (versus extending `ceph-csi-config`) acceptable? Is `topologyGroup` the right
   StorageClass parameter name? Should Option A's `clusterIDs` syntax be kept?
   (Recommendation: dedicated ConfigMap and `topologyGroup` only.)
1. **Rook and ceph-csi-operator.** Who generates the topology ConfigMap, wires
   the mount/flag, and keeps `clusterID` references consistent with
   `ceph-csi-config`? Does the operator team agree with the schema?
1. **Secrets.** Is the security model in [Per-cluster secrets — security
   model](#per-cluster-secrets--security-model) acceptable? Should a
   kubernetes-csi change be pursued first? Should the volume
   context hint be shipped?
1. **Error codes** for no-match and for cross-cluster restore.
1. **NFS and NVMe-oF**: what per-cluster configuration is needed, and who can
   review it?
1. **Group snapshots**: is deriving `clusterID` from all sources (and
   rejecting cross-cluster) sufficient for `VolumeGroupSnapshotClass` with
   `topologyGroup`?
1. **Immediate binding** with `--immediate-topology=true`: ever supported?
1. **CI**: can the project run a multi-cluster e2e job, and where?
1. **Node plugin on unlabelled nodes**: keep the fatal error?
1. **Where does the user-facing documentation go** (`docs/rbd/deploy.md`,
    `docs/cephfs/deploy.md`) and should the design doc and the user docs be
    reviewed together?

## Phased PR plan

Each step is a small PR that passes CI on its own. Version 1 is complete after
step 6.

1. **This design document** (this PR). No code.
1. **Config schema**: add `ceph-csi-topology-config` parsing (`topologyGroup`,
   members, `topologyDomainLabels`, secret refs) and validation against
   `ceph-csi-config`; deploy/chart mounts. No provisioning behaviour change yet.
1. **Selection + RBD `CreateVolume`**: the selection function (including the
   TC-11 test), relaxed `clusterID` validation, `AccessibleTopology`, `clusterID`
   in the volume context, clear errors. Immediate binding rejected.
1. **Secrets**: resolution order in RBD for create, delete, expand, snapshot and
   stage, RBAC in manifests and charts, the secret error reporting.
1. **RBD snapshots, restore, clone, group snapshots**: pin to the source
   cluster; `topologyGroup` on snapshot / group snapshot classes; reject
   cross-cluster group snapshots.
1. **CephFS**: topology capability only with domain labels, topology-aware
   controller, `--immediate-topology=false`, per-cluster `fsName`, same
   secrets and snapshot handling.
1. **E2E**: multi-cluster scenarios and documentation; user docs in
   `docs/rbd` and `docs/cephfs`.
1. **Follow-ups**: NFS and NVMe-oF, optional kubernetes-csi proposal, further
   topology features.

Existing fork code should be reused where possible (selection and
`AccessibleTopology` handling from the WMP branch, the stage secret idea from
dridge93's branch), but re-based on current `devel`: the head of the WMP branch
(`71c21e11`) does not compile without the build fix in
[WMP/ceph-csi#2](https://github.com/WMP/ceph-csi/pull/2), and #6116 predates
`devel` changes.

## Credits and references

- WMP: the original proposal and the implementation for RBD and CephFS
  ([#5986](https://github.com/ceph/ceph-csi/pull/5986),
  branch `feature/topology-aware-volume-accessibility`), and Dzirx for the
  RBD/CephFS multi-cluster work merged into that branch
  ([WMP/ceph-csi#1](https://github.com/WMP/ceph-csi/pull/1)).
- dridge93: the first working implementation
  ([#6116](https://github.com/ceph/ceph-csi/pull/6116)) and the idea of storing
  the selected cluster's secret in the volume context.
- akaitux: fixes for #6116 and the analysis of the node-stage secret gap.
- Rakshith-R, Madhu-1, nixpanic, travisn: design guidance in
  [#5986](https://github.com/ceph/ceph-csi/pull/5986) and
  [#6116](https://github.com/ceph/ceph-csi/pull/6116).
- moskalev, dimm0: use cases in #5986.
- RaminNietzsche: the multi-zone lab and test reports
  ([1/4](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201091466),
  [2/4](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201094043),
  [3/4](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201096367),
  [4/4](https://github.com/ceph/ceph-csi/issues/5177#issuecomment-7201098974)).
- Related existing designs: [clusterid-mapping.md](./clusterid-mapping.md),
  [non-graceful-node-shutdown.md](./non-graceful-node-shutdown.md),
  [nfs.md](./nfs.md), [nvme-of.md](./nvme-of.md).
