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
barrier = int(sys.argv[6]) if len(sys.argv) > 6 else 0

os.makedirs(lockdir, exist_ok=True)
marker = os.path.join(lockdir, name + suffix)
with open(marker, "w") as f:
  f.write("1")

max_seen = 0
try:
  if barrier > 1:
    deadline = time.monotonic() + dur
    while True:
      active = sum(1 for x in os.listdir(lockdir) if x.endswith(suffix))
      if active > max_seen:
        max_seen = active
      if max_seen >= barrier or time.monotonic() >= deadline:
        break
      time.sleep(0.01)
    if max_seen >= barrier:
      seen_suffix = suffix + ".seen"
      seen_marker = os.path.join(lockdir, name + seen_suffix)
      with open(seen_marker, "w") as f:
        f.write("1")
      seen_deadline = time.monotonic() + dur
      while True:
        seen = sum(1 for x in os.listdir(lockdir) if x.endswith(seen_suffix))
        if seen >= barrier or time.monotonic() >= seen_deadline:
          break
        time.sleep(0.01)
  else:
    for _ in range(5):
      active = len([x for x in os.listdir(lockdir) if x.endswith(suffix)])
      if active > max_seen:
        max_seen = active
      time.sleep(dur / 5.0)
finally:
  os.remove(marker)

with open(out, "w") as f:
  f.write(str(max_seen))
