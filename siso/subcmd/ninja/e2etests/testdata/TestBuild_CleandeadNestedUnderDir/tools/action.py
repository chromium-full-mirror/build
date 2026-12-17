# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

import os
import shutil
import sys


def main():
  mode = sys.argv[1]
  out = sys.argv[2]
  if mode == "mkpkg":
    if os.path.exists(out):
      shutil.rmtree(out)
    os.makedirs(out, exist_ok=True)
    with open(os.path.join(out, "base.txt"), "w") as f:
      f.write("base\n")
    return 0
  if mode == "writefile":
    os.makedirs(os.path.dirname(out), exist_ok=True)
    with open(out, "w") as f:
      f.write(sys.argv[3] + "\n")
    return 0
  return 1


if __name__ == "__main__":
  sys.exit(main())
