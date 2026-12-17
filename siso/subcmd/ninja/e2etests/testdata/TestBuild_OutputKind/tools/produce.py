# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

# produce forcibly creates an output of a chosen kind (file, dir, or symlink)
# at --out, clearing whatever siso may have pre-created there first. It lets a
# test build declare an output of one kind while the command produces another,
# so siso's output-kind check can be exercised.

import argparse
import os
import shutil
import sys


def clear(path):
  if os.path.islink(path) or os.path.isfile(path):
    os.remove(path)
  elif os.path.isdir(path):
    shutil.rmtree(path)


def main():
  parser = argparse.ArgumentParser()
  parser.add_argument('--out', required=True)
  parser.add_argument('--kind', required=True)
  parser.add_argument('--target', default='target')
  options = parser.parse_args()

  clear(options.out)
  if options.kind == 'file':
    with open(options.out, 'w', newline='') as f:
      f.write('content\n')
  elif options.kind == 'dir':
    os.makedirs(options.out, exist_ok=True)
    with open(os.path.join(options.out, 'member'), 'w', newline='') as f:
      f.write('content\n')
  elif options.kind == 'symlink':
    os.symlink(options.target, options.out)
  else:
    print('unknown kind: %s' % options.kind, file=sys.stderr)
    return 1
  return 0


if __name__ == '__main__':
  sys.exit(main())
