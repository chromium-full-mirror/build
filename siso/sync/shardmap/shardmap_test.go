// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package shardmap

import (
	"fmt"
	"runtime"
	"runtime/metrics"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

func TestMap(t *testing.T) {
	var m Map[string, int]
	if _, ok := m.Load("a"); ok {
		t.Errorf(`Load("a") on empty map: ok=true; want false`)
	}
	if got, loaded := m.LoadOrStore("a", 1); got != 1 || loaded {
		t.Errorf(`LoadOrStore("a", 1)=%d, %t; want 1, false`, got, loaded)
	}
	if got, loaded := m.LoadOrStore("a", 2); got != 1 || !loaded {
		t.Errorf(`LoadOrStore("a", 2)=%d, %t; want 1, true`, got, loaded)
	}
	m.Store("a", 3)
	if got, ok := m.Load("a"); got != 3 || !ok {
		t.Errorf(`Load("a")=%d, %t; want 3, true`, got, ok)
	}
	m.Store("b", 4)
	if got := m.Len(); got != 2 {
		t.Errorf("Len()=%d; want 2", got)
	}
}

// TestLoadOrStoreConcurrent checks that concurrent LoadOrStores of a key
// agree on a single value, and exactly one of them stores it.
func TestLoadOrStoreConcurrent(t *testing.T) {
	var m Map[string, int]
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
		want, _ := m.Load(strconv.Itoa(i))
		for g := range goroutines {
			if results[g][i] != want {
				t.Errorf("goroutine %d got %d for key %d; want %d", g, results[g][i], i, want)
			}
		}
	}
	if got := m.Len(); got != keys {
		t.Errorf("Len()=%d; want %d", got, keys)
	}
}

func TestStoreLoadConcurrent(t *testing.T) {
	var m Map[int, string]
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 1000 {
				k := i % 100
				if g%2 == 0 {
					m.Store(k, fmt.Sprint(k))
					continue
				}
				if v, ok := m.Load(k); ok && v != fmt.Sprint(k) {
					t.Errorf("Load(%d)=%q; want %q", k, v, fmt.Sprint(k))
				}
			}
		})
	}
	wg.Wait()
}

func TestAllocs(t *testing.T) {
	var m Map[string, string]
	for i := range 100 {
		k := strconv.Itoa(i)
		m.Store(k, k)
	}
	k := "42"
	if n := testing.AllocsPerRun(100, func() {
		m.Load(k)
		m.LoadOrStore(k, k)
	}); n != 0 {
		t.Errorf("Load and LoadOrStore of a present key: %v allocs; want 0", n)
	}
}

func keys(n int) []string {
	ks := make([]string, n)
	for i := range ks {
		ks[i] = fmt.Sprintf("out/soong/.intermediates/dir%d/file%d.o", i%1000, i)
	}
	return ks
}

// liveHeap returns the number of heap objects and of scannable heap
// bytes that the value returned by f keeps alive. Call it before other
// allocations of the benchmark: the runtime's count of small pointer-free
// objects lags when their spans are reused.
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

// BenchmarkLoadOrStore stores n distinct strings into a fresh map, like
// interning, and reports the heap objects and scannable bytes that the
// map keeps per entry.
func BenchmarkLoadOrStore(b *testing.B) {
	ks := keys(100000)
	b.Run("sync.Map", func(b *testing.B) {
		fill := func() any {
			m := new(sync.Map)
			for _, k := range ks {
				m.LoadOrStore(k, k)
			}
			return m
		}
		objects, scan := liveHeap(fill)
		b.ReportAllocs()
		for b.Loop() {
			fill()
		}
		b.ReportMetric(objects/float64(len(ks)), "objects/entry")
		b.ReportMetric(scan/float64(len(ks)), "scanB/entry")
	})
	b.Run("shardmap", func(b *testing.B) {
		fill := func() any {
			m := new(Map[string, string])
			for _, k := range ks {
				m.LoadOrStore(k, k)
			}
			return m
		}
		objects, scan := liveHeap(fill)
		b.ReportAllocs()
		for b.Loop() {
			fill()
		}
		b.ReportMetric(objects/float64(len(ks)), "objects/entry")
		b.ReportMetric(scan/float64(len(ks)), "scanB/entry")
	})
}

// BenchmarkInternParallel interns keys from many goroutines like symtab
// does: Load, and LoadOrStore on a miss. One in missEvery operations
// interns a key not seen before, whose insert blocks the readers of its
// shard.
func BenchmarkInternParallel(b *testing.B) {
	hot := keys(100000)
	freshKeys := func(n int) []string {
		ks := make([]string, n)
		for i := range ks {
			ks[i] = fmt.Sprintf("out/gen/new%d/file%d.h", i%1000, i)
		}
		return ks
	}
	for _, missEvery := range []int{4, 16, 64} {
		b.Run(fmt.Sprintf("miss1in%d/sync.Map", missEvery), func(b *testing.B) {
			fresh := freshKeys(b.N/missEvery + 1)
			var m sync.Map
			for _, k := range hot {
				m.Store(k, k)
			}
			var next atomic.Int64
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := 0
				for pb.Next() {
					k := hot[i%len(hot)]
					if i%missEvery == 0 {
						k = fresh[int(next.Add(1)-1)%len(fresh)]
					}
					if _, ok := m.Load(k); !ok {
						m.LoadOrStore(k, k)
					}
					i++
				}
			})
		})
		b.Run(fmt.Sprintf("miss1in%d/shardmap", missEvery), func(b *testing.B) {
			fresh := freshKeys(b.N/missEvery + 1)
			var m Map[string, string]
			for _, k := range hot {
				m.Store(k, k)
			}
			var next atomic.Int64
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := 0
				for pb.Next() {
					k := hot[i%len(hot)]
					if i%missEvery == 0 {
						k = fresh[int(next.Add(1)-1)%len(fresh)]
					}
					if _, ok := m.Load(k); !ok {
						m.LoadOrStore(k, k)
					}
					i++
				}
			})
		})
	}
}

// BenchmarkLoadParallel loads present keys from many goroutines.
func BenchmarkLoadParallel(b *testing.B) {
	ks := keys(100000)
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
	b.Run("shardmap", func(b *testing.B) {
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
}
