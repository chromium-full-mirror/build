# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

import argparse
import os
import sys


def main():
  parser = argparse.ArgumentParser()
  parser.add_argument("--output", action="append", required=True)
  parser.add_argument("--symlink", required=True)
  parser.add_argument("inputs", nargs="*")
  options = parser.parse_args()

  data = ""
  for inp in options.inputs:
    with open(inp) as f:
      data += f.read()
  for out in options.output:
    with open(out, "w") as f:
      f.write(data)
  if os.path.lexists(options.symlink):
    os.remove(options.symlink)
  os.symlink("a.out", options.symlink)
  return 0


if __name__ == "__main__":
  sys.exit(main())
