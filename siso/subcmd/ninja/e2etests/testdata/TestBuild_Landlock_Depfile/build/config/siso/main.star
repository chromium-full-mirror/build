# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

load("@builtin//encoding.star", "json")
load("@builtin//struct.star", "module")

def init(ctx):
    return module(
        "config",
        step_config = json.encode({
            "sandbox": {
                "backend": "landlock",
                "default_readable_dirs": "/bin:/lib:/lib64:/usr/bin:/usr/lib:/usr/lib32:/usr/lib64",
                "default_writable_dirs": "/dev:/proc",
            },
        }),
        filegroups = {},
        handlers = {},
    )
