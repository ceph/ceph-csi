# v3.19 Pending Release Notes

## Breaking changes

- Journal metadata now uses sharded `csiDirectory` objects for new CSI name
  mappings. This is a forward-only upgrade for journal metadata: newer
  ceph-csi versions can read legacy `csiDirectory` entries, but older versions
  only read the legacy unsharded object and cannot see mappings written to
  shard oids after the upgrade. Downgrading after new entries have been written
  in the upgraded version can break idempotent lookups for those entries.
- Default host PID settings were flipped off for the `netNamespaceFilePath`
  deprecation / removal. `hostPID` changed from `true` to `false` in all
  static nodeplugin manifests, and OpenShift sample SCCs set `allowHostPID`
  from `true` to `false` (including
  `deploy/nvmeof/kubernetes/csi-nodeplugin-scc.yaml`). Helm charts default
  `nodeplugin.hostPID` to `false`; they set `hostPID` automatically when
  `csiConfig` includes `netNamespaceFilePath`. With
  `externallyManagedConfigmap: true`, set `nodeplugin.hostPID: true`
  explicitly (the chart cannot read the external ConfigMap). Users who still
  need host PID (including `netNamespaceFilePath`) must set `hostPID: true`
  and, on OpenShift, `allowHostPID: true` themselves.
- A new feature gate `DisableRBDFlatten` (default: `true`) is enabled by
  default. ceph-csi no longer flattens RBD images: at the clone-depth hard
  limit (`--rbdhardmaxclonedepth`) `CreateVolume` and `CreateSnapshot` fail
  with `FailedPrecondition` instead of flattening, and the node-side pre-map
  flatten for old kernels without deep-flatten support is skipped. This
  affects the RBD and NVMe-oF drivers, in both the controller/provisioner
  and the node plugin. To restore the previous flattening behavior, opt out
  with `--feature-gates=DisableRBDFlatten=false`. Enabling the gate by default
  is temporary until
  [ceph-csi#6839](https://github.com/ceph/ceph-csi/issues/6839) is resolved.

## Features

1. Added an optional `TLS_MIN_VERSION` setting to the `kmip` KMS provider,
   which sets the minimum TLS version the provider may use. That minimum was
   previously hardcoded to TLS 1.2, and TLS 1.3 was used whenever the KMIP
   server offered it, with no way to require it. The setting defaults to
   `"1.2"` and keeps that behavior. Setting it to `"1.3"` requires TLS 1.3, so
   that a deployment held to a TLS 1.3 baseline fails to connect to a KMIP
   server that only offers TLS 1.2 instead of silently continuing over
   TLS 1.2. The negotiated TLS version and cipher suite are now logged for
   each KMIP connection.

1. NVMe-oF: moved the `ListListeners` query from `CreateVolume` to
   `ControllerPublishVolume`. Listeners are now fetched live at publish
   time and passed through the publish context to the node, so the list
   stays accurate across gateway scale-up/scale-down events
   (restart the test-pod is required).
   The node server reads listeners from the publish context instead of the volume
   context, failback to volume context for backward compatibility when node-server
   is updated, but provisioner is not.

1. Added an optional `--config` command line argument to set the path of the
   Ceph-CSI config file, defaults to: `/etc/ceph-csi-config/config.json`.

1. Added the `--topology-labels` flag for the RBD and CephFS drivers. It takes
   node labels in the format `label:value,label:value` and is used instead of
   the Kubernetes node labels to determine the topology domains. Unless
   `--domainlabels` is set, all given labels are used as domain labels.
   This makes topology usable on non-Kubernetes clusters, by specifying the
   labels for an instance directly.

1. `CreateVolume` and `DeleteVolume` of RBD, CephFS, NFS and NVMe-oF, and
   `ControllerModifyVolume` of CephFS and NFS, now return the gRPC code
   `Unauthenticated` when Ceph rejects the user or key, and `PermissionDenied`
   when the user lacks caps, instead of `Internal`, `InvalidArgument` or
   `Unknown`. This lets the external-provisioner drop a stale cached Secret.
   Other failures of these calls that returned `Unknown` now return `Internal`.
   Alerts that match on the old codes need an update.

1. `CreateVolume` of RBD, CephFS, NFS and NVMe-oF now returns the gRPC code
   `FailedPrecondition` instead of `InvalidArgument` when the `clusterID` of
   the StorageClass is not in the Ceph-CSI config. The external-provisioner
   treats `InvalidArgument` as infeasible and calls `CreateVolume` again only
   after `--retry-interval-max` (5 minutes by default), so a PVC created
   shortly before its cluster ID was added stayed Pending for that long.
   `DeleteVolume`, `CreateVolume` from a snapshot or clone, and
   `ControllerModifyVolume` of NFS return it too in that case, instead of
   `Internal`, `NotFound` or `InvalidArgument`. Alerts that match on the old
   codes need an update.

## NOTE

- The `--setmetadata` flag has been removed. The flag was deprecated in
  v3.17 and had no effect (metadata is always set on volumes).
- The `aws-metadata` and `aws-sts-metadata` KMS providers now use
  aws-sdk-go-v2, as aws-sdk-go (v1) has reached end-of-support. No
  configuration changes are required.
- RBD QoS configured through a `VolumeAttributesClass` is no longer inherited
  by clones or snapshot restores. Each volume receives only the QoS defined in
  its own `VolumeAttributesClass`. QoS is never changed based on the absence of
  keys. To drop a limit, set that key explicitly: `"max"` for cgroup v2 QoS
  (krbd) or `"0"` for traditional NBD QoS (rbd-nbd).

## Deprecations

- The `netNamespaceFilePath` configuration option is now deprecated and will be
  removed in a future release. Users should migrate to using host networking for
  CSI plugin pods instead. When this feature is detected, a deprecation warning
  will be logged at the WARNING level.
- Helm charts and manual YAML deployments are deprecated in v3.19 and will
  be removed in v3.20. The Ceph-CSI Operator is now the officially
  supported deployment method for Kubernetes. See `deploy/DEPRECATION.md`
  for migration guidance.
