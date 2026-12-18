// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package readmap

import (
	"fmt"
	"runtime"
	"runtime/metrics"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"go.chromium.org/build/siso/sync/shardmap"
)

// mapAPI is the common interface implemented by *Map and *ShardedMap for
// shared test suites.
type mapAPI[K comparable, V any] interface {
	Load(K) (V, bool)
	Store(K, V)
	LoadOrStore(K, V) (V, bool)
	Delete(K)
	Update(K, func(V, bool) (V, bool)) V
	Clear()
}

func runBasicTests(t *testing.T, newMap func() mapAPI[string, int]) {
	t.Helper()
	m := newMap()

	// Empty map loads and deletes are safe no-ops.
	if _, ok := m.Load("a"); ok {
		t.Errorf("Load(a) on empty map: ok=true; want false")
	}
	m.Delete("missing")

	// LoadOrStore inserts on miss and preserves existing value on hit.
	if got, loaded := m.LoadOrStore("a", 1); got != 1 || loaded {
		t.Errorf("LoadOrStore(a, 1) = %d, %t; want 1, false", got, loaded)
	}
	if got, loaded := m.LoadOrStore("a", 2); got != 1 || !loaded {
		t.Errorf("LoadOrStore(a, 2) = %d, %t; want 1, true", got, loaded)
	}
	// Storing a zero value is distinguishable from absent.
	if got, loaded := m.LoadOrStore("zero", 0); got != 0 || loaded {
		t.Errorf("LoadOrStore(zero, 0) = %d, %t; want 0, false", got, loaded)
	}
	if got, ok := m.Load("zero"); got != 0 || !ok {
		t.Errorf("Load(zero) = %d, %t; want 0, true", got, ok)
	}

	// Store overwrites existing keys and inserts new ones.
	m.Store("a", 3)
	m.Store("b", 4)
	if got, ok := m.Load("a"); got != 3 || !ok {
		t.Errorf("Load(a) = %d, %t; want 3, true", got, ok)
	}
	if got, ok := m.Load("b"); got != 4 || !ok {
		t.Errorf("Load(b) = %d, %t; want 4, true", got, ok)
	}

	// Delete removes present keys, ignores repeated deletes, and leaves others.
	m.Delete("a")
	m.Delete("a")
	if _, ok := m.Load("a"); ok {
		t.Errorf("Load(a) after Delete: ok=true; want false")
	}
	if got, ok := m.Load("b"); got != 4 || !ok {
		t.Errorf("Load(b) after Delete(a) = %d, %t; want 4, true", got, ok)
	}

	// Tombstoned keys are treated as absent by Update and LoadOrStore.
	if got := m.Update("a", func(cur int, ok bool) (int, bool) {
		if ok || cur != 0 {
			t.Errorf("Update tombstoned key got (%d, %t); want (0, false)", cur, ok)
		}
		return 9, false
	}); got != 9 {
		t.Errorf("Update(a) no-store = %d; want 9", got)
	}
	if _, ok := m.Load("a"); ok {
		t.Errorf("Load(a) after Update(store=false): ok=true; want false")
	}
	if got, loaded := m.LoadOrStore("a", 5); got != 5 || loaded {
		t.Errorf("LoadOrStore(a, 5) after Delete = %d, %t; want 5, false", got, loaded)
	}

	// Update observes present values and updates when store is true.
	if got := m.Update("a", func(cur int, ok bool) (int, bool) {
		if !ok || cur != 5 {
			t.Errorf("Update existing key got (%d, %t); want (5, true)", cur, ok)
		}
		return cur + 10, true
	}); got != 15 {
		t.Errorf("Update(a) store = %d; want 15", got)
	}
	if got, ok := m.Load("a"); got != 15 || !ok {
		t.Errorf("Load(a) after Update = %d, %t; want 15, true", got, ok)
	}

	// Update on a missing key inserts when store is true.
	if got := m.Update("c", func(cur int, ok bool) (int, bool) {
		if ok || cur != 0 {
			t.Errorf("Update missing key got (%d, %t); want (0, false)", cur, ok)
		}
		return 7, true
	}); got != 7 {
		t.Errorf("Update(c) = %d; want 7", got)
	}
	if got, ok := m.Load("c"); got != 7 || !ok {
		t.Errorf("Load(c) = %d, %t; want 7, true", got, ok)
	}

	// Clear drops all entries and allows reuse.
	m.Clear()
	for _, k := range []string{"a", "b", "c", "zero"} {
		if _, ok := m.Load(k); ok {
			t.Errorf("Load(%s) after Clear: ok=true; want false", k)
		}
	}
	if got, loaded := m.LoadOrStore("a", 42); got != 42 || loaded {
		t.Errorf("LoadOrStore(a, 42) after Clear = %d, %t; want 42, false", got, loaded)
	}
}

func TestBasic(t *testing.T) {
	t.Run("Map", func(t *testing.T) {
		runBasicTests(t, func() mapAPI[string, int] { return new(Map[string, int]) })
	})
	t.Run("ShardedMap", func(t *testing.T) {
		runBasicTests(t, func() mapAPI[string, int] { return new(ShardedMap[string, int]) })
	})
}

// TestUpdatePanicUnlocks verifies that a panic inside Update's callback
// releases the write lock and leaves the map unchanged.
func TestUpdatePanicUnlocks(t *testing.T) {
	run := func(t *testing.T, m mapAPI[string, int]) {
		t.Helper()
		m.Store("a", 1)

		// Panic while updating an existing key leaves the old value intact.
		callPanic := func(key string) (panicked bool) {
			defer func() {
				if r := recover(); r != nil {
					panicked = true
				}
			}()
			m.Update(key, func(cur int, ok bool) (int, bool) {
				panic("boom")
			})
			return false
		}
		if !callPanic("a") {
			t.Fatalf("Update(a) did not panic")
		}
		if got, ok := m.Load("a"); !ok || got != 1 {
			t.Errorf("Load(a) after panic = %d, %t; want 1, true", got, ok)
		}

		// Panic while updating a missing key leaves it absent and unlocks mu.
		if !callPanic("missing") {
			t.Fatalf("Update(missing) did not panic")
		}
		if _, ok := m.Load("missing"); ok {
			t.Errorf("Load(missing) after panic: ok=true; want false")
		}

		// Subsequent writes must not deadlock.
		m.Store("a", 2)
		if got, ok := m.Load("a"); !ok || got != 2 {
			t.Errorf("Load(a) after Store = %d, %t; want 2, true", got, ok)
		}
	}
	t.Run("Map", func(t *testing.T) {
		run(t, new(Map[string, int]))
	})
	t.Run("ShardedMap", func(t *testing.T) {
		run(t, new(ShardedMap[string, int]))
	})
}

func TestMapEmptyFootprint(t *testing.T) {
	if got := unsafe.Sizeof(Map[string, int]{}); got > 48 {
		t.Errorf("unsafe.Sizeof(Map[string, int]{}) = %d; want <= 48", got)
	}
}

func runGrowthAndTombstoneTests(t *testing.T, newMap func() mapAPI[int, int], checkTableCap func(mapAPI[int, int]) int) {
	t.Helper()
	m := newMap()

	// Insert many keys across multiple rehashes and verify all remain readable.
	const n = 5000
	for i := range n {
		if _, loaded := m.LoadOrStore(i, i*3); loaded {
			t.Fatalf("LoadOrStore(%d) loaded=true; want false", i)
		}
	}
	for i := range n {
		if got, ok := m.Load(i); !ok || got != i*3 {
			t.Fatalf("Load(%d) = %d, %t; want %d, true", i, got, ok, i*3)
		}
	}

	// Delete most keys, verifying survivors remain reachable across tombstones.
	for i := 10; i < n; i++ {
		m.Delete(i)
	}
	for i := range 10 {
		if got, ok := m.Load(i); !ok || got != i*3 {
			t.Fatalf("survivor Load(%d) = %d, %t; want %d, true", i, got, ok, i*3)
		}
	}
	for i := 10; i < n; i++ {
		if _, ok := m.Load(i); ok {
			t.Fatalf("deleted Load(%d): ok=true; want false", i)
		}
	}

	// Churn distinct insert+delete pairs to trigger tombstone reclamation and
	// confirm the table stays bounded instead of growing without limit.
	for i := n; i < n+20000; i++ {
		m.Store(i, i)
		m.Delete(i)
	}
	if capSlots := checkTableCap(m); capSlots > 2048 {
		t.Errorf("total table slots after tombstone churn = %d; want <= 2048", capSlots)
	}
	for i := range 10 {
		if got, ok := m.Load(i); !ok || got != i*3 {
			t.Fatalf("survivor after churn Load(%d) = %d, %t; want %d, true", i, got, ok, i*3)
		}
	}
}

func TestGrowthAndTombstoneReclaim(t *testing.T) {
	t.Run("Map", func(t *testing.T) {
		runGrowthAndTombstoneTests(
			t,
			func() mapAPI[int, int] { return new(Map[int, int]) },
			func(api mapAPI[int, int]) int {
				m := api.(*Map[int, int])
				if tbl := m.table.Load(); tbl != nil {
					return len(tbl.slots)
				}
				return 0
			},
		)
	})
	t.Run("ShardedMap", func(t *testing.T) {
		runGrowthAndTombstoneTests(
			t,
			func() mapAPI[int, int] { return new(ShardedMap[int, int]) },
			func(api mapAPI[int, int]) int {
				m := api.(*ShardedMap[int, int])
				total := 0
				for i := range m.shards {
					if tbl := m.shards[i].m.table.Load(); tbl != nil {
						total += len(tbl.slots)
					}
				}
				return total
			},
		)
	})
}

func runLoadOrStoreOnceTest(t *testing.T, newMap func() mapAPI[string, int]) {
	t.Helper()
	m := newMap()
	const keys = 1000
	const goroutines = 16
	var stored [keys]atomic.Int32
	results := make([][keys]int, goroutines)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Go(func() {
			for i := range keys {
				v, loaded := m.LoadOrStore(strconv.Itoa(i), g)
				if !loaded {
					stored[i].Add(1)
				}
				results[g][i] = v
			}
		})
	}
	wg.Wait()
	for i := range keys {
		if n := stored[i].Load(); n != 1 {
			t.Errorf("key %d stored %d times; want 1", i, n)
		}
		want, ok := m.Load(strconv.Itoa(i))
		if !ok {
			t.Errorf("key %d missing after LoadOrStore", i)
			continue
		}
		for g := range goroutines {
			if results[g][i] != want {
				t.Errorf("goroutine %d got %d for key %d; want %d", g, results[g][i], i, want)
			}
		}
	}
}

func runConcurrentOpsTest(t *testing.T, keys int, newMap func() mapAPI[int, int]) {
	t.Helper()
	m := newMap()
	var wg sync.WaitGroup
	for g := range 12 {
		wg.Go(func() {
			for i := range 2000 {
				k := i % keys
				switch g % 6 {
				case 0:
					m.Store(k, k)
				case 1:
					m.LoadOrStore(k, k)
				case 2:
					m.Delete(k)
				case 3:
					got := m.Update(k, func(cur int, ok bool) (int, bool) {
						if ok && cur != k {
							t.Errorf("Update(%d) saw cur=%d; want %d", k, cur, k)
						}
						return k, !ok
					})
					if got != k {
						t.Errorf("Update(%d) = %d; want %d", k, got, k)
					}
				case 4:
					if i%250 == 0 {
						m.Clear()
					} else if v, ok := m.Load(k); ok && v != k {
						t.Errorf("Load(%d) = %d; want %d", k, v, k)
					}
				case 5:
					if v, ok := m.Load(k); ok && v != k {
						t.Errorf("Load(%d) = %d; want %d", k, v, k)
					}
				}
			}
		})
	}
	wg.Wait()
}

func TestConcurrent(t *testing.T) {
	t.Run("MapLoadOrStore", func(t *testing.T) {
		runLoadOrStoreOnceTest(t, func() mapAPI[string, int] { return new(Map[string, int]) })
	})
	t.Run("ShardedMapLoadOrStore", func(t *testing.T) {
		runLoadOrStoreOnceTest(t, func() mapAPI[string, int] { return new(ShardedMap[string, int]) })
	})
	t.Run("MapAllOps", func(t *testing.T) {
		runConcurrentOpsTest(t, 128, func() mapAPI[int, int] { return new(Map[int, int]) })
	})
	t.Run("ShardedMapAllOps", func(t *testing.T) {
		runConcurrentOpsTest(t, 1024, func() mapAPI[int, int] { return new(ShardedMap[int, int]) })
	})
	// Verify sub-word slab elements (sizeof(item[uint8, bool]) < 8) are race-free.
	t.Run("SmallItemSlabRace", func(t *testing.T) {
		var m Map[uint8, bool]
		var sm ShardedMap[uint8, bool]
		var wg sync.WaitGroup
		for g := range 8 {
			wg.Go(func() {
				for i := range 2000 {
					k := uint8(i)
					if g%2 == 0 {
						m.Store(k, true)
						sm.Store(k, true)
					} else {
						if v, ok := m.Load(k); ok && !v {
							t.Errorf("Map.Load(%d) = false; want true", k)
						}
						if v, ok := sm.Load(k); ok && !v {
							t.Errorf("ShardedMap.Load(%d) = false; want true", k)
						}
					}
				}
			})
		}
		wg.Wait()
	})
}

func TestAllocs(t *testing.T) {
	check := func(t *testing.T, m mapAPI[string, string]) {
		t.Helper()
		for i := range 200 {
			k := strconv.Itoa(i)
			m.Store(k, k)
		}
		hit := "42"
		miss := "missing"
		if n := testing.AllocsPerRun(100, func() {
			if v, ok := m.Load(hit); !ok || v != hit {
				t.Fatalf("Load(%s) = %q, %t", hit, v, ok)
			}
			if _, ok := m.Load(miss); ok {
				t.Fatalf("Load(%s) unexpectedly hit", miss)
			}
			if v, loaded := m.LoadOrStore(hit, hit); !loaded || v != hit {
				t.Fatalf("LoadOrStore(%s) = %q, %t", hit, v, loaded)
			}
		}); n != 0 {
			t.Errorf("Load (hit/miss) + LoadOrStore (hit): %v allocs; want 0", n)
		}
	}
	t.Run("Map", func(t *testing.T) {
		check(t, new(Map[string, string]))
	})
	t.Run("ShardedMap", func(t *testing.T) {
		check(t, new(ShardedMap[string, string]))
	})
}

func benchKeys(n int) []string {
	ks := make([]string, n)
	for i := range ks {
		ks[i] = fmt.Sprintf("out/soong/.intermediates/dir%d/file%d.o", i%1000, i)
	}
	return ks
}

// liveHeap returns the number of heap objects and scannable heap bytes kept
// alive by the value returned from f.
func liveHeap(f func() any) (objects, scanBytes float64) {
	read := func() (uint64, uint64) {
		s := []metrics.Sample{{Name: "/gc/heap/objects:objects"}, {Name: "/gc/scan/heap:bytes"}}
		metrics.Read(s)
		return s[0].Value.Uint64(), s[1].Value.Uint64()
	}
	runtime.GC()
	o0, b0 := read()
	v := f()
	runtime.GC()
	o1, b1 := read()
	runtime.KeepAlive(v)
	return float64(o1) - float64(o0), float64(b1) - float64(b0)
}

func BenchmarkLoadOrStoreLiveHeap(b *testing.B) {
	ks := benchKeys(100000)
	run := func(b *testing.B, fill func() any) {
		objects, scan := liveHeap(fill)
		b.ReportAllocs()
		for b.Loop() {
			fill()
		}
		b.ReportMetric(objects/float64(len(ks)), "objects/entry")
		b.ReportMetric(scan/float64(len(ks)), "scanB/entry")
	}
	b.Run("sync.Map", func(b *testing.B) {
		run(b, func() any {
			m := new(sync.Map)
			for _, k := range ks {
				m.LoadOrStore(k, k)
			}
			return m
		})
	})
	b.Run("shardmap.Map", func(b *testing.B) {
		run(b, func() any {
			m := new(shardmap.Map[string, string])
			for _, k := range ks {
				m.LoadOrStore(k, k)
			}
			return m
		})
	})
	b.Run("readmap.Map", func(b *testing.B) {
		run(b, func() any {
			m := new(Map[string, string])
			for _, k := range ks {
				m.LoadOrStore(k, k)
			}
			return m
		})
	})
	b.Run("readmap.ShardedMap", func(b *testing.B) {
		run(b, func() any {
			m := new(ShardedMap[string, string])
			for _, k := range ks {
				m.LoadOrStore(k, k)
			}
			return m
		})
	})
}

func BenchmarkLoadParallel(b *testing.B) {
	ks := benchKeys(100000)
	b.Run("sync.Map", func(b *testing.B) {
		var m sync.Map
		for _, k := range ks {
			m.Store(k, k)
		}
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0
			for pb.Next() {
				v, _ := m.Load(ks[i%len(ks)])
				_ = v.(string)
				i++
			}
		})
	})
	b.Run("shardmap.Map", func(b *testing.B) {
		var m shardmap.Map[string, string]
		for _, k := range ks {
			m.Store(k, k)
		}
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0
			for pb.Next() {
				m.Load(ks[i%len(ks)])
				i++
			}
		})
	})
	b.Run("readmap.Map", func(b *testing.B) {
		var m Map[string, string]
		for _, k := range ks {
			m.Store(k, k)
		}
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0
			for pb.Next() {
				m.Load(ks[i%len(ks)])
				i++
			}
		})
	})
	b.Run("readmap.ShardedMap", func(b *testing.B) {
		var m ShardedMap[string, string]
		for _, k := range ks {
			m.Store(k, k)
		}
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			i := 0
			for pb.Next() {
				m.Load(ks[i%len(ks)])
				i++
			}
		})
	})
}
