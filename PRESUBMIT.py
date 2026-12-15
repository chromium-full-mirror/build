# Copyright 2025 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.
"""Top-level presubmit script for build.

See http://dev.chromium.org/developers/how-tos/depottools/presubmit-scripts for
details on the presubmit API built into gcl.
"""

PRESUBMIT_VERSION = "2.0.0"
USE_PYTHON3 = True

THIRD_PARTY_DIRS = [
  "siso/third_party",
]

# Go version used on presubmit bots, which every go.mod must also require.
GO_VERSION = "1.27.5"

# Repository-relative go.mod path -> Go version, for modules that must differ
# from GO_VERSION. Each entry should have a comment explaining why.
GO_VERSION_EXCEPTIONS = {
  # "example/go.mod": "1.26.0",  # b/XXXXXXXXX: reason
}


def CheckChange(input_api, output_api):
  # Default source file filter doesn't include Go.
  # e.g. CheckChangeHasNoTabs would conflict since gofmt enforces tabs.
  def source_file_filter_incl_go(path):
    return input_api.FilterSourceFile(
      path,
      files_to_check=list(input_api.DEFAULT_FILES_TO_CHECK) + [r".+\.go$"],
      files_to_skip=[r".*pb[^/]*\.go$"]
      + [rf"{d}/.*" for d in THIRD_PARTY_DIRS],
    )

  results = []
  results += input_api.canned_checks.CheckDoNotSubmit(input_api, output_api)
  results += input_api.canned_checks.CheckChangeHasNoTabs(input_api, output_api)
  results += input_api.canned_checks.CheckPatchFormatted(
    input_api, output_api, check_clang_format=False
  )
  results += input_api.canned_checks.CheckChangeHasNoStrayWhitespace(
    input_api, output_api, source_file_filter=source_file_filter_incl_go
  )
  results += input_api.canned_checks.CheckInclusiveLanguage(
    input_api, output_api
  )
  results += input_api.canned_checks.CheckLicense(
    input_api, output_api, source_file_filter=source_file_filter_incl_go
  )

  return results


def _GoModFiles(input_api):
  """Returns sorted repository-relative paths of first-party go.mod files."""
  paths = input_api.subprocess.check_output(
    ["git", "ls-files", "--", ":(glob)**/go.mod"],
    cwd=input_api.change.RepositoryRoot(),
    text=True,
  ).splitlines()
  return sorted(
    path
    for path in paths
    if not any(path.startswith(d + "/") for d in THIRD_PARTY_DIRS)
  )


def CheckGoVersionsConsistent(input_api, output_api):
  # Check every go.mod rather than only affected ones, since the most likely
  # mistake is forgetting to update a module that the change doesn't touch.
  root = input_api.change.RepositoryRoot()
  directive_re = input_api.re.compile(
    r"^\s*(go|toolchain)\s+(\S+)", input_api.re.MULTILINE
  )
  errors = []
  for path in _GoModFiles(input_api):
    want = GO_VERSION_EXCEPTIONS.get(path, GO_VERSION)
    with open(input_api.os_path.join(root, path), encoding="utf-8") as f:
      content = f.read()
    for directive, got in directive_re.findall(content):
      if directive == "toolchain":
        got = got.removeprefix("go")
      if got != want:
        errors.append(f"{path}: {directive} {got} (want {want})")
  if not errors:
    return []
  return [
    output_api.PresubmitError(
      "go.mod Go versions must match GO_VERSION in PRESUBMIT.py, or be "
      "listed in GO_VERSION_EXCEPTIONS.",
      items=errors,
    )
  ]


# Changes to these files can change golangci-lint results for code they don't
# touch (e.g. a Go version bump enables new modernize analyzers), so they make
# golangci-lint run on every Go module instead of only on affected dirs.
FULL_GO_LINT_TRIGGERS = [
  r"PRESUBMIT\.py$",  # GO_VERSION and golangci-lint CIPD versions are pinned here.
  r"\.golangci\.yml$",
  r"(.+/)?go\.mod$",
]

# Changes to these files can change infra/goanalyzers results for code they
# don't touch (e.g. a stricter rule), so they make the check run on every Go
# module instead of only on affected dirs. The analyzers are purely syntactic,
# so go.mod and .golangci.yml changes don't affect them.
FULL_GO_ANALYZERS_TRIGGERS = [
  r"PRESUBMIT\.py$",  # Decides which files the check runs on.
  r"infra/goanalyzers/",
]

# Analyzers in infra/goanalyzers to run, as `go vet` flags.
GO_ANALYZERS = [
  "-rawstring",
  "-subtestnames",
]

# Go modules that can only be vetted on Linux, so the infra/goanalyzers check
# skips them elsewhere. runmc is entirely `//go:build linux`, and siso-tap needs
# libseccomp via cgo, which CheckGoChanges only fetches on Linux.
LINUX_ONLY_GO_MODULES = [
  "runmc",
  "siso-tap",
]


LIBSECCOMP_ENSURE = "siso-tap/libseccomp.ensure"
LIBSECCOMP_VERSIONS = "siso-tap/libseccomp.versions"


def CheckCipdManifests(input_api, output_api):
  affected = input_api.AffectedFiles(
    include_deletes=True,
    file_filter=lambda f: (
      f.UnixLocalPath() in (LIBSECCOMP_ENSURE, LIBSECCOMP_VERSIONS)
    ),
  )
  if not affected:
    return []
  ensure_path = input_api.os_path.join(
    input_api.change.RepositoryRoot(), "siso-tap", "libseccomp.ensure"
  )
  if not input_api.os_path.exists(ensure_path):
    return [output_api.PresubmitError(f"Missing {LIBSECCOMP_ENSURE}.")]
  return input_api.RunTests(
    [
      input_api.canned_checks.CheckCIPDManifest(
        input_api, output_api, path=ensure_path
      )
    ]
  )


def CheckGoChanges(input_api, output_api):
  def file_filter(path):
    return input_api.FilterSourceFile(
      path,
      files_to_check=[
        r".*\.go$",
        r"^siso-tap/libseccomp\.(ensure|versions)$",
      ],
      files_to_skip=THIRD_PARTY_DIRS + [r".*\.pb\.go$", r".*\.gen\.go$"],
    )

  def full_lint_trigger_filter(path):
    return input_api.FilterSourceFile(
      path,
      files_to_check=FULL_GO_LINT_TRIGGERS,
      files_to_skip=THIRD_PARTY_DIRS,
    )

  def full_analyzers_trigger_filter(path):
    return input_api.FilterSourceFile(
      path,
      files_to_check=FULL_GO_ANALYZERS_TRIGGERS,
      files_to_skip=THIRD_PARTY_DIRS,
    )

  affected_files = sorted(
    [
      # TODO(b/430465030): Fix this.
      # pylint: disable=unnecessary-comprehension
      f
      for f in input_api.AffectedFiles(
        include_deletes=False, file_filter=file_filter
      )
    ],
    key=lambda source: source.AbsoluteLocalPath(),
  )
  full_lint_triggers = sorted(
    f.LocalPath()
    for f in input_api.AffectedFiles(file_filter=full_lint_trigger_filter)
  )
  full_analyzers_triggers = sorted(
    f.LocalPath()
    for f in input_api.AffectedFiles(file_filter=full_analyzers_trigger_filter)
  )
  if (
    not affected_files
    and not full_lint_triggers
    and not full_analyzers_triggers
  ):
    return []

  results = []

  # Fetch dependencies from CIPD.
  # This is done in this script because we don't use gclient to manage Go
  # dependencies.
  # golangci-lint should always be fetched to ensure errors are consistent
  # between local developer machines and presubmit bots.
  cipd_root = input_api.os_path.join(
    input_api.change.RepositoryRoot(), ".cipd_bin"
  )
  ensure_file_content = (
    "infra/3pp/tools/golangci-lint/${platform} version:3@2.14.0.chromium.1\n"
  )
  go = "go"
  golangci_lint = input_api.os_path.join(cipd_root, "golangci-lint")
  env = input_api.environ.copy()
  if input_api.is_committing and input_api.gerrit:
    # Go is only needed on presubmit bots.
    # This is because we use go.mod to manage the expected Go version on local
    # developer machines, and expect Go to be available on $PATH.
    ensure_file_content += (
      f"infra/3pp/tools/go/${{platform}} version:3@{GO_VERSION}\n"
    )
    go = input_api.os_path.join(cipd_root, "bin", "go")
    env["PATH"] = input_api.os_path.join(cipd_root, "bin") + ":" + env["PATH"]
  seccomp_ensure = None
  if input_api.platform.startswith("linux"):
    seccomp_ensure = input_api.os_path.join(
      input_api.change.RepositoryRoot(), "siso-tap", "libseccomp.ensure"
    )
    if not input_api.os_path.exists(seccomp_ensure):
      return [output_api.PresubmitError(f"Missing {LIBSECCOMP_ENSURE}.")]
  input_api.subprocess.check_call(
    [
      "cipd",
      "ensure",
      "-log-level",
      "warning",
      "-root",
      str(cipd_root),
      "-ensure-file",
      "-",
    ],
    stdin=ensure_file_content.encode("utf-8"),
    cwd=input_api.change.RepositoryRoot(),
  )
  if seccomp_ensure:
    seccomp_root = input_api.os_path.join(
      input_api.change.RepositoryRoot(), ".cipd_libseccomp"
    )
    input_api.subprocess.check_call(
      [
        "cipd",
        "ensure",
        "-log-level",
        "warning",
        "-root",
        str(seccomp_root),
        "-ensure-file",
        str(seccomp_ensure),
      ],
      cwd=input_api.change.RepositoryRoot(),
    )
    seccomp_include = input_api.os_path.join(seccomp_root, "include")
    seccomp_lib = input_api.os_path.join(seccomp_root, "lib")
    seccomp_pkgconfig = input_api.os_path.join(seccomp_lib, "pkgconfig")
    env["CGO_ENABLED"] = "1"
    env["CGO_CFLAGS"] = f"-I{seccomp_include}"
    env["CGO_LDFLAGS"] = f"-L{seccomp_lib} -lseccomp"
    env["PKG_CONFIG_PATH"] = seccomp_pkgconfig + (
      ":" + env["PKG_CONFIG_PATH"] if "PKG_CONFIG_PATH" in env else ""
    )

  # Make sure Go is available on $PATH.
  try:
    input_api.subprocess.check_call(
      [go, "version"],
      stdout=input_api.subprocess.PIPE,
      stderr=input_api.subprocess.PIPE,
    )
  except input_api.subprocess.CalledProcessError as e:
    return [
      output_api.PresubmitPromptOrNotify(
        f"go isn't available on your $PATH: {e}"
      )
    ]

  if input_api.is_committing:
    error_type = output_api.PresubmitError
  else:
    error_type = output_api.PresubmitPromptWarning

  tests = []

  # Build custom AST vettool and run on affected directories by default,
  # otherwise all modules.
  analyzers_dir = input_api.os_path.join(
    input_api.change.RepositoryRoot(), "infra", "goanalyzers"
  )
  if not full_analyzers_triggers:
    vet_dirs = {
      input_api.os_path.dirname(f.LocalPath()) for f in affected_files
    }
  else:
    vet_dirs = {
      input_api.os_path.dirname(path) for path in _GoModFiles(input_api)
    }
    results.append(
      output_api.PresubmitNotifyResult(
        "Running infra/goanalyzers on all Go modules because files affecting "
        "the check changed.",
        items=full_analyzers_triggers,
      )
    )
  if not input_api.platform.startswith("linux"):
    skipped = sorted(
      d
      for d in vet_dirs
      if any(d == m or d.startswith(m + "/") for m in LINUX_ONLY_GO_MODULES)
    )
    if skipped:
      vet_dirs.difference_update(skipped)
      results.append(
        output_api.PresubmitNotifyResult(
          "Skipping infra/goanalyzers on Linux-only Go modules; presubmit "
          "bots will check them.",
          items=skipped,
        )
      )
  if input_api.os_path.exists(analyzers_dir) and vet_dirs:
    vettool_bin = input_api.os_path.join(analyzers_dir, "goanalyzers")
    try:
      input_api.subprocess.check_call(
        [go, "build", "-o", vettool_bin, "."],
        cwd=analyzers_dir,
        stdout=input_api.subprocess.PIPE,
        stderr=input_api.subprocess.PIPE,
      )
      for vet_dir in sorted(vet_dirs):
        kwargs = {
          "cwd": input_api.os_path.join(
            input_api.change.RepositoryRoot(), vet_dir
          )
        }
        if env:
          kwargs["env"] = env
        tests.append(
          input_api.Command(
            name=f"Check infra/goanalyzers via go vet on {vet_dir}",
            cmd=[
              go,
              "vet",
              f"-vettool={vettool_bin}",
              *GO_ANALYZERS,
              "./...",
            ],
            kwargs=kwargs,
            message=error_type,
          )
        )
    except input_api.subprocess.CalledProcessError as e:
      results.append(
        output_api.PresubmitPromptOrNotify(
          f"Failed to build infra/goanalyzers vettool: {e}"
        )
      )

  # Run `golangci-lint` on only changed folders by default, otherwise all modules.
  if not full_lint_triggers:
    lint_dirs = sorted(
      {input_api.os_path.dirname(f.LocalPath()) for f in affected_files}
    )
    lint_pattern = "."
  else:
    lint_dirs = [
      input_api.os_path.dirname(path) for path in _GoModFiles(input_api)
    ]
    lint_pattern = "./..."
    results.append(
      output_api.PresubmitNotifyResult(
        "Running golangci-lint on all Go modules because lint-affecting "
        "files changed.",
        items=full_lint_triggers,
      )
    )
  for lint_dir in lint_dirs:
    kwargs = {
      "cwd": input_api.os_path.join(input_api.change.RepositoryRoot(), lint_dir)
    }
    if env:
      kwargs["env"] = env
    # e.g. "siso/subcmd/ninja" or "siso/...".
    pretty = input_api.os_path.normpath(
      input_api.os_path.join(lint_dir, lint_pattern)
    )
    tests.append(
      input_api.Command(
        name=f"Check golangci-lint on {pretty}",
        cmd=[
          golangci_lint,
          "run",
          "--timeout=15m",
          "--allow-parallel-runners",
          lint_pattern,
        ],
        kwargs=kwargs,
        message=error_type,
      )
    )
  return results + input_api.RunTests(tests)


def CheckPythonChanges(input_api, output_api):
  files_to_skip = list(input_api.DEFAULT_FILES_TO_SKIP)
  files_to_skip += [rf"{d}/.*" for d in THIRD_PARTY_DIRS]
  return input_api.RunTests(
    input_api.canned_checks.GetRuff(
      input_api,
      output_api,
      files_to_skip=files_to_skip,
    )
  )
