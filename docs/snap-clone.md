# Create snapshot and Clone Volume

- [Prerequisite](#prerequisite)
- [Create CephFS Snapshot and Clone Volume](#create-cephfs-snapshot-and-clone-volume)
   - [Create CephFS SnapshotClass](#create-cephfs-snapshotclass)
   - [Create CephFS Snapshot](#create-cephfs-snapshot)
   - [Restore CephFS Snapshot to a new PVC](#restore-cephfs-snapshot)
   - [Clone CephFS PVC](#clone-cephfs-pvc)
- [Create RBD Snapshot and Clone Volume](#create-rbd-snapshot-and-clone-volume)
   - [Create RBD SnapshotClass](#create-rbd-snapshotclass)
   - [Create RBD Snapshot](#create-rbd-snapshot)
   - [Restore RBD Snapshot to a new PVC](#restore-rbd-snapshot)
   - [Clone RBD PVC](#clone-rbd-pvc)

## Prerequisite

- For snapshot functionality to be supported for your Kubernetes cluster, the
  Kubernetes version running in your cluster should be >= v1.17. We also need the
  `snapshot controller` deployed in your Kubernetes cluster along with `csi-snapshotter`
  sidecar container.
  Refer [external-snapshotter](https://github.com/kubernetes-csi/external-snapshotter/)
  for more information on these sidecar controllers. There should
  be a `volumesnapshotclass` object present in the cluster
  for snapshot request to be satisfied.

   - To install snapshot controller and CRD

    ```console
    ./scripts/install-snapshot.sh install
    ```

    To install from specific external-snapshotter version, you can leverage
    `SNAPSHOT_VERSION` variable, for example:

    ```console
    SNAPSHOT_VERSION="v5.0.1" ./scripts/install-snapshot.sh install
    ```

   - In the future, you can choose to cleanup by running

    ```console
    ./scripts/install-snapshot.sh cleanup
    ```

## Create CephFS Snapshot and Clone Volume

### Create CephFS SnapshotClass

```console
kubectl create -f https://raw.githubusercontent.com/ceph/ceph-csi/devel/examples/cephfs/snapshotclass.yaml
```

### Create CephFS Snapshot

The snapshot is created on/for an existing PVC. You should
have a PVC in bound state before creating snapshot from it.
It is recommended to create a volume snapshot or a PVC clone
only when the PVC is not in use.
Please refer pvc creation [doc](https://github.com/ceph/ceph-csi/blob/devel/docs/cephfs/deploy.md)
for more information on how to create a PVC.

- Verify if PVC is in Bound state

```console
$ kubectl get pvc
NAME              STATUS        VOLUME                                     CAPACITY   ACCESS MODES   STORAGECLASS   AGE
csi-cephfs-pvc    Bound         pvc-1ea51547-a88b-4ab0-8b4a-812caeaf025d   1Gi        RWX            csi-cephfs-sc  20h
```

- Create snapshot of the bound PVC

```console
$ kubectl create -f https://raw.githubusercontent.com/ceph/ceph-csi/devel/examples/cephfs/snapshot.yaml
volumesnapshot.snapshot.storage.k8s.io/cephfs-pvc-snapshot created
```

- Get details about the snapshot

```console
$ kubectl get volumesnapshot
NAME                  READYTOUSE   SOURCEPVC       SOURCESNAPSHOTCONTENT   RESTORESIZE   SNAPSHOTCLASS                SNAPSHOTCONTENT                                    CREATIONTIME   AGE
cephfs-pvc-snapshot   true         csi-cephfs-pvc                          1Gi           csi-cephfsplugin-snapclass   snapcontent-34476204-a14a-4d59-bfbc-2bbba695652c   3s             6s

```

- Get details about the volumesnapshotcontent

```console
$ kubectl get volumesnapshotcontent
NAME                                               READYTOUSE   RESTORESIZE   DELETIONPOLICY   DRIVER                                  VOLUMESNAPSHOTCLASS                         VOLUMESNAPSHOT            VOLUMESNAPSHOTNAMESPACE   AGE
snapcontent-881cb74a-9dff-4989-a83d-eece5ed079af   true         1073741824    Delete           cephfs.csi.ceph.com                     csi-cephfsplugin-snapclass                  cephfs-pvc-snapshot       default                   12m

```

### Restore CephFS Snapshot

```console
kubectl create -f https://raw.githubusercontent.com/ceph/ceph-csi/devel/examples/cephfs/pvc-restore.yaml
```

```console
$ kubectl get pvc
NAME                 STATUS   VOLUME                                     CAPACITY   ACCESS MODES   STORAGECLASS   AGE
csi-cephfs-pvc       Bound    pvc-1ea51547-a88b-4ab0-8b4a-812caeaf025d   1Gi        RWX            csi-cephfs-sc  20h
cephfs-pvc-restore   Bound    pvc-95308c75-6c93-4928-a551-6b5137192209   1Gi        RWX            csi-cephfs-sc  11m
```

### Clone CephFS PVC

```console
kubectl create -f https://raw.githubusercontent.com/ceph/ceph-csi/devel/examples/cephfs/pvc-clone.yaml
```

```console
$ kubectl get pvc
NAME                 STATUS   VOLUME                                     CAPACITY   ACCESS MODES   STORAGECLASS   AGE
csi-cephfs-pvc       Bound    pvc-1ea51547-a88b-4ab0-8b4a-812caeaf025d   1Gi        RWX            csi-cephfs-sc  20h
cephfs-pvc-clone     Bound    pvc-b575bc35-d521-4c41-b4f9-1d733cd28fdf   1Gi        RWX            csi-cephfs-sc  39s
cephfs-pvc-restore   Bound    pvc-95308c75-6c93-4928-a551-6b5137192209   1Gi        RWX            csi-cephfs-sc  55m
```

## Create RBD Snapshot and Clone Volume

The filesystem and raw block examples in `examples/rbd` share the
VolumeSnapshotClass defined in
[snapshotclass.yaml](https://github.com/ceph/ceph-csi/blob/devel/examples/rbd/snapshotclass.yaml).
For a filesystem PVC, create the snapshot with
[snapshot.yaml](https://github.com/ceph/ceph-csi/blob/devel/examples/rbd/snapshot.yaml).

Once you created RBD PVC, you'll need to customize `snapshotclass.yaml` and
make sure the `clusterid` parameter matches `clusterid` mentioned in the
storageclass from which the PVC got created.
If you followed the documentation to create the rbdplugin, you shouldn't
have to edit any other file.

After configuring everything you needed, deploy the snapshotclass:

### Create RBD SnapshotClass

```bash
kubectl create -f snapshotclass.yaml
```

### Verify that the SnapshotClass was created

```console
$ kubectl get volumesnapshotclass
NAME                                        DRIVER                                  DELETIONPOLICY   AGE
csi-rbdplugin-snapclass                     rbd.csi.ceph.com                        Delete           30m

```

### Create RBD Snapshot

```bash
kubectl create -f snapshot.yaml
```

### Verify if your Volume Snapshot has successfully been created

```console
$ kubectl get volumesnapshot
NAME               READYTOUSE   SOURCEPVC   SOURCESNAPSHOTCONTENT   RESTORESIZE   SNAPSHOTCLASS                            SNAPSHOTCONTENT                                    CREATIONTIME   AGE
rbd-pvc-snapshot   true         rbd-pvc                             1Gi           csi-rbdplugin-snapclass                  snapcontent-905e6015-2403-4302-8a4e-cd3bdf63507b   78s            79s
```

### Restore RBD Snapshot

To restore the snapshot to a new PVC, create
[pvc-restore.yaml](https://github.com/ceph/ceph-csi/blob/devel/examples/rbd/pvc-restore.yaml)
and a testing pod [pod-restore.yaml](https://github.com/ceph/ceph-csi/blob/devel/examples/rbd/pod-restore.yaml)

```bash
kubectl create -f pvc-restore.yaml
kubectl create -f pod-restore.yaml
```

#### Restore a raw block PVC

Use a raw block snapshot because the RBD provisioner prevents
volume mode conversion.

If you haven't already created `csi-rbdplugin-snapclass`, set `clusterID` in
`snapshotclass.yaml` to match your StorageClass and
[create the snapshot class](#create-rbd-snapshotclass).

```bash
kubectl create -f raw-block-pvc.yaml
```

If your StorageClass uses `WaitForFirstConsumer`, run
`kubectl create -f raw-block-pod.yaml` to trigger binding. Once the pod is
running, run `kubectl delete -f raw-block-pod.yaml` to release the volume
before taking the snapshot.

```bash
kubectl wait --for=jsonpath='{.status.phase}'=Bound \
    pvc/raw-block-pvc --timeout=5m
kubectl create -f snapshot-block.yaml
kubectl wait --for=jsonpath='{.status.readyToUse}'=true \
    volumesnapshot/rbd-block-pvc-snapshot --timeout=5m
kubectl create -f pvc-block-restore.yaml
kubectl create -f pod-block-restore.yaml
```

### Clone RBD PVC

**Warning:** Cloning an RBD PVC into a different pool (the StorageClass
`pool` parameter) or a different `radosNamespace` is not supported.
The clone may be created successfully, but later flattening can fail
because the child image is looked up in the source pool and namespace.
Using a different `dataPool` while keeping the same pool and namespace
is supported.

To provision a volume in another pool within the same Ceph cluster, create a
VolumeSnapshot of the source PVC and restore it to a new PVC using a
StorageClass configured for the destination pool.
See [Restore RBD Snapshot](#restore-rbd-snapshot).

```console
$ kubectl create -f https://raw.githubusercontent.com/ceph/ceph-csi/devel/examples/rbd/pvc-clone.yaml
$ kubectl get pvc
NAME              STATUS    VOLUME                                     CAPACITY   ACCESS MODES   STORAGECLASS      AGE
rbd-pvc           Bound     pvc-c2ffdc98-3abe-4b07-838c-35a2a8067771   1Gi        RWO            rook-ceph-block   41m
rbd-pvc-clone     Bound     pvc-b575bc35-d521-4c41-b4f9-1d733cd28fdf   1Gi        RWO            rook-ceph-block   45m
rbd-pvc-restore   Bound     pvc-95308c75-6c93-4928-a551-6b5137192209   1Gi        RWO            rook-ceph-block   45m
```
