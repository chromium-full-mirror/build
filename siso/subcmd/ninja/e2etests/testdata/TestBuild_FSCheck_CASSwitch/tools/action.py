# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

import argparse
import sys


def main():
  parser = argparse.ArgumentParser()
  parser.add_argument("-o", "--output", required=True)
  parser.add_argument("inputs", nargs="+")
  options = parser.parse_args()

  parts = []
  for path in options.inputs:
    with open(path, "rb") as f:
      parts.append(f.read())
  with open(options.output, "wb") as f:
    f.write(b"+".join(parts))
  return 0


if __name__ == "__main__":
  sys.exit(main())
