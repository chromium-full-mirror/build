# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

import os
import sys
import time

lockdir, suffix, name, dur, out = (
  sys.argv[1],
  sys.argv[2],
  sys.argv[3],
  float(sys.argv[4]),
  sys.argv[5],
)
os.makedirs(lockdir, exist_ok=True)
marker = os.path.join(lockdir, name + suffix)
with open(marker, "w") as f:
  f.write("1")
max_seen = 0
for _ in range(5):
  active = len([x for x in os.listdir(lockdir) if x.endswith(suffix)])
  if active > max_seen:
    max_seen = active
  time.sleep(dur / 5.0)
os.remove(marker)
with open(out, "w") as f:
  f.write(str(max_seen))
