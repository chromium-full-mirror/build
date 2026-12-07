// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"strings"

	"go.chromium.org/build/siso/sync/shardmap"
)

type symtab struct {
	// Map of string => string, where both key and value are the same.
	m shardmap.Map[string, string]
}

func (s *symtab) Lookup(v string) (string, bool) {
	return s.m.Load(v)
}

func (s *symtab) Intern(v string) string {
	if vv, ok := s.m.Load(v); ok {
		return vv
	}
	v = strings.Clone(v)
	vv, _ := s.m.LoadOrStore(v, v)
	return vv
}

// InternSlice returns a copy of list with its strings interned, except
// strings longer than maxLen, which it returns as they are.
func (s *symtab) InternSlice(list []string, maxLen int) []string {
	ret := make([]string, 0, len(list))
	for _, v := range list {
		if len(v) > maxLen {
			ret = append(ret, v)
			continue
		}
		vv, ok := s.m.Load(v)
		if ok {
			ret = append(ret, vv)
			continue
		}
		// Make a copy of the string.
		// In case string is substring of large string, if it is used as
		// intern value, the large string would be kept in memory.
		// https://github.com/golang/go/issues/40200
		v = strings.Clone(v)
		vv, _ = s.m.LoadOrStore(v, v)
		ret = append(ret, vv)
	}
	return ret
}
