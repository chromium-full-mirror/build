# 🔥 鍛冶屋 (Kajiya)

Kajiya is an RBE-compatible REAPI backend implementation used as a testing
server during development of Chromium's new build tooling. It is not meant
for production use, but can be very useful for local testing of any remote
execution related code.

## How to use

```shell
$ go build && ./kajiya

# Build Bazel using kajiya as the backend.
$ bazel build --remote_executor=grpc://localhost:50051 //src:bazel

# Build Chromium with autoninja and Siso using kajiya as the backend.
$ gn gen out/default --args="use_remoteexec=true"
$ autoninja -C out/default -j $(nproc) \
    -reapi_address=localhost:50051 -reapi_insecure -reapi_keep_exec_stream \
    chrome
```

## Features

[SPEC.md](SPEC.md) lists the parts of REAPI that Kajiya implements and where
it differs from the spec.

Kajiya can act as an REAPI remote cache and/or remote executor. By default, both
services are provided, but you can also run an executor without a cache, or a
cache without an executor:

```shell
# Remote execution without caching
$ ./kajiya -cache=false

# Remote caching without execution (clients must upload action results)
$ ./kajiya -execution=false
```

Kajiya runs at most `-local_jobs` actions locally at once, also in
upstream proxy mode (see below). By default, that is one per physical CPU core
that Kajiya may run on, at most the `GOMAXPROCS` that Kajiya starts with: on a
host with SMT, two actions on one core would compete for its execution units.
Where Kajiya can't read the CPU topology, such as on platforms other than
Linux, the default is that `GOMAXPROCS`.

Kajiya then caps its own `GOMAXPROCS` at 64, because its own work doesn't need
more parallelism and the Go runtime's overhead grows with `GOMAXPROCS`.
`-gomaxprocs` sets another value. Neither changes the action concurrency. The
`GOMAXPROCS` environment variable also bypasses the cap, but it sets the
`GOMAXPROCS` that Kajiya starts with, so it also bounds the default action
concurrency.

## NUMA-aware local execution

On Linux, Kajiya runs each local action on the CPUs of one NUMA node by
default. It splits the local executor's concurrency cap into slots, which it
distributes among the nodes in proportion to the number of CPUs of each node
that Kajiya may run on. An action waits for a free slot, and then its sandbox
starts on the CPUs of the slot's node.

The whole sandbox process tree, nsjail included, inherits that CPU mask; the
rest of Kajiya runs unrestricted. Kajiya sets no memory policy: the default
policy allocates memory on the node of the CPU that first touches it, which
keeps an action's memory on its node while that node has free memory.

If Kajiya can't read the host's NUMA topology, it warns and runs local
actions without NUMA scheduling, unless `-action_numa_scheduling=true` was
set explicitly, which makes it fail to start instead.

To disable NUMA-aware action scheduling:

```sh
./kajiya -action_numa_scheduling=false
```

## Per-action cgroup telemetry

On Linux, Kajiya runs each local action in a cgroup v2 subgroup of its own if
it may create cgroups with the `cpu`, `io`, `memory`, and `pids` controllers.
If Kajiya's cgroup is named `supervisor`, as systemd's
`DelegateSubgroup=supervisor` names it, Kajiya enables these controllers in the
parent cgroup, which the service manager delegated, and creates its subgroups
there. Otherwise, it creates them under the nearest ancestor of its cgroup that
enables the controllers for its children and in which it may create cgroups. It
never goes above the nearest cgroup named `*.service` or `*.scope` that
contains its own, because subgroups outside a unit's cgroup would escape the
unit's resource limits. Without such an ancestor, actions run in Kajiya's
cgroup without telemetry, as they do in a service or scope unit that delegates
no subgroup to Kajiya. If the
kernel lacks `memory.peak` (before Linux 5.19), `pids.peak` (before 6.1), or
pressure stall information, actions also run without telemetry, and Kajiya logs
why when it starts.

Kajiya reuses idle subgroups instead of creating one per action, and reports
the increase of the cumulative counters during each action. Before each action,
it resets `memory.peak` to the subgroup's current usage, which includes page
cache that earlier actions left charged to the subgroup. Kernels before 6.12
can't reset it, so there Kajiya removes each subgroup after its action. The
kernel can't reset `pids.peak`, so the telemetry of an action in a reused
subgroup marks it as cumulative. The block I/O counters count buffered writes
only when the kernel writes them back, which is often after the action that
wrote them, so an action's write counters can include the writeback of earlier
actions in the same subgroup. Kajiya kills processes that outlive the action's
process, and removes their subgroup.

Kajiya removes its subgroups when it shuts down. If a Kajiya process exits
without shutting down, such as when it is killed, its subgroups stay behind.
The next Kajiya process in the same PID namespace that creates subgroups in the
same cgroup removes them, except those in which processes still run.

Each `ActionResult` carries the subgroup's CPU time, peak memory usage and task
count, block I/O, and pressure stall times as auxiliary metadata.

## Running as a systemd service

A systemd system service can delegate the cgroup controllers for per-action
telemetry to Kajiya. `DelegateSubgroup=supervisor` runs Kajiya in a child
cgroup of the service's cgroup, which leaves the service's cgroup free for the
action subgroups. It needs systemd 254 or later:

```ini
[Service]
User=builder
Delegate=cpu io memory pids
DelegateSubgroup=supervisor
```

## Privileges

Kajiya needs no capabilities. With the `fuse` sandbox strategy, it mounts its
CAS filesystem through the setuid `fusermount3` helper, which fails if Kajiya
runs with `no_new_privs`. A systemd service that runs Kajiya must thus not set
`NoNewPrivileges=` or any setting that implies it, such as `DynamicUser=`. The
kernel accepts a seccomp filter only from a process that has `no_new_privs` or
`CAP_SYS_ADMIN`, and the user's service manager lacks `CAP_SYS_ADMIN`. In a
user service, settings that make systemd install a seccomp filter, such as
`SystemCallFilter=`, `RestrictAddressFamilies=`, `RestrictSUIDSGID=`, or
`LockPersonality=`, thus imply `no_new_privs` too.

Don't grant Kajiya `CAP_SYS_ADMIN` instead. Kajiya would then call `mount(2)`
itself, which only saves starting the helper once, and an ambient capability
would pass on to the processes that Kajiya starts outside of nsjail.

Actions get no capabilities from Kajiya. nsjail runs each action in a new user
namespace, and as Kajiya passes neither `--keep_caps` nor `--cap`, nsjail
clears the action's inheritable, permitted, effective, and ambient capability
sets and sets `no_new_privs` before the action's command starts.

## Network emulation

As part of evaluating the performance of remote execution, it's important
to check how the system behaves in different network conditions. For example,
if your remote execution backend were hosted in a US cloud region, then you
could use these parameters to simulate real user conditions:

- User is in same region: ~15ms latency
- User is in Tokyo: ~200ms latency

On Linux, we can use `tc-netem` to emulate such conditions when testing on
`localhost`. Please note that it will affect all traffic on localhost, not
just the remote execution one, so remember to remove it again after your
benchmark.

```shell
# Parameters
bandwidth="1000mbit"
latency="200ms"
jitter="50ms"
correlation="25%"

# Enable network emulation on localhost
sudo tc qdisc add dev lo root netem \
  delay ${latency} ${jitter} ${correlation} \
  rate ${bandwidth}

# Remove network emulation
sudo tc qdisc del dev lo root

# Check current status
tc -s qdisc ls dev lo
```

## RBE proxy mode

With `-upstream_proxy`, Kajiya forwards Execute requests to an upstream REAPI
service, such as Google RBE, instead of running actions locally. The CAS and
the action cache stay local. Kajiya uploads the inputs the upstream is
missing, downloads every output into its local CAS, and serves later requests
for the same action from its local action cache without contacting the
upstream. It remembers which blobs the upstream has, so inputs it has seen
before cost no FindMissingBlobs call, and re-uploads blobs that the upstream
has evicted.

```shell
$ luci-auth login -scopes "https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/userinfo.email"
$ ./kajiya -upstream_proxy \
    -upstream_reapi=remotebuildexecution.googleapis.com:443 \
    -upstream_instance=projects/rbe-chromium-untrusted/instances/default_instance
```

- `-upstream_reapi` is the upstream endpoint. It defaults to Google RBE.
- `-upstream_instance` is the upstream instance name. It defaults to
  Chromium's untrusted RBE instance.
- `-upstream_insecure` connects without TLS and credentials, for example to a
  second Kajiya on a trusted network. Otherwise Kajiya authenticates with
  OAuth2 tokens from `luci-auth`, which must be on `PATH` and logged in with
  the scopes above.

At startup, Kajiya fails if it can't reach the upstream or if the upstream
supports none of the configured digest functions for both its cache and
execution. Actions under the other configured functions run too: Kajiya
forwards them translated to the first configured function that the upstream
supports, and translates their results back. The local execution flags
`-sandbox`, `-allow_host_fs`, `-allow_network`, `-trace_inputs`,
`-action_numa_scheduling`, `-default_action_timeout` and `-local_jobs`
apply only to the actions that Kajiya runs locally, as described next.
Without `-local_mnemonics` or `-local_platform_properties`, Kajiya ignores
them.

To run some actions in its local sandbox instead of forwarding them, such as
large links whose inputs it already has, pass `-local_mnemonics` with a
comma-separated list of action mnemonics, such as `CppLink`, or
`-local_platform_properties` with a list of `name=value` platform properties.
An action runs locally if the client's `RequestMetadata` names one of the
mnemonics, or if its platform has one of the properties. `-local_jobs`
caps how many of these actions run at once, with the same default as without
`-upstream_proxy`. Forwarded actions have no such cap.

### Testing

To run the tests, and optionally the live test against RBE:

```shell
$ go test ./execution/upstreamexec/...

# Run the live RBE test against a real upstream REAPI service. The test is
# skipped unless KAJIYA_TEST_RBE=1 explicitly enables it, and it needs an
# active luci-auth session for credentials.
$ luci-auth login -scopes "https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/userinfo.email"
$ env \
    KAJIYA_TEST_RBE=1 \
    KAJIYA_TEST_RBE_ENDPOINT=remotebuildexecution.googleapis.com:443 \
    KAJIYA_TEST_RBE_INSTANCE=projects/rbe-chromium-untrusted/instances/default_instance \
    KAJIYA_TEST_RBE_CONTAINER_IMAGE=docker://gcr.io/chops-public-images-prod/rbe/siso-chromium/linux:latest \
    go test -run TestExecuteOnRBE ./execution/upstreamexec/
```
