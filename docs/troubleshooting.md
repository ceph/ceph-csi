# Troubleshooting Guide

This guide helps diagnose common Ceph-CSI issues in Kubernetes clusters,
including provisioning failures, stuck volume deletions, hung operations,
and Ceph monitor connectivity problems.

## 1. Check Kubernetes Events and Pod Logs

Start by inspecting events on the affected PVC, PV, or application Pod:

```bash
kubectl describe pvc <pvc-name> -n <namespace>
kubectl describe pv <pv-name>
kubectl describe pod <app-pod-name> -n <namespace>
```

### Which Pod Logs to Check

* **Provisioning, deletion, snapshot, and resize issues:** check the
  provisioner pods (`csi-rbdplugin-provisioner-*` or
  `csi-cephfsplugin-provisioner-*`).
* **Mount, stage, publish, or node-level unmap issues:** check the
  nodeplugin DaemonSet pod (`csi-rbdplugin-*` or `csi-cephfsplugin-*`)
  running on the same Kubernetes node as the application pod.

Find the node hosting your pod and locate the corresponding CSI pods:

```bash
kubectl get pod <app-pod-name> -n <namespace> -o wide
kubectl get pods -n <csi-namespace> -o wide
```

Inspect logs from the main driver container and CSI sidecars:

```bash
# RBD provisioner logs (driver + provisioner/snapshotter/resizer/attacher sidecars)
kubectl logs -n <csi-namespace> <csi-rbdplugin-provisioner-pod> -c csi-rbdplugin
kubectl logs -n <csi-namespace> <csi-rbdplugin-provisioner-pod> -c csi-provisioner
kubectl logs -n <csi-namespace> <csi-rbdplugin-provisioner-pod> -c csi-snapshotter
kubectl logs -n <csi-namespace> <csi-rbdplugin-provisioner-pod> -c csi-resizer
kubectl logs -n <csi-namespace> <csi-rbdplugin-provisioner-pod> -c csi-attacher

# RBD nodeplugin logs on the target node
kubectl logs -n <csi-namespace> <csi-rbdplugin-node-pod> -c csi-rbdplugin

# CephFS provisioner and nodeplugin logs
kubectl logs -n <csi-namespace> <csi-cephfsplugin-provisioner-pod> -c csi-cephfsplugin
kubectl logs -n <csi-namespace> <csi-cephfsplugin-node-pod> -c csi-cephfsplugin
```

Add `--previous` if the container recently restarted, or increase log
verbosity (`-v=5`) in the driver container args when reproducing an issue.

## 2. Hung Operations and `operation already exists` Errors

When a CSI operation takes too long or hangs, Kubernetes retries the RPC
and Ceph-CSI logs an error similar to:

```text
an operation with the given Volume ID ... already exists
```

1. **Identify the in-flight operation in the driver logs:**

   ```bash
   kubectl logs -n <csi-namespace> <csi-pod-name> -c <csi-container> | grep -i "already exists"
   ```

1. **Check for hung backend processes inside the pod:**

   Exec into the provisioner or nodeplugin container where the error
   occurred and list running `rbd`, `ceph`, or `mount` processes:

   ```bash
   kubectl exec -n <csi-namespace> -it <csi-pod-name> -c <csi-container> -- ps aux
   ```

1. **Check active RBD watchers (if deletion or unmap is blocked):**

   Check whether any client still holds a watcher on the RBD image.
   When running this command from a nodeplugin container, pass the monitor
   endpoints and Ceph credentials explicitly; `/etc/ceph/` may not contain
   the required configuration or credentials:

   ```bash
   rbd -m <mon-endpoints> --id <user-id> --key <user-key> status <pool-name>/<rbd-image-name>
   ```

## 3. Force Unmap RBD Device to Unblock Deletion

If a nodeplugin pod or host lost the mountpoint but the kernel RBD device
is still mapped, volume deletion or node unstaging can remain stuck.

1. **List mapped RBD devices on the node (via the nodeplugin container):**

   ```bash
   kubectl exec -n <csi-namespace> -it <csi-rbdplugin-node-pod> -c csi-rbdplugin -- rbd showmapped
   ```

1. **Verify no active mountpoint uses the device:**

   ```bash
   kubectl exec -n <csi-namespace> -it <csi-rbdplugin-node-pod> -c csi-rbdplugin -- findmnt /dev/rbd<N>
   ```

1. **Force unmap the stale RBD device only after confirming it is unused:**

   ```bash
   kubectl exec -n <csi-namespace> -it <csi-rbdplugin-node-pod> -c csi-rbdplugin -- rbd unmap -o force /dev/rbd<N>
   ```

For cleaning up stale PV, OMAP, RBD image, or CephFS subvolume
resources left behind after manual deletion or `Retain` reclaim policy,
see the [Stale Resource Cleanup](resource-cleanup.md) guide.

## 4. Check Ceph Monitor Network Connectivity

Provisioning, mounting, and deletion failures often happen when CSI pods
cannot reach the Ceph monitor (`mon`) endpoints.

1. **Check the configured monitor endpoints in the `ceph-csi-config`
   ConfigMap:**

   ```bash
   kubectl get configmap ceph-csi-config -n <csi-namespace> -o yaml
   ```

1. **Test TCP connectivity to each monitor IP and port (default
   `6789` / `3300`):**

   Run the check from both a provisioner pod and a nodeplugin pod:

   ```bash
   kubectl exec -n <csi-namespace> <csi-pod-name> -c <csi-container> -- \\
     timeout 5 bash -c 'cat < /dev/null > /dev/tcp/<mon-ip>/6789' && echo "Reachable" || echo "Unreachable"
   ```

   If `nc` is available in the container, you can also run:

   ```bash
   kubectl exec -n <csi-namespace> <csi-pod-name> -c <csi-container> -- nc -zv <mon-ip> 6789
   ```

1. **Verify Ceph cluster health and monitor quorum** from the Rook
   toolbox pod or a Ceph admin node (`ceph -s`).

## 5. Helper Tools

The repository includes a Python helper script at
`troubleshooting/tools/tracevol.py` to trace Kubernetes PVCs/PVs to their
corresponding Ceph RBD images or CephFS subvolumes.
