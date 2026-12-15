# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

load("@builtin//encoding.star", "json")
load("@builtin//struct.star", "module")

def init(ctx):
    return module(
        "config",
        step_config = json.encode({
            "rules": [
                {
                    "name": "starlark_restat_content",
                    "action": "starlark_restat_content",
                    "restat_content": True,
                },
                {
                    "name": "starlark_restat",
                    "action": "starlark_restat",
                    "restat": True,
                    "restat_content": False,
                },
            ],
        }),
        filegroups = {},
        handlers = {},
    )
