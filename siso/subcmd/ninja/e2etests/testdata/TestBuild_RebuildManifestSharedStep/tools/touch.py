# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

import sys


def main():
  for path in sys.argv[1:]:
    with open(path, "w"):
      pass
  return 0


if __name__ == "__main__":
  sys.exit(main())
