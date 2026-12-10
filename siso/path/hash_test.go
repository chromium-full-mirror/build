// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package path

import "testing"

func TestHashName(t *testing.T) {
	for _, name := range []string{"", "a", "foo.h", "long_filename_with_many_characters_0123456789.cc"} {
		s := HashName(name)
		b := HashNameBytes([]byte(name))
		if s == 0 {
			t.Errorf("HashName(%q) = 0; want non-zero", name)
		}
		if s != b {
			t.Errorf("HashName(%q) = %#x != HashNameBytes = %#x", name, s, b)
		}
	}
}
