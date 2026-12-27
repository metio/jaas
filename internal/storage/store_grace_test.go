/*
 * SPDX-FileCopyrightText: The jaas Authors
 * SPDX-License-Identifier: 0BSD
 */

package storage

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// TestPlanPrune unit-tests the keep-set + grace decision both storage
// backends share. Tarball ages vary on purpose: they must not matter.
func TestPlanPrune(t *testing.T) {
	now := time.Date(2026, 6, 12, 12, 0, 0, 0, time.UTC)
	art := func(rev string, age time.Duration) pruneCandidate {
		return pruneCandidate{keepKey: rev + ".tar.gz", removeKey: "path/" + rev, mtime: now.Add(-age)}
	}
	markers := func(ages map[string]time.Duration) map[string]pruneCandidate {
		m := map[string]pruneCandidate{}
		for rev, age := range ages {
			m[rev+".tar.gz"] = pruneCandidate{keepKey: rev + ".tar.gz", removeKey: "marker/" + rev, mtime: now.Add(-age)}
		}
		return m
	}

	cases := []struct {
		name    string
		arts    []pruneCandidate
		markers map[string]time.Duration
		grace   time.Duration
		want    prunePlan // with "keep" as the only kept revision
	}{
		{
			name:    "kept tarball loses its marker",
			arts:    []pruneCandidate{art("keep", time.Hour)},
			markers: map[string]time.Duration{"keep": time.Hour},
			grace:   testGrace,
			want:    prunePlan{removeMarkers: []string{"marker/keep"}},
		},
		{
			name:    "grace=0 removes every other tarball and marker",
			arts:    []pruneCandidate{art("b", 0), art("a", 0), art("keep", time.Hour)},
			markers: map[string]time.Duration{"a": 0},
			want:    prunePlan{removeArtifacts: []string{"path/a", "path/b"}, removeMarkers: []string{"marker/a"}},
		},
		{
			name:    "elapsed window removes tarball and marker",
			arts:    []pruneCandidate{art("a", 0), art("keep", time.Hour)},
			markers: map[string]time.Duration{"a": testGrace},
			grace:   testGrace,
			want:    prunePlan{removeArtifacts: []string{"path/a"}, removeMarkers: []string{"marker/a"}},
		},
		{
			name:    "running window retains both",
			arts:    []pruneCandidate{art("a", time.Hour), art("keep", time.Hour)},
			markers: map[string]time.Duration{"a": testGrace - time.Nanosecond},
			grace:   testGrace,
		},
		{
			name:  "unmarked tarballs are marked, in key order",
			arts:  []pruneCandidate{art("b", time.Hour), art("keep", time.Minute), art("a", time.Hour)},
			grace: testGrace,
			want:  prunePlan{markEvicted: []string{"a.tar.gz", "b.tar.gz"}},
		},
		{
			name:    "marker without a tarball is removed",
			arts:    []pruneCandidate{art("keep", time.Hour)},
			markers: map[string]time.Duration{"a": 0},
			grace:   testGrace,
			want:    prunePlan{removeMarkers: []string{"marker/a"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := planPrune(tc.arts, markers(tc.markers), map[string]struct{}{"keep.tar.gz": {}}, now, tc.grace)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// touchMtime sets the on-disk mtime of <root>/<rel> to when.
func touchMtime(t *testing.T, root, rel string, when time.Time) {
	t.Helper()
	if err := os.Chtimes(filepath.Join(root, rel), when, when); err != nil {
		t.Fatalf("chtimes %s: %v", rel, err)
	}
}

const testGrace = 5 * time.Minute

// graceStore is a filesystem Store on a steppable clock, holding revisions of
// ns/n whose tarballs have chosen ages.
type graceStore struct {
	*Store
	t   *testing.T
	now time.Time
}

func newGraceStore(t *testing.T, ages map[string]time.Duration) *graceStore {
	t.Helper()
	g := &graceStore{Store: newTestStore(t), t: t, now: time.Date(2026, 6, 12, 12, 0, 0, 0, time.UTC)}
	g.SetNow(func() time.Time { return g.now })
	for rev, age := range ages {
		if _, err := g.Put(context.Background(), "ns", "n", rev, []FileEntry{{Path: "f", Content: []byte(rev)}}); err != nil {
			t.Fatalf("Put %s: %v", rev, err)
		}
		touchMtime(t, g.RootPath(), "ns/n/"+rev+".tar.gz", g.now.Add(-age))
	}
	return g
}

func (g *graceStore) prune(grace time.Duration, keep ...string) {
	g.t.Helper()
	if err := g.Prune(context.Background(), "ns", "n", keep, grace); err != nil {
		g.t.Fatalf("Prune(keep=%v, grace=%v): %v", keep, grace, err)
	}
}

// wantFiles asserts the exact content of the snippet's directory.
func (g *graceStore) wantFiles(when string, want ...string) {
	g.t.Helper()
	got, err := g.fs.ReadDirNames(filepath.Join("ns", "n"))
	if err != nil {
		g.t.Fatalf("list: %v", err)
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		g.t.Errorf("%s: files = %v, want %v", when, got, want)
	}
}

// The grace window starts when a revision leaves the keep-set, whatever the
// tarballs' own mtimes say.
func TestPrune_GraceStartsAtEviction(t *testing.T) {
	cases := []struct {
		name    string
		ages    map[string]time.Duration
		keep    []string
		evicted []string
	}{
		{
			name:    "oldest of several retained revisions",
			ages:    map[string]time.Duration{"a1": 60 * time.Minute, "a2": 40 * time.Minute, "a3": time.Minute},
			keep:    []string{"a3", "a2"},
			evicted: []string{"a1"},
		},
		{
			name:    "history lowered without a new render",
			ages:    map[string]time.Duration{"a": 60 * time.Minute, "b": 40 * time.Minute, "c": 20 * time.Minute},
			keep:    []string{"c"},
			evicted: []string{"a", "b"},
		},
		{
			name:    "orphan newer than every kept revision",
			ages:    map[string]time.Duration{"a": 60 * time.Minute, "f0": 30 * time.Minute},
			keep:    []string{"a"},
			evicted: []string{"f0"},
		},
		{
			name:    "equal mtimes",
			ages:    map[string]time.Duration{"a": 10 * time.Minute, "b": 10 * time.Minute},
			keep:    []string{"b"},
			evicted: []string{"a"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newGraceStore(t, tc.ages)
			var kept, all []string
			for _, rev := range tc.keep {
				kept = append(kept, rev+".tar.gz")
			}
			all = slices.Clone(kept)
			for _, rev := range tc.evicted {
				all = append(all, rev+".tar.gz", rev+".tar.gz.evicted")
			}

			g.prune(testGrace, tc.keep...)
			g.wantFiles("evicting pass", all...)

			g.now = g.now.Add(testGrace - time.Second)
			g.prune(testGrace, tc.keep...)
			g.wantFiles("just inside the window", all...)

			g.now = g.now.Add(time.Second)
			g.prune(testGrace, tc.keep...)
			g.wantFiles("window elapsed", kept...)
		})
	}
}

// grace=0 prunes unconditionally, including a revision whose window was
// running when the grace was disabled.
func TestPrune_GraceZeroIsEager(t *testing.T) {
	g := newGraceStore(t, map[string]time.Duration{"a1": 0, "a2": 0, "a3": 0})
	g.prune(testGrace, "a2", "a3")
	g.wantFiles("a1 evicted", "a1.tar.gz", "a1.tar.gz.evicted", "a2.tar.gz", "a3.tar.gz")
	g.prune(0, "a3")
	g.wantFiles("grace=0", "a3.tar.gz")
}

// The eviction time is on disk, so closing and reopening the Store inside the
// window neither shortens nor restarts it.
func TestPrune_GraceSurvivesRestart(t *testing.T) {
	g := newGraceStore(t, map[string]time.Duration{"a1": 10 * time.Minute, "a2": 2 * time.Minute})
	g.prune(testGrace, "a2")
	root := g.RootPath()
	_ = g.Close()

	reopened, err := New(root)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	g.Store = reopened
	g.SetNow(func() time.Time { return g.now })

	g.now = g.now.Add(testGrace - time.Second)
	g.prune(testGrace, "a2")
	g.wantFiles("inside the window after restart", "a1.tar.gz", "a1.tar.gz.evicted", "a2.tar.gz")
	g.now = g.now.Add(time.Second)
	g.prune(testGrace, "a2")
	g.wantFiles("window elapsed after restart", "a2.tar.gz")
}

// A revision that re-enters the keep-set starts a fresh window at its next
// eviction.
func TestPrune_ReentryClearsMarker(t *testing.T) {
	g := newGraceStore(t, map[string]time.Duration{"a": time.Hour, "b": time.Minute})
	g.prune(testGrace, "b")
	g.wantFiles("a evicted", "a.tar.gz", "a.tar.gz.evicted", "b.tar.gz")
	g.prune(testGrace, "a", "b")
	g.wantFiles("a kept again", "a.tar.gz", "b.tar.gz")

	g.now = g.now.Add(2 * testGrace)
	g.prune(testGrace, "b")
	g.wantFiles("a evicted again", "a.tar.gz", "a.tar.gz.evicted", "b.tar.gz")
}

func TestPrune_OrphanMarkerRemoved(t *testing.T) {
	g := newGraceStore(t, map[string]time.Duration{"a": 0, "b": 0})
	g.prune(testGrace, "b")
	if err := os.Remove(filepath.Join(g.RootPath(), "ns", "n", "a.tar.gz")); err != nil {
		t.Fatal(err)
	}
	g.prune(testGrace, "b")
	g.wantFiles("tarball gone", "b.tar.gz")
}

// A marker that cannot be written surfaces as an error, and its tarball is
// retained.
func TestPrune_MarkFailurePropagates(t *testing.T) {
	for _, stage := range []string{"create", "close"} {
		t.Run(stage, func(t *testing.T) {
			s, fs := newFaultyStore(t)
			boom := errors.New("ENOSPC")
			if stage == "create" {
				fs.createErr = boom
			} else {
				fs.wcloseErr = boom
			}
			fs.removeErr = errors.New("nothing may be removed")
			dir := filepath.Join("ns", "n")
			fs.dirEntries = map[string][]string{dir: {"a.tar.gz", "b.tar.gz"}}
			fs.infos = map[string]os.FileInfo{
				filepath.Join(dir, "a.tar.gz"): fakeFileInfo{name: "a.tar.gz"},
				filepath.Join(dir, "b.tar.gz"): fakeFileInfo{name: "b.tar.gz"},
			}
			if err := s.Prune(context.Background(), "ns", "n", []string{"b"}, testGrace); !errors.Is(err, boom) {
				t.Errorf("Prune = %v, want it to wrap %v", err, boom)
			}
		})
	}
}

func TestStore_HTTPHandler_DoesNotServeEvictedMarker(t *testing.T) {
	g := newGraceStore(t, map[string]time.Duration{"a": 0, "b": 0})
	g.prune(testGrace, "b")
	for path, want := range map[string]int{
		"/ns/n/a.tar.gz":         http.StatusOK,
		"/ns/n/a.tar.gz.evicted": http.StatusNotFound,
	} {
		rec := httptest.NewRecorder()
		g.HTTPHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, http.NoBody))
		if rec.Code != want {
			t.Errorf("GET %s = %d, want %d", path, rec.Code, want)
		}
	}
}

// TestPrune_Property_KeepSetAndGrace runs random publish-and-prune sequences
// against a model that records when each revision was first seen outside the
// keep-set. After every pass a kept revision is stored without a marker, and
// any other is stored with one exactly while its window runs.
func TestPrune_Property_KeepSetAndGrace(t *testing.T) {
	ctx := context.Background()
	revs := []string{"a", "b", "c", "d"}
	rapid.Check(t, func(t *rapid.T) {
		s := newRapidStore(t)
		now := time.Date(2026, 6, 12, 12, 0, 0, 0, time.UTC)
		s.SetNow(func() time.Time { return now })
		grace := rapid.SampledFrom([]time.Duration{0, testGrace}).Draw(t, "grace")

		stored := map[string]bool{}
		evictedAt := map[string]time.Time{}
		for range rapid.IntRange(1, 12).Draw(t, "passes") {
			now = now.Add(time.Duration(rapid.IntRange(0, 400).Draw(t, "stepSeconds")) * time.Second)
			keep := rapid.SliceOfNDistinct(rapid.SampledFrom(revs), 1, len(revs), rapid.ID[string]).Draw(t, "keep")
			for _, rev := range keep {
				if _, err := s.Put(ctx, "ns", "n", rev, []FileEntry{{Path: "f", Content: []byte(rev)}}); err != nil {
					t.Fatalf("Put %s: %v", rev, err)
				}
				stored[rev] = true
				delete(evictedAt, rev)
			}
			if err := s.Prune(ctx, "ns", "n", keep, grace); err != nil {
				t.Fatalf("Prune: %v", err)
			}

			var want []string
			for _, rev := range revs {
				if stored[rev] && !slices.Contains(keep, rev) {
					if _, ok := evictedAt[rev]; !ok {
						evictedAt[rev] = now
					}
					if now.Sub(evictedAt[rev]) >= grace {
						delete(stored, rev)
						delete(evictedAt, rev)
					}
				}
				if !stored[rev] {
					continue
				}
				want = append(want, rev+".tar.gz")
				if _, ok := evictedAt[rev]; ok {
					want = append(want, rev+".tar.gz.evicted")
				}
			}
			got, err := s.fs.ReadDirNames(filepath.Join("ns", "n"))
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("keep=%v: files = %v, want %v", keep, got, want)
			}
		}
	})
}
