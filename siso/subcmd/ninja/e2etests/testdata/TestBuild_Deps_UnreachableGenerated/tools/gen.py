# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

import sys

with open(sys.argv[1], "w") as f:
  f.write("// generated\n")
  for include in sys.argv[2:]:
    f.write(f'#include "{include}"\n')
