# Metrics

- [Metrics](#metrics)
   - [Liveness](#liveness)
   - [Profiling](#profiling)

## Liveness

CSI deploys a sidecar container that is responsible for collecting metrics.

Liveness metrics are intended to be collected by prometheus but can be accessed
through a GET request to a specific pod ip.

for example
`curl -X get http://[pod ip]:[liveness-port][liveness-path] 2>/dev/null | grep csi`

the expected output should be

```bash
curl -X GET http://10.109.65.142:8080/metrics 2>/dev/null | grep csi
# HELP csi_liveness Liveness Probe
# TYPE csi_liveness gauge
csi_liveness 1
```

Prometheus can be deployed through the prometheus operator described [here](https://coreos.com/operators/prometheus/docs/latest/user-guides/getting-started.html).
The [service-monitor](../deploy/service-monitor.yaml) will tell prometheus how
to pull metrics out of CSI.

Each CSI pod has a service to expose the endpoint to prometheus. By default, rbd
pods run on port 8080 and cephfs 8081.
These can be changed if desired or if multiple ceph clusters are deployed more
ports will be used for additional CSI pods.

Note: You may need to open the ports used in your firewall depending on how your
cluster has set up.

## Profiling

Ceph-CSI has built-in support for
[Golang profiling](https://go.dev/blog/pprof). Profiling is mainly useful for
debugging problems like high CPU usage, memory leaks and goroutine leaks.

Profiling is disabled by default and can be enabled with the
`--enableprofiling` command line option. The deployment manifests in `deploy/`
pass `--enableprofiling=false` for the containers that set the option, and it
needs to be changed to `true` for the container that needs debugging, for
example in `deploy/rbd/kubernetes/csi-rbdplugin-provisioner.yaml`:

```yaml
args:
  - "--nodeid=$(NODE_ID)"
  - "--type=rbd"
  - "--controllerserver=true"
  - "--enableprofiling=true"
```

On clusters where Ceph-CSI is deployed by the
[Ceph-CSI Operator](https://github.com/ceph/ceph-csi-operator), the option is
set through the `containerExtraArgs` of the `nodePlugin` or
`controllerPlugin` in the `Driver` custom resource instead:

```yaml
apiVersion: csi.ceph.io/v1
kind: Driver
metadata:
  name: rbd.csi.ceph.com
spec:
  controllerPlugin:
    containerExtraArgs:
      csi-rbdplugin:
        - "--enableprofiling=true"
```

Passing `--enableprofiling` starts the HTTP server of the Ceph-CSI container,
which serves both the `/metrics` endpoint and the profiling endpoints on the
`--metricsport` port (8080 by default).

Note: profiles contain details about the internals of the process, like
function names, memory addresses and command line arguments. Enabling
profiling in production should be done with care, and preferably only while
debugging a particular problem.

### Fetching profiles

The profiles are available under
[`/debug/pprof/`](https://pkg.go.dev/net/http/pprof), a list of all endpoints
is returned when requesting `/debug/pprof/` itself. The commonly used
endpoints are:

| Endpoint                       | Profile                                                        |
| ------------------------------ | -------------------------------------------------------------- |
| `/debug/pprof/profile`         | CPU profile, accepts `?seconds=N` for the duration (default 30) |
| `/debug/pprof/heap`            | Memory allocations of objects that are still in use, accepts `?gc=1` to run GC first |
| `/debug/pprof/allocs`          | Sample of all memory allocations made since the process started |
| `/debug/pprof/goroutine`       | Stack traces of all goroutines                                 |
| `/debug/pprof/block`           | Not available                                                  |
| `/debug/pprof/mutex`           | Not available                                                  |
| `/debug/pprof/trace`           | Execution trace, accepts `?seconds=N` for the duration           |

Profiles of a Ceph-CSI Pod that runs in Kubernetes can be fetched by running
`curl` in a helper Pod and copying the output through `kubectl exec`. The HTTP
server binds to the IP address of the Pod (configured through the `POD_IP`
environment variable), so it can not be reached with `kubectl port-forward`,
which connects to `localhost` inside the Pod:

```bash
# find the Pod that needs debugging, and get its IP address
kubectl -n rook-ceph get pods -o wide

POD=csi-rbdplugin-provisioner-xxxxxxxxx-xxxxx
POD_IP=$(kubectl -n rook-ceph get pod "$POD" -o jsonpath='{.status.podIP}')

# start a helper Pod that can reach the Ceph-CSI container
kubectl run tmp-probe --restart=Never --image=curlimages/curl --command -- sleep 3600
kubectl wait --for=condition=Ready pod/tmp-probe --timeout=120s

# fetch a CPU profile (30 seconds) and save it on the local system
kubectl exec tmp-probe -- curl -sS "http://$POD_IP:8080/debug/pprof/profile?seconds=30" > cpu.pprof

go tool pprof cpu.pprof
```

Note: if NetworkPolicies restrict access to the Ceph-CSI Pods, the helper Pod
needs to be allowed to reach them.

`go tool pprof` opens an interactive session for the downloaded profile.
The `top` command lists the functions that consume the
most CPU time, `web` renders the profile as a call-graph (requires
[graphviz](https://graphviz.org/)). Passing `-http=localhost:8081` opens the
profile in a web browser instead, where a flame graph view is available.

The profiles contain the function names and line numbers of the running
Ceph-CSI revision, so they can be analysed without additional files. Passing
the `cephcsi` binary that was built from the same sources adds more details,
like the disassembly of the functions in the profile:

```bash
# build the binary from the same source revision, in a container that
# provides the required Ceph libraries and build tags
make containerized-build

go tool pprof _output/cephcsi cpu.pprof
```

The binary can also be copied from the container that runs in the Pod, so
that it matches the exact build. The Pods run several containers, so the
container needs to be selected with `-c`:

```bash
kubectl -n rook-ceph exec csi-rbdplugin-provisioner-xxxxxxxxx-xxxxx \
  -c csi-rbdplugin -- cat /usr/local/bin/cephcsi > cephcsi

go tool pprof cephcsi cpu.pprof
```

Or the container image can be downloaded and the binary extracted from it
with [podman](https://podman.io/), using the image and version that the
Ceph-CSI deployment runs:

```bash
podman pull quay.io/cephcsi/cephcsi:<version>
cid=$(podman create quay.io/cephcsi/cephcsi:<version>)
podman cp ${cid}:/usr/local/bin/cephcsi cephcsi
podman rm ${cid}
```

An execution trace can be inspected in a web browser with `go tool trace`:

```bash
kubectl exec tmp-probe -- curl -sS "http://$POD_IP:8080/debug/pprof/trace?seconds=10" > trace.out
go tool trace trace.out
```

### Debugging memory leaks

For suspected memory leaks, two heap profiles taken at different moments can
be compared. The `-base` option subtracts the sample values of the first
profile from the second, grouped by allocation stack, which shows the net
change in live memory between the two moments:

```bash
kubectl exec tmp-probe -- curl -sS "http://$POD_IP:8080/debug/pprof/heap" > heap1.pprof
# ... let the process run while the memory usage grows ...
kubectl exec tmp-probe -- curl -sS "http://$POD_IP:8080/debug/pprof/heap" > heap2.pprof

# analyse the difference between the two profiles
go tool pprof -base heap1.pprof heap2.pprof
```

Goroutine leaks can be found by dumping the stack traces of all goroutines
with `/debug/pprof/goroutine?debug=1`, goroutines stuck in the same call
stack are grouped and counted:

```bash
kubectl exec tmp-probe -- curl -sS "http://$POD_IP:8080/debug/pprof/goroutine?debug=1"
```

Once the debugging is done, remove the helper Pod again:

```bash
kubectl delete pod tmp-probe
```
