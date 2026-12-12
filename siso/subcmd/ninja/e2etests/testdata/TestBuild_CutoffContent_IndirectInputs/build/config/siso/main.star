# Copyright 2026 The Chromium Authors
# Use of this source code is governed by a BSD-style license that can be
# found in the LICENSE file.

load("@builtin//encoding.star", "json")
load("@builtin//struct.star", "module")

def init(ctx):
    return module(
        "config",
        step_config = json.encode({
            "platforms": {
                "default": {
                    "OSFamily": "Linux",
                },
            },
            "rules": [
                {
                    "name": "action",
                    "action": "action",
                    "remote": True,
                    "platform_ref": "default",
                },
                {
                    "name": "action_reads_c",
                    "action": "action_reads_c",
                    "indirect_inputs": {
                        "includes": ["*.out"],
                    },
                    "remote": True,
                    "platform_ref": "default",
                },
            ],
        }),
        filegroups = {},
        handlers = {},
    )
