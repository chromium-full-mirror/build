# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

import os
import sys


def main():
  mode = sys.argv[1]
  if mode == "mkdir":
    out_dir = sys.argv[2]
    os.makedirs(out_dir, exist_ok=True)
    with open(os.path.join(out_dir, "a.txt"), "w") as f:
      f.write("a\n")
    return 0
  if mode == "consume":
    out_file, depfile, dep = sys.argv[2], sys.argv[3], sys.argv[4]
    with open(out_file, "w") as f:
      f.write("out\n")
    with open(depfile, "w") as f:
      f.write(f"{out_file}: {dep}\n")
    return 0
  return 1


if __name__ == "__main__":
  sys.exit(main())
