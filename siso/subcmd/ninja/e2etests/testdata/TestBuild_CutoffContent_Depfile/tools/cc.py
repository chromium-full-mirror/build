# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

import argparse
import os
import sys


def main():
  parser = argparse.ArgumentParser()
  parser.add_argument("-o", required=True)
  parser.add_argument("-MF", required=True)
  parser.add_argument("-c", required=True)
  options = parser.parse_args()

  obj = ""
  deps = [options.c]
  with open(options.c) as f:
    for line in f:
      if line.startswith('#include "'):
        header = line.removeprefix('#include "').strip().removesuffix('"')
        deps.append(os.path.join(os.path.dirname(options.c), header))
        continue
      obj += line

  with open(options.o, "w") as f:
    f.write(obj)
  with open(options.MF, "w") as f:
    f.write(f"{options.o}: {' '.join(deps)}\n")
  return 0


if __name__ == "__main__":
  sys.exit(main())
