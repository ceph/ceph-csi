
# CSI CephFS plugin

> **Warning:** This manual YAML deployment method is **DEPRECATED** and will be
> removed in Ceph-CSI v3.20.
>
> The [Ceph-CSI Operator](https://ceph.github.io/ceph-csi-operator) is now the
> only supported deployment method for Kubernetes. It provides automated
> driver lifecycle management, upgrades, and configuration.
>
> These manual YAML deployment instructions are **no longer tested or
> supported**. Please migrate to the operator. See the
> deprecation notice in [deploy/DEPRECATION.md](../../deploy/DEPRECATION.md)
> for migration guidance.

The CSI CephFS plugin is able to both provision new CephFS volumes
and attach and mount existing ones to workloads.

## Building

CSI plugin can be compiled in the form of a binary file or in the form
of a Docker image.
When compiled as a binary file, the result is stored in `_output/`
directory with the name `cephcsi`.
When compiled as an image, it's stored in the local Docker image store
with name `cephcsi`.

Building binary:

```bash
make cephcsi
```

Building Docker image:

```bash
make image-cephcsi
```

## Configuration

**Available command line arguments:**

| Option                    | Default value               | Description                                                                                                                                                                                                                                                                          |
| ------------------------- | --------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `--endpoint`              | `unix://tmp/csi.sock`       | CSI endpoint, must be a UNIX socket                                                                                                                                                                                                                                                  |
| `--drivername`            | `cephfs.csi.ceph.com`       | Name of the driver (Kubernetes: `provisioner` field in StorageClass must correspond to this value)                                                                                                                                                                                   |
| `--nodeid`                | _empty_                     | This node's ID                                                                                                                                                                                                                                                                       |
| `--type`                  | _empty_                     | Driver type: `[rbd/cephfs]`. If the driver type is set to  `rbd` it will act as a `rbd plugin` or if it's set to `cephfs` will act as a `cephfs plugin`                                                                                                                                        |
| `--instanceid`            | "default"                   | Unique ID distinguishing this instance of Ceph CSI among other instances, when sharing Ceph clusters across CSI instances for provisioning                                                                                                                                           |
| `--enable-fencing`        | `false`                     | Enable fencing of nodes during non-graceful shutdowns                                                                                                                                                                                                                                |
| `--config`                | `/etc/ceph-csi-config/config.json` | Path to the Ceph-CSI config file                                                                                                                                                                                                                                                     |
| `--pluginpath`            | "/var/lib/kubelet/plugins/" | The location of cephcsi plugin on host                                                                                                                                                                                                                                               |
| `--pidlimit`              | _0_                         | Configure the PID limit in cgroups. The container runtime can restrict the number of processes/tasks which can cause problems while provisioning (or deleting) a large number of volumes. A value of `-1` configures the limit to the maximum, `0` does not configure limits at all. |
| `--metricsport`           | `8080`                      | TCP port for liveness/profile metrics requests                                                                                                                                                                                                                                       |
| `--metricspath`           | `/metrics`                  | Path of prometheus endpoint where metrics will be available                                                                                                                                                                                                                          |
| `--enableprofiling`       | `false`                     | Enable Golang profiling, see [Profiling](../metrics.md#profiling)                                                                                                                                                                                                                    |
| `--polltime`              | `60s`                       | Time interval in between each poll                                                                                                                                                                                                                                                   |
| `--timeout`               | `3s`                        | Probe timeout in seconds                                                                                                                                                                                                                                                             |
| `--clustername`           | _empty_                     | Cluster name to set on subvolume                                                                                                                                                                                                                                                     |
| `--forcecephkernelclient` | `false`                     | Force enabling Ceph Kernel clients for mounting on kernels < 4.17                                                                                                                                                                                                                    |
| `--kernelmountoptions`    | _empty_                     | Comma separated string of mount options accepted by cephfs kernel mounter.<br>`Note: These options will be replaced if kernelMountOptions are defined in the ceph-csi-config ConfigMap for the specific cluster.`                                                                                                                                                                                                               |
| `--fusemountoptions`      | _empty_                     | Comma separated string of mount options accepted by ceph-fuse mounter.<br>`Note: These options will be replaced if fuseMountOptions are defined in the ceph-csi-config ConfigMap for the specific cluster.`                                                                                                                                                                                                               |
| `--domainlabels`          | _empty_                     | Kubernetes node labels to use as CSI domain labels for topology aware provisioning, should be a comma separated value (ex:= "failure-domain/region,failure-domain/zone")                                                                                                             |
| `--enable-read-affinity` | `false`                       | enable read affinity                                                                                                                                                                                                                                                                 |
| `--crush-location-labels`| _empty_                       | Kubernetes node labels that determine the CRUSH location the node belongs to, separated by ','.<br>`Note: These labels will be replaced if crush location labels are defined in the ceph-csi-config ConfigMap for the specific cluster.`                                                                                                                                                                                       |
| `--topology-labels`      | _empty_                       | Node labels, in the format `label:value,label:value`, used instead of the Kubernetes node labels to determine the topology domains, so no Kubernetes API access is needed. Unless `--domainlabels` is set, all labels are used as domain labels (ex: `--topology-labels=failure-domain/region:eu,failure-domain/zone:ams`). If `--domainlabels` is set, its entries must match the labels exactly, including their prefix. Labels with a blank value are ignored. This makes topology usable on non-Kubernetes clusters, by specifying the labels for an instance directly. |
| `--radosnamespacecephfs`| _empty_                       | CephFS RadosNamespace used to store CSI specific objects and keys.                                                                                                                               |
| `--logslowopinterval`   | `30s`                         | Log slow operations at the specified rate. Operation is considered slow if it outlives its deadline.                                                                                             |
| `--feature-gates`       | _empty_                       | Comma-separated list of feature gates (e.g., `SlowGRPCRestart=false`). Available gates: `SlowGRPCRestart` (default: `true`) — restart the process when a unary gRPC call is stuck for more than 10 minutes. |

**NOTE:** The parameter `-forcecephkernelclient` enables the Kernel
CephFS mounter on kernels < 4.17.
**This is not recommended/supported if the kernel does not support quota.**

**Available environmental variables:**

`KUBERNETES_CONFIG_PATH`: if you use `k8s_configmap` as metadata store, specify
the path of your k8s config file (if not specified, the plugin will assume
you're running it inside a k8s cluster and find the config itself).

**Available volume parameters:**

| Parameter                                                                                           | Required       | Description                                                                                                                                                                                                             |
|-----------------------------------------------------------------------------------------------------|----------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `clusterID`                                                                                         | yes            | String representing a Ceph cluster, must be unique across all Ceph clusters in use for provisioning, cannot be greater than 36 bytes in length, and should remain immutable for the lifetime of the Ceph cluster in use |
| `fsName`                                                                                            | yes            | CephFS filesystem name into which the volume shall be created                                                                                                                                                           |
| `mounter`                                                                                           | no             | Mount method to be used for this volume. Available options are `kernel` for Ceph kernel client and `fuse` for Ceph FUSE driver. Defaults to "default mounter".                                                          |
| `pool`                                                                                              | no             | Ceph pool into which volume data shall be stored                                                                                                                                                                        |
| `volumeNamePrefix`                                                                                  | no             | Prefix to use for naming subvolumes (defaults to `csi-vol-`).                                                                                                                                                           |
| `snapshotNamePrefix`                                                                                | no             | Prefix to use for naming snapshots (defaults to `csi-snap-`)                                                                                                                                                            |
| `backingSnapshot`                                                                                   | no             | Boolean value. The PVC shall be backed by the CephFS snapshot specified in its data source. `pool` parameter must not be specified. (defaults to `true`)                                                               |
| `kernelMountOptions`                                                                                | no             | Comma separated string of mount options accepted by cephfs kernel mounter, by default no options are passed. Check man mount.ceph for options.                                                                          |
| `fuseMountOptions`                                                                                  | no             | Comma separated string of mount options accepted by ceph-fuse mounter, by default no options are passed.                                                                                                                |
| `csi.storage.k8s.io/provisioner-secret-name`, `csi.storage.k8s.io/node-stage-secret-name`           | for Kubernetes | Name of the Kubernetes Secret object containing Ceph client credentials. Both parameters should have the same value                                                                                                     |
| `csi.storage.k8s.io/provisioner-secret-namespace`, `csi.storage.k8s.io/node-stage-secret-namespace` | for Kubernetes | Namespaces of the above Secret objects                                                                                                                                                                                  |
| `encrypted`                                                                                         | no             | disabled by default, use `"true"` to enable fscrypt encryption on PVC and `"false"` to disable it. **Do not change for existing storageclasses**                                                                          |
| `encryptionKMSID`                                                                                   | no             | required if encryption is enabled and a kms is used to store passphrases                                                                                                                                                |
| `extraDeploy` | no | array of extra objects to deploy with the release |

**NOTE:** An accompanying CSI configuration file, needs to be provided to the
running pods. Refer to [Creating CSI configuration](https://github.com/ceph/ceph-csi/blob/devel/examples/README.md#creating-csi-configuration)
for more information.

**NOTE:** A suggested way to populate and retain uniqueness of the clusterID is
to use the output of `ceph fsid` of the Ceph cluster to be used for
provisioning.

**Required secrets for provisioning:**
User credentials with access to an existing volume

* `userID`: ID of a user client
* `userKey`: key of a user client

Notes on volume size: when provisioning a new volume, `max_bytes` quota
attribute for this volume will be set to the requested volume size (see [Ceph
quota documentation](http://docs.ceph.com/docs/nautilus/cephfs/quota/)). A request
for a zero-sized volume means no quota attribute will be set.

## Deployment with Kubernetes

Requires Kubernetes 1.14+

Use the [cephfs templates](../../deploy/cephfs/kubernetes)

Your Kubernetes cluster must allow privileged pods (i.e. `--allow-privileged`
flag must be set to true for both the API server and the kubelet). Moreover, as
stated in the [mount propagation
docs](https://kubernetes.io/docs/concepts/storage/volumes/#mount-propagation),
the Docker daemon of the cluster nodes must allow shared mounts.

YAML manifests are located in `deploy/cephfs/kubernetes`.

**Create CSIDriver object:**

```bash
kubectl create -f csidriver.yaml
```

**Deploy RBACs for sidecar containers and node plugins:**

```bash
kubectl create -f csi-provisioner-rbac.yaml
kubectl create -f csi-nodeplugin-rbac.yaml
```

Those manifests deploy service accounts, cluster roles and cluster role
bindings. These are shared for both RBD and CephFS CSI plugins, as they require
the same permissions.

**Deploy ConfigMap for CSI plugins:**

```bash
kubectl create -f csi-config-map.yaml
```

The configmap deploys an empty CSI configuration that is mounted as a volume
within the Ceph CSI plugin pods. To add a specific Ceph clusters configuration
details, refer to [Creating CSI configuration](https://github.com/ceph/ceph-csi/blob/devel/examples/README.md#creating-csi-configuration)
for more information.

**Deploy Ceph configuration ConfigMap for CSI pods:**

```bash
kubectl create -f ../../ceph-conf.yaml
```

**Deploy prerequisites for CSI Snapshot:**

If you intend to use the snapshot functionality in Kubernetes cluster,
please refer to [snap-clone.md](../snap-clone.md#prerequisite)

**Deploy CSI sidecar containers:**

```bash
kubectl create -f csi-cephfsplugin-provisioner.yaml
```

Deploys deployment of provision which includes external-provisioner
,external-attacher for CSI CephFS.

**Deploy CSI CephFS driver:**

```bash
kubectl create -f csi-cephfsplugin.yaml
```

Deploys a daemon set with two containers: CSI node-driver-registrar and
the CSI CephFS driver.

**NOTE:**
In case you want to use a different release version, replace canary with the
release version in the
[provisioner](../../deploy/cephfs/kubernetes/csi-cephfsplugin-provisioner.yaml)
and [nodeplugin](../../deploy/cephfs/kubernetes/csi-cephfsplugin.yaml) YAMLs.

```yaml
# for stable functionality replace canary with latest release version
    image: quay.io/cephcsi/cephcsi:canary
```

Check the release version [here.](../../README.md#ceph-csi-container-images-and-release-compatibility)

## Verifying the deployment in Kubernetes

After successfully completing the steps above, you should see output similar to this:

```bash
$ kubectl get all
NAME                                 READY     STATUS    RESTARTS   AGE
pod/csi-cephfsplugin-provisioner-0   4/4       Running   0          25s
pod/csi-cephfsplugin-rljcv           3/3       Running   0          24s

NAME                                   TYPE        CLUSTER-IP       EXTERNAL-IP   PORT(S)     AGE
service/csi-cephfsplugin-provisioner   ClusterIP   10.101.78.75     <none>        8080/TCP   26s
...
```

Once the CSI plugin configuration is updated with details from a Ceph cluster of
choice, you can try deploying a demo pod from examples/cephfs using the
instructions
[provided](https://github.com/ceph/ceph-csi/blob/devel/examples/README.md#deploying-the-storage-class)
to
test the deployment further.

### Notes on volume deletion

Dynamically provisioned volumes are deleted by the driver, when requested to
do so. Statically provisioned volumes, from plugin versions less than or
equal to 1.0.0, are a no-op when a delete operation is performed against the
same, and are expected to be deleted on the Ceph cluster by the user.

## Deployment with Helm

The same requirements from the Kubernetes section apply here, i.e. Kubernetes
version, privileged flag and shared mounts.

The Helm chart is located in `charts/ceph-csi-cephfs`.

**Deploy Helm Chart:**

[See the Helm chart readme for installation instructions.](../../charts/ceph-csi-cephfs/README.md)

## Read Affinity using crush locations for CephFS subvolumes

Ceph CSI supports mounting CephFS subvolumes with kernel mount options
`"read_from_replica=localize,crush_location=type1:value1|type2:value2"` to
allow serving reads from the most local OSD (according to OSD locations as
defined in the CRUSH map).

This can be enabled by adding labels to Kubernetes nodes like
`"topology.io/region=east"` and `"topology.io/zone=east-zone1"` and
passing command line arguments `"--enable-read-affinity=true"` and
`"--crush-location-labels=topology.io/zone,topology.io/region"` to Ceph CSI
CephFS daemonset pod "csi-cephfsplugin" container, resulting in Ceph CSI adding
`"--options read_from_replica=localize,crush_location=zone:east-zone1|region:east"`
kernel mount options during cephfs mount operation.
If enabled, this option will be added to all CephFS subvolumes mapped by Ceph CSI.
Well known labels can be found
[here](https://kubernetes.io/docs/reference/labels-annotations-taints/).

>Note: Label values will have all its dots `"."` normalized with dashes `"-"`
in order for it to work with ceph CRUSH map.

## CephFS Volume Encryption

CephFS volumes support filesystem-level encryption using the fscrypt kernel
feature. The KMS configuration is shared with RBD encryption; only KMS
backends that expose a raw passphrase are supported.

See [Encrypted Volumes](../encrypted-volumes.md#cephfs-volume-encryption)
for the full configuration, KMS compatibility matrix, volume layout and
prerequisites.

## CephFS PVC Provisioning

Requires subvolumegroup to be created before provisioning the PVC.
If the subvolumegroup provided in `ceph-csi-config` ConfigMap is missing
in the ceph cluster, the PVC creation will fail and will stay in `Pending` state.

## Kubernetes ServiceAccount Based Volume Access

Ceph-CSI supports optionally restricting CephFS subvolume
access to specific Kubernetes ServiceAccounts. When
configured, only Pods running with one of the allowed
ServiceAccounts can mount the subvolume. One or more
ServiceAccounts can be specified as a comma-separated
list. This feature uses CephFS subvolume metadata to
store the restriction and the CSI
[`podInfoOnMount`][pod-info-on-mount] mechanism to
identify the Pod's ServiceAccount during mount.

[pod-info-on-mount]:
<https://kubernetes-csi.github.io/docs/pod-info.html#pod-info-on-mount-with-csi-driver-object>

### How it works

1. A storage admin sets the
   `.cephfs.csi.ceph.com/serviceaccount` metadata on a
   CephFS subvolume to specify the allowed
   ServiceAccount name(s) as a comma-separated list.
1. During `ControllerPublishVolume`, Ceph-CSI reads this metadata and passes
   it to the node via publish context.
1. During `NodePublishVolume`, Ceph-CSI splits the
   comma-separated value and checks whether the Pod's
   ServiceAccount (provided via volume context by
   Kubelet) matches any entry.
1. If the ServiceAccount was set in metadata and does
   not match any of the allowed ServiceAccounts, the
   mount is rejected with a `PermissionDenied` error.

### Prerequisites

The [`podInfoOnMount`][pod-info-on-mount] field must be
set to `true` in the CSIDriver spec so that Kubelet
passes Pod information (including ServiceAccount name)
in the volume context during `NodePublishVolume`.
Without this, the restriction cannot be enforced and
all mounts are allowed.

This feature requires controller-publish-secret set in storageclass
for newer PVCs. For existing PVCs, the workaround mentioned
[here](../design/proposals/non-graceful-node-shutdown.md#workaround-for-older-pvs)
can be used.

### Setting the restriction on a CephFS subvolume

Use the `ceph fs subvolume metadata set` command to
set the allowed ServiceAccount(s). Multiple
ServiceAccounts can be specified as a
comma-separated list:

```bash
ceph fs subvolume metadata set \
  <filesystem> <subvolume> --group_name=<group> \
  .cephfs.csi.ceph.com/serviceaccount \
  <service-account-name>[,<service-account-name>...]
```

For example, to restrict a subvolume to the
`my-app-sa` ServiceAccount:

```bash
ceph fs subvolume metadata set myfs \
  csi-vol-abc123 --group_name=csi \
  .cephfs.csi.ceph.com/serviceaccount my-app-sa
```

To allow multiple ServiceAccounts:

```bash
ceph fs subvolume metadata set myfs \
  csi-vol-abc123 --group_name=csi \
  .cephfs.csi.ceph.com/serviceaccount \
  my-app-sa,my-worker-sa
```

### Removing the restriction

To remove the restriction and allow any ServiceAccount to mount the subvolume:

```bash
ceph fs subvolume metadata rm <filesystem> <subvolume> --group_name=<group> \
  .cephfs.csi.ceph.com/serviceaccount
```

All the Pods using the PVC should be scaled down completely and then scaled up for
removing the restriction after removing metadata from the subvolume.

## MDS pinning using VolumeAttributesClass

CephFS subvolumes can be pinned to MDS ranks to control how their metadata is
distributed across the MDS daemons of the filesystem. Ceph-CSI exposes this
through the `VolumeAttributesClass` (VAC) mutable parameters, which are applied
to an existing volume via the CSI `ControllerModifyVolume` RPC.

This maps directly to:

```bash
ceph fs subvolume pin <vol_name> <sub_name> <pin_type> <pin_setting>
```

See the upstream documentation for the semantics of each pin type:
<https://docs.ceph.com/en/latest/cephfs/multimds/#cephfs-pinning>

### Supported parameters

The following parameters are supported. They are **mutually exclusive**: at most
one may be set on a single `VolumeAttributesClass`.

| Parameter             | Pin type      | Value                                     |
| --------------------- | ------------- | ----------------------------------------- |
| `mds-pin-export`      | `export`      | MDS rank, an integer `>= -1` (`-1` unpins)|
| `mds-pin-distributed` | `distributed` | `"1"` to enable, `"0"` to disable         |
| `mds-pin-random`      | `random`      | float in the range `0.0`-`1.0`            |

### Example

An example `VolumeAttributesClass` is available at
[volumeattributesclass.yaml][cephfs-vac-example].

[cephfs-vac-example]: ../../examples/cephfs/volumeattributesclass.yaml

Create the `VolumeAttributesClass` and reference it from a PVC using the
`volumeAttributesClassName` field. The driver applies the pin when the PVC is
associated with the class, and re-applies it when the class is changed.

```bash
kubectl create -f ../examples/cephfs/volumeattributesclass.yaml
```

## Recovering a lost kernel staging mount

For ordinary, unencrypted kernel CephFS volumes without a backing snapshot,
a successful new NodeStageVolume call records the Stage capability, volume
context, credentials and staging path in `/csi/mountinfo`. This directory must
be mounted persistently, as it is for FUSE recovery in the supplied node-plugin
manifest. Records contain credentials and are written with mode `0600`.

When NodePublishVolume finds that the staging mount is missing and the requested
Pod target is not mounted, it can restore staging from this record before
publishing the volume. Stage, Unstage and kernel Publish operations on the same
volume are serialized. Recovery does not unmount existing Pod targets or corrupt
staging mounts. A conflicting filesystem at the staging path is rejected.
No kubelet change or CSIDriver annotation is required.

Volumes staged before this feature was installed have no kernel recovery record.
They need a normal Unstage/Stage lifecycle before recovery becomes available;
upgrading the node plugin alone does not populate these records. If recording
fails, staging still succeeds, but automatic recovery is unavailable. Recovery
uses the recorded credentials; revoked or rotated credentials can prevent it.
A successful Stage refreshes the record with the supplied credentials only when
it creates a new staging mount.

This mechanism restores a missing staging mount for a new publication. It does
not repair a hung kernel client, replace an incorrect mount, or reconnect
previously broken application mounts. Missing or incompatible records fail the
Publish request without modifying existing mounts.
