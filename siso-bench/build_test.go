// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSisoModuleDir(t *testing.T) {
	writeFiles := func(t *testing.T, files map[string]string) string {
		t.Helper()
		dir := t.TempDir()
		for name, content := range files {
			path := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}

	subdirCheckout := writeFiles(t, map[string]string{
		"siso/go.mod": "module go.chromium.org/build/siso\n",
	})
	rootCheckout := writeFiles(t, map[string]string{
		// Also check that comments are ignored.
		"go.mod": "module\tgo.chromium.org/build/siso // comment\n",
	})
	quotedCheckout := writeFiles(t, map[string]string{
		"go.mod": "module \"go.chromium.org/build/siso\"\n",
	})
	otherCheckout := writeFiles(t, map[string]string{
		"go.mod": "module example.com/other\n",
	})
	emptyCheckout := t.TempDir()

	for _, tc := range []struct {
		name    string
		dir     string
		prefix  string
		want    string
		wantErr bool
	}{
		{name: "repo_root_with_siso_subdir", dir: subdirCheckout, prefix: ".", want: "siso"},
		{name: "siso_subdir", dir: filepath.Join(subdirCheckout, "siso"), prefix: "siso", want: "siso"},
		{name: "module_at_repo_root", dir: rootCheckout, prefix: ".", want: "."},
		{name: "quoted_module_path", dir: quotedCheckout, prefix: ".", want: "."},
		{name: "other_module", dir: otherCheckout, prefix: ".", wantErr: true},
		{name: "no_go_mod", dir: emptyCheckout, prefix: ".", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sisoModuleDir(tc.dir, tc.prefix)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("sisoModuleDir(%q, %q)=%q; want error", tc.dir, tc.prefix, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("sisoModuleDir(%q, %q): %v", tc.dir, tc.prefix, err)
			}
			if got != tc.want {
				t.Errorf("sisoModuleDir(%q, %q)=%q; want %q", tc.dir, tc.prefix, got, tc.want)
			}
		})
	}
}
