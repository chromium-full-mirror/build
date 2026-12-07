# Kajiya and the Remote Execution API

This file lists what Kajiya implements of the Remote Execution API (REAPI) v2
and where it behaves differently from the spec. The spec is the vendored
`remote-apis/build/bazel/remote/execution/v2/remote_execution.proto`. When you
change how Kajiya handles a part of the API, update this file in the same
commit.

Kajiya follows Google's Remote Build Execution (RBE) service where the two
differ, because Chromium's build tools are built and tested against RBE. A
client that works with Kajiya should also work with RBE.

## Services

Kajiya serves these services on one gRPC port:

- `Capabilities`.
- `ContentAddressableStorage`, including `SplitBlob` and `SpliceBlob` (always
  served; `-enable_chunked_blobs` controls whether `GetCapabilities` advertises
  them). `GetChunkMapping` and `RegisterChunkMapping`, which replace them in
  REAPI v2.13, aren't implemented.
- `ByteStream`.
- `ActionCache`, unless Kajiya runs with `-cache=false`. It also implements
  `AddActionLookup` and `ListActions`, which aren't part of upstream REAPI.
- `Execution`, unless Kajiya runs with `-execution=false`.
- `google.longrunning.Operations`, with `GetOperation` only, unless Kajiya runs
  with `-execution=false`.

Kajiya doesn't implement the Remote Asset API.

## Capabilities

Kajiya advertises API version 2.0 as both the lowest and the highest version,
because RBE does. It still implements some later features, such as
`output_paths`, `digest_functions` and compressors. A client that checks the
version before using a feature won't use them.

The advertised digest functions come from `-digest_functions` (SHA-256 by
default). `supported_node_properties` is empty, as on RBE (see
[Node properties](#node-properties)). Priorities are advertised as the single
range `[0, 0]`.
`symlink_absolute_path_strategy` is `DISALLOWED`, as on RBE.

## Content-addressable storage

### GetTree fails on a missing directory

REAPI asks `GetTree` to return the part of the tree that is in the CAS and to
leave out the rest. Kajiya fails the call instead. It still returns
`NOT_FOUND` if the root is missing, as REAPI requires. If any other `Directory`
of the tree is missing, Kajiya sends nothing. It fails with
`FAILED_PRECONDITION` and a `MISSING` violation for each missing directory that
the present part of the tree refers to. The violations use the same subject
format as `Execute`.

There are two reasons for this:

- A partial tree looks like a complete one unless the client checks that every
  `DirectoryNode` it was sent is resolved. A client that doesn't check silently
  works with an incomplete tree.
- RBE fails in the same situation, so clients built against RBE expect an error.

Directories that a tree refers to more than once are sent once per reference.
`page_token` is the index of the next directory in the breadth-first order of
the tree.

### Other CAS behavior

- Kajiya never evicts blobs or action results while it runs. All instance names
  share one CAS and one action cache, and the instance name is ignored.
- `SplitBlob` and `SpliceBlob` are always served; `-enable_chunked_blobs` only
  controls whether `GetCapabilities` advertises them. `SplitBlob` returns only
  chunk lists registered with `SpliceBlob`, or `NOT_FOUND` as REAPI allows.
  The FastCDC and RepMaxCDC parameters that `-enable_chunked_blobs` advertises
  describe what clients should use; Kajiya never chunks a blob itself.
- `max_batch_total_size_bytes` is 10 MiB by default, as on RBE, and counts
  the uncompressed sizes that the digests claim. With
  `-max_batch_total_size_bytes=0`, which lifts the limit, a compressed
  `BatchUpdateBlobs` request can make Kajiya allocate about 32768 times its
  size before the digest check rejects it.
- `BatchReadBlobs` answers a client that accepts zstd with zstd only for blobs
  of 7 KiB and more, and with `IDENTITY` for smaller ones, as RBE does. Like
  RBE, it compresses a blob even if that makes it larger.
- `ByteStream.Write` can't resume an upload. A first `write_offset` above zero
  fails with `UNIMPLEMENTED`, and `QueryWriteStatus` reports either a complete
  blob or no progress.
- `-simulate_empty_cas` gives each client invocation (and, with
  `-simulate_isolated_cas`, each instance name) its own view of the CAS. Every
  blob but the empty one starts out missing in that view, until the client
  uploads it or receives an action result that refers to it, under the same
  digest function. This is a benchmark mode for measuring uploads: it applies
  to every CAS and ByteStream read and filters `ListActions` candidates through
  that view. `Execute` still reads inputs from the whole CAS, and
  `UpdateActionResult` still checks the action and referenced blobs against the
  whole CAS. In this mode, a compressed upload that another upload of the same
  blob overtakes ends early with the blob's size as `committed_size` instead of
  `-1`.

## Action cache

- `UpdateActionResult` requires the `Action` blob and every blob that the
  result refers to, including the files of output trees. If any are missing,
  it fails with `FAILED_PRECONDITION` and a `MISSING` violation for each, as
  `Execute` does. REAPI gives only a missing command or action as an example
  of that error.
- `UpdateActionResult` accepts inlined content (`stdout_raw`, `stderr_raw` and
  `OutputFile.contents`), which REAPI says clients shouldn't send. It stores
  the content in the CAS, fills in each missing digest, and caches and returns
  the result without the raw bytes. A digest that doesn't match its raw bytes
  fails with `INVALID_ARGUMENT`. RBE instead caches a result with only raw
  bytes as is, and never serves one with both raw bytes and their digest.
- `AddActionLookup` and `ListActions` keep up to 32 actions per lookup key,
  newest first.
- `-simulate_action_cache_misses` makes every `GetActionResult` and
  `ListActions` call miss, but `Execute` still answers from the action cache.
  This is a benchmark mode.

## Execution

### Results

- `Execute` caches only results with exit code 0, because a failure might be
  transient. It never caches a result whose action timed out.
- An action that exceeds its timeout completes with `DEADLINE_EXCEEDED` and the
  message "execution timeout exceeded", which Siso and RBE expect, together with
  the partial result. A locally run action without a timeout gets
  `-default_action_timeout`.
- Kajiya reports an output symlink with its stored target and never follows it.
  With REAPI 2.0 output fields, a symlink goes into `output_file_symlinks` or
  `output_directory_symlinks` depending on how it was declared, not on what it
  points to. An output symlink with an absolute target fails the action with
  `FAILED_PRECONDITION`, also inside an output directory.
- An output whose type doesn't match its declaration, or that is a special
  file, fails the action with `FAILED_PRECONDITION`. Kajiya then drops the
  whole result, including stdout and stderr.
- `virtual_execution_duration` is the wall time from the start of the action's
  timeout to the exit of its command. Kajiya enforces the timeout with the same
  clock. Unlike the span from `execution_start_timestamp` to
  `execution_completed_timestamp`, it leaves out the wait for a free CPU
  domain, container image fetch, mount setup, and program lookup. A result from
  an upstream server keeps the upstream's value, which RBE never sets.
- `-simulate_execution_time` answers an `Execute` cache hit only after the
  worker duration that the cached result records, and reports it with
  `cached_result` false. This is a benchmark mode.

### Input validation

Kajiya rejects an action with `INVALID_ARGUMENT` in these cases:

- A `Directory` reuses a name across its files, directories and symlinks.
- A name is `.` or `..`, or a name, symlink target or output path contains a
  NUL byte.
- On Windows, a node name contains `\` or `:`, a path uses a DOS reserved name,
  or a symlink target starts with `\` or has a volume name.
- The working directory or an output path isn't clean, such as `./src` or
  `a/../out`.
- An output path is `""`, which REAPI allows in `output_directories` to capture
  the whole working directory.

An unknown `output_directory_format` counts as `TREE_ONLY`.

### Program lookup

As REAPI v2.3 asks, Kajiya looks a first argument without a slash up in the
`PATH` of the `Command`, as the action sees its file system: the container
image or the host, with the input tree at its input root. Like `execvp`, it
resolves relative `PATH` entries against the working directory, where an empty
entry in a non-empty `PATH` names the working directory itself, and executes
the entry joined with the name so that a script started from a relative entry
gets a relative `$0`. An explicitly empty `PATH` (`PATH=""`) searches nothing.
RBE skips relative and empty entries. A `Command` without `PATH` is looked up
in `/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`, and under
nsjail also gets that `PATH` in its environment. On Windows, a bare name
without `/`, `\`, or `:` is resolved through the action's `PATH` and `PATHEXT`
(case-insensitive, falling back to the host environment and
`.com;.exe;.bat;.cmd`). A name that no entry holds as an executable file fails
the action with `INVALID_ARGUMENT`, as on RBE, but without RBE's result, which
repeats the error in stdout with exit code 0.

### Platform properties

Kajiya interprets only `container-image` and `InputRootAbsolutePath`, the
latter an RBE convention that defaults to `/mnt`. It ignores other platform
properties instead of rejecting them, although REAPI says a server should
reject properties it doesn't understand. When `Action.platform` is set, it
replaces `Command.platform` entirely.

### Node properties

Kajiya ignores the node properties of inputs, as RBE does. It stages a file as
0755 if it is executable and as 0644 otherwise, and a directory as 0755. It
also ignores `output_node_properties` and sets no node properties on the
outputs of the actions that it runs, although REAPI asks a server to reject a
property that it doesn't support with `INVALID_ARGUMENT`. In upstream proxy
mode, the upstream gets the client's `Command` unchanged, and the result keeps
the node properties that the upstream returns.

### Ignored request fields

Kajiya ignores `execution_policy`, `results_cache_policy` and the instance name
of `Execute` requests. Operations stay in memory until 15 minutes after they
finish. Kajiya can't cancel an operation, and an action keeps running when its
client disconnects.

### Upstream proxy mode

With `-upstream_proxy`, Kajiya forwards an `Execute` that it doesn't answer from
its own action cache to an upstream server such as RBE. The actions that
`-local_mnemonics` or `-local_platform_properties` select run locally instead.
Kajiya uploads the inputs from its own CAS, and downloads the outputs into its
CAS. A result from the upstream has `cached_result` false, even when the
upstream server answered from its cache.

## Known bugs

Kajiya differs from REAPI in these places without a reason:

- `BatchReadBlobs` fails the whole call when one digest is malformed, instead
  of reporting it in that blob's status.
- `ByteStream.Write` fails a compressed upload that decompresses to more than
  the digest's size with `INTERNAL` instead of `INVALID_ARGUMENT`.
- `UpdateActionResult` doesn't check that the `Command` blob exists.
- An action with `do_not_cache` is still looked up in the action cache.
- `ExecuteOperationMetadata` never carries `digest_function`, which REAPI
  requires for some digest functions, such as `GITSHA1`.
- A bad `container-image` value, or a failure to start the container, fails
  the action with `INTERNAL` instead of `INVALID_ARGUMENT` or
  `FAILED_PRECONDITION`.
- The OverlayFS, NestedOverlayFS and FuseFS sandboxes collect outputs from the
  overlay's upper layer. They leave out a declared output that is an unchanged
  input, and NestedOverlayFS leaves out an output directory that is also an
  input directory.
- Collecting an output directory moves its files into the CAS, so an output
  directory nested in another one comes out empty.
- `-enable_chunked_blobs` doesn't check its chunking parameters against the
  ranges that REAPI sets.
