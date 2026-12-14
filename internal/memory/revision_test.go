package memory

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRegressionPendingSupersedes(t *testing.T) {
	s := NewStore(t.TempDir())
	a, e := s.Add(KindProjectFact, "original value", "a", 0, "normal", nil)
	if e != nil {
		t.Fatal(e)
	}
	b, e := s.Add(KindProjectFact, "new fact", "b", 0, "sensitive", []string{a.ID})
	if e != nil {
		t.Fatal(e)
	}
	old, e := s.Get(a.ID)
	if e != nil {
		t.Fatal(e)
	}
	active, e := s.Active()
	if e != nil {
		t.Fatal(e)
	}
	if len(active) != 1 || old.State != "active" {
		t.Errorf("old=%s new=%s active=%d", old.State, b.State, len(active))
	}
}

func TestRegressionSearchGrowth(t *testing.T) {
	s := NewStore(t.TempDir())
	a, err := s.Add(KindProjectFact, "value", "a", 0, "normal", nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := s.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var first os.FileInfo
	for i := 0; i < 100; i++ {
		results, err := s.Search("value", nil, 1)
		if err != nil || len(results) != 1 {
			t.Fatal(err)
		}
		info, err := os.Stat(filepath.Join(s.dir, "usage.json"))
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = info
		} else if !os.SameFile(first, info) || !info.ModTime().Equal(first.ModTime()) {
			t.Fatal("rewrote usage within one hour")
		}
	}
	if after, err := s.snapshot(); err != nil || after != snap {
		t.Fatal("lost immutable snapshot during queries", err)
	}
	t.Logf("100 hits, 1 usage publication, 0 content rewrites, %d bytes of entry data", snap.info.Size())
	end, err := s.Get(a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if end.Revision != a.Revision || end.LastUsedAt == nil {
		t.Errorf("100 searches, revision %d -> %d with identical content", a.Revision, end.Revision)
	}
}

func TestConfirmationPublishesAtomicReplacement(t *testing.T) {
	dir := t.TempDir()
	a, b := NewStore(dir), NewStore(dir)
	old, err := a.Add(KindDecision, "one", "source", .8, "normal", nil)
	if err != nil {
		t.Fatal(err)
	}
	next, err := a.Add(KindDecision, "two", "source", .8, "sensitive", []string{old.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.Confirm(next.ID, "confirm"); err != nil {
		t.Fatal(err)
	}
	entries, err := a.Active()
	if err != nil || len(entries) != 1 || entries[0].ID != next.ID {
		t.Fatalf("unexpected active entries %v %v", entries, err)
	}
	if _, err = b.Add(KindDecision, "other", "source", .8, "normal", []string{next.ID, "missing"}); err == nil {
		t.Fatal("accepted invalid replacement")
	}
	if got, _ := a.Get(next.ID); got.State != "active" {
		t.Fatal("failed replacement retired active memory")
	}
	results, err := a.Search("two", nil, 1)
	if err != nil || len(results) != 1 {
		t.Fatal(err)
	}
	if _, err = b.Remove(next.ID, "source", "removed"); err != nil {
		t.Fatal(err)
	}
	a.touch(results)
	if got, _ := a.Get(next.ID); got.State != "removed" {
		t.Fatal("late access resurrected old content")
	}
}

func TestConfirmRejectsStaleTargetAcrossStores(t *testing.T) {
	root := t.TempDir()
	a, b := NewStore(root), NewStore(root)
	original, err := a.Add(KindProjectFact, "initial", "test", .8, "normal", nil)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := a.Add(KindProjectFact, "pending", "test", .8, "sensitive", []string{original.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.Replace(original.ID, KindProjectFact, "updated", "other", .8, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Confirm(pending.ID, "test"); err == nil {
		t.Fatal("confirmed over changed target")
	}
	got, err := a.Active()
	if err != nil || len(got) != 1 || got[0].Content != "updated" {
		t.Fatal(got, err)
	}
}

func TestMemorySearchAndRemoveNeverReinstateContent(t *testing.T) {
	root := t.TempDir()
	a, b := NewStore(root), NewStore(root)
	original, err := a.Add(KindProjectFact, "example", "test", .8, "normal", nil)
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		for i := 0; i < 50; i++ {
			if _, err := a.Search("example", nil, 1); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	<-started
	if _, err = b.Remove(original.ID, "test", "removed"); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	got, err := a.Get(original.ID)
	if err != nil || got.State != "removed" || got.Revision != 2 {
		t.Fatal(got, err)
	}
}

func TestRejectedMemoryWritesLeaveNoDirectory(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "memory"))
	_, a := s.Add(KindLesson, "token=redacted", "", 0, "", nil)
	_, b := s.Replace("missing", "", "secret=redacted", "", 0, nil)
	_, c := s.Confirm("missing", "")
	_, d := s.Remove("missing", "", "")
	if _, err := os.Stat(s.dir); !os.IsNotExist(err) || a == nil || b == nil || c == nil || d == nil {
		t.Fatal(err, a, b, c, d)
	}
}
func TestRecallWithAdvisoryFailuresAndBlankLines(t *testing.T) {
	s := NewStore(t.TempDir())
	a, err := s.Add(KindLesson, "blue sky", "", 0, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Add(KindLesson, "orange tree", "", 0, "", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(s.EntriesPath())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(s.EntriesPath(), append(data, ' ', '\t', '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	hits, err := s.Search("", nil, 3)
	if err != nil || len(hits) != 2 || hits[0].Entry.LastUsedAt == hits[1].Entry.LastUsedAt {
		t.Fatal(hits, err)
	}
	if _, err = s.Remove(a.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if used, err := s.loadUsage(); err != nil || len(used) != 1 || !used[a.ID].IsZero() {
		t.Fatal(used, err)
	}
	if err = os.Remove(filepath.Join(s.dir, "index.json")); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(s.dir, "usage.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, hits, err := s.Recall("orange", nil, 1); err != nil || len(hits) != 1 {
		t.Fatal(hits, err)
	}
	if _, err = s.Compact(); err == nil {
		t.Fatal("explicit maintenance ignored corruption")
	}
	lock, err := s.writer()
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if hits, err := s.Search("", nil, 1); err != nil || len(hits) != 1 {
		t.Fatal(hits, err)
	}
}
