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
- RBD and NVMe-oF: Ceph-CSI now explicitly adds `errors=remount-ro` to the mount
  options of ext4 filesystems. Without an `errors=` option, ext4 uses the error
  behavior stored in the superblock, which `mke2fs` sets to `continue` by
  default. When ext4 detects an error in the filesystem, for example a directory
  block that fails its checksum, the filesystem is now remounted read-only so
  that the workload does not keep writing to a damaged filesystem. The new
  default applies to new and existing volumes the next time they are staged on a
  node. Workloads that need the previous behavior can set `errors=continue` in
  the `mountOptions` of the StorageClass for new PVs, and in the
  `spec.mountOptions` of existing PVs, because the `mountOptions` of a
  StorageClass are only copied into PVs when they are created.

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
