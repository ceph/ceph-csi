# v3.17 Pending Release Notes

## Breaking changes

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

## NOTE
