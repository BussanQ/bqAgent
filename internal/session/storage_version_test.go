package session

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRegressionFullRetention(t *testing.T) {
	root := t.TempDir()
	full := NewStore(root, Options{TranscriptMode: TranscriptModeFull})
	s, e := full.Create(CreateOptions{Chat: true})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.RecordMessages(map[string]any{"role": "user", "content": "old"}, map[string]any{"role": "user", "content": "recent"}); e != nil {
		t.Fatal(e)
	}
	if e = s.SaveWorkingMessages([]map[string]any{{"role": "user", "content": "recent"}}); e != nil {
		t.Fatal(e)
	}
	if e = s.MarkCompleted(); e != nil {
		t.Fatal(e)
	}
	old := time.Now().Add(-time.Minute)
	if e = os.Chtimes(s.MessagesPath(), old, old); e != nil {
		t.Fatal(e)
	}
	if es := NewStore(root).MaintainExistingSessions(); len(es) > 0 {
		t.Fatal(es)
	}
	ms, e := s.LoadMessages()
	if e != nil {
		t.Fatal(e)
	}
	if len(ms) != 2 {
		t.Errorf("full history after compact startup: %v", ms)
	}
}

func TestLegacyDualFileRetentionAndWriterGate(t *testing.T) {
	store := NewStore(t.TempDir())
	s, err := store.Create(CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.meta.StorageVersion = 0
	s.meta.TranscriptMode = ""
	if err = s.persistMeta(); err != nil {
		t.Fatal(err)
	}
	raw := "{\"role\":\"user\",\"content\":\"original\"}\n"
	if err = os.WriteFile(s.MessagesPath(), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if err = writeMessagesJSONL(s.WorkingMessagesPath(), []map[string]any{{"role": "assistant", "content": "summary"}}); err != nil {
		t.Fatal(err)
	}
	if errs := store.MaintainExistingSessions(); len(errs) > 0 {
		t.Fatal(errs)
	}
	fresh, release, err := store.OpenForWrite(s.ID())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if fresh.TranscriptMode() != TranscriptModeFull {
		t.Fatal("legacy mode not protected")
	}
	if _, _, err = fresh.LoadResumableMessages(); err != nil {
		t.Fatal(err)
	}
	if err = fresh.SaveWorkingMessages([]map[string]any{{"role": "assistant", "content": "next"}}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(s.MessagesPath()); err != nil || string(data) != raw {
		t.Fatalf("changed raw %s %v", data, err)
	}
	if errs := store.MaintainExistingSessions(); len(errs) > 0 {
		t.Fatal(errs)
	}
	if _, _, err := store.OpenForWrite(s.ID()); err != ErrContextBusy {
		t.Fatalf("second writer %v", err)
	}
}

func TestExplicitCompactionVerifiesBackupAndProtectsNewWrites(t *testing.T) {
	for _, scenario := range []string{"restore", "corrupt", "later", "interrupted", "invalid snapshot"} {
		t.Run(scenario, func(t *testing.T) {
			store := NewStore(t.TempDir(), Options{TranscriptMode: TranscriptModeFull})
			s, err := store.Create(CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			rows := []map[string]any{{"role": "user", "content": "old"}, {"role": "assistant", "content": "recent"}}
			if err = s.RecordMessages(rows...); err != nil {
				t.Fatal(err)
			}
			if err = s.SaveWorkingMessages(rows[1:]); err != nil {
				t.Fatal(err)
			}
			digest, err := fileDigest(s.MessagesPath())
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "invalid snapshot" {
				if err = os.WriteFile(s.WorkingMessagesPath(), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
				if _, err = store.CompactSession(s.ID()); err == nil {
					t.Fatal("corrupt snapshot accepted")
				}
				if got, _ := fileDigest(s.MessagesPath()); got != digest {
					t.Fatal("journal altered")
				}
				return
			}
			dir, err := store.CompactSession(s.ID())
			if err != nil {
				t.Fatal(err)
			}
			compact, err := store.Open(s.ID())
			if err != nil || compact.TranscriptMode() != TranscriptModeCompact {
				t.Fatalf("%v %v", compact, err)
			}
			if got, err := compact.LoadMessages(); err != nil || len(got) != 1 {
				t.Fatalf("%v %v", got, err)
			}
			switch scenario {
			case "later":
				if err = compact.RecordMessage(rows[0]); err != nil {
					t.Fatal(err)
				}
			case "corrupt":
				if err = os.WriteFile(filepath.Join(dir, digest+".jsonl"), []byte("bad"), 0600); err != nil {
					t.Fatal(err)
				}
			case "interrupted":
				compact.meta.TranscriptMode = TranscriptModeFull
				if err = compact.persistMeta(); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := fileDigest(s.MessagesPath())
			err = store.RestoreFullSession(s.ID())
			if scenario == "later" || scenario == "corrupt" {
				if err == nil {
					t.Fatal("unsafe recovery")
				}
				if got, _ := fileDigest(s.MessagesPath()); got != before {
					t.Fatal("unsafe restore modified journal")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			restored, err := store.Open(s.ID())
			if err != nil || restored.TranscriptMode() != TranscriptModeFull {
				t.Fatalf("%v %v", restored, err)
			}
			if got, _ := fileDigest(restored.MessagesPath()); got != digest {
				t.Fatal("restore digest mismatch")
			}
			if ms, working, err := restored.LoadResumableMessages(); err != nil || !working || len(ms) != 1 {
				t.Fatalf("%v %v %v", ms, working, err)
			}
		})
	}
}

func TestHistoryReadDoesNotRepairWritersPartialTail(t *testing.T) {
	store := NewStore(t.TempDir())
	s, err := store.Create(CreateOptions{Chat: true})
	if err != nil {
		t.Fatal(err)
	}
	before := "{\"role\":\"user\",\"content\":\"hello\"}\n{\"role\":\"assistant\",\"content\":\"part"
	if err := os.WriteFile(s.MessagesPath(), []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.LoadMessages(); err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if rows, offsets, err := s.LoadIndexedMessages(); err != nil || len(rows) != 1 || len(offsets) != 1 || offsets[0] != 0 {
		t.Fatal(rows, offsets, err)
	}
	if got, err := os.ReadFile(s.MessagesPath()); err != nil || string(got) != before {
		t.Fatal("reader changed a pending write", err)
	}
	writer, release, err := store.OpenForWrite(s.ID())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if rows, _, err := writer.LoadResumableMessages(); err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	backups, err := filepath.Glob(s.MessagesPath() + ".incomplete-*")
	if err != nil || len(backups) != 1 {
		t.Fatal("missing writer recovery", err)
	}
	if got, err := os.ReadFile(backups[0]); err != nil || string(got) != before {
		t.Fatal("original not preserved", err)
	}
}

func TestMigrationRetriesPreserveReceipt(t *testing.T) {
	store := NewStore(t.TempDir(), Options{TranscriptMode: TranscriptModeFull})
	s, err := store.Create(CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rows := []map[string]any{{"role": "user", "content": "original"}, {"role": "assistant", "content": "tail"}}
	if err = s.RecordMessages(rows...); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveWorkingMessages(rows[1:]); err != nil {
		t.Fatal(err)
	}
	if _, err = store.CompactSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	dir, b, err := s.verifiedBackup()
	if err != nil {
		t.Fatal(err)
	}
	restore := func(path, hash string) {
		t.Helper()
		if err := copyVerified(filepath.Join(dir, hash+".jsonl"), path, hash); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate interruption just after publishing compact metadata.
	restore(s.MessagesPath(), b.Journal)
	restore(s.WorkingMessagesPath(), b.Working)
	if _, err = store.CompactSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	if got, _ := fileDigest(s.MessagesPath()); got != b.Working {
		t.Fatal("wrong compact content")
	}
	// A retry of a legacy partial migration must also preserve the journal.
	for _, state := range []string{"older", "missing"} {
		t.Run(state, func(t *testing.T) {
			if state == "older" {
				restore(s.WorkingMessagesPath(), b.Working)
				older := time.Now().Add(-time.Hour)
				if err := os.Chtimes(s.WorkingMessagesPath(), older, older); err != nil {
					t.Fatal(err)
				}
			} else if _, err := os.Stat(s.WorkingMessagesPath()); !os.IsNotExist(err) {
				t.Fatal("expected absent working snapshot", err)
			}
			if err := s.persistMeta(); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CompactSession(s.ID()); err != nil {
				t.Fatal(err)
			}
			if _, got, err := s.verifiedBackup(); err != nil || got != b {
				t.Fatal(got, err)
			}
			if saved, err := store.Open(s.ID()); err != nil || saved.TranscriptMode() != TranscriptModeCompact {
				t.Fatal(saved, err)
			}
		})
	}
	// A changed snapshot must not be mistaken for an interrupted replacement.
	if err := s.persistMeta(); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveWorkingMessages(rows[:1]); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompactSession(s.ID()); err == nil {
		t.Fatal("accepted changed working snapshot")
	}
	if _, got, err := s.backupReceipt(); err != nil || got != b {
		t.Fatal("replaced receipt", got, err)
	}
	if err := s.removeSeparateWorkingMessages(); err != nil {
		t.Fatal(err)
	}
	// Simulate interruption after restoring only the journal.
	if _, err := store.CompactSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	restore(s.MessagesPath(), b.Journal)
	if err = store.RestoreFullSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	if _, got, err := s.verifiedBackup(); err != nil || got != b {
		t.Fatal(got, err)
	}
	if msgs, working, err := s.LoadResumableMessages(); err != nil || !working || len(msgs) != 1 {
		t.Fatal(msgs, working, err)
	}
}

func TestLegacyModeAcrossContextsAndVersionValidation(t *testing.T) {
	store := NewStore(t.TempDir())
	s, err := store.Create(CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err = writeMessagesJSONL(s.WorkingMessagesPath(), []map[string]any{{"role": "user", "content": "old"}}); err != nil {
		t.Fatal(err)
	}
	if err = s.StartContext("clear", "", func(*Session) error { return nil }); err != nil {
		t.Fatal(err)
	}
	s.meta.TranscriptMode = ""
	for _, v := range []int{0, -1, StorageVersion + 1} {
		s.meta.StorageVersion = v
		if err = s.persistMeta(); err != nil {
			t.Fatal(err)
		}
		got, err := store.Open(s.ID())
		if v == 0 && (err != nil || got.TranscriptMode() != TranscriptModeFull) || v != 0 && err == nil {
			t.Fatalf("version %d: %v %v", v, got, err)
		}
	}
}

func TestVisitMessagesAllowsReentrantRead(t *testing.T) {
	s, err := NewStore(t.TempDir()).Create(CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RecordMessage(map[string]any{"role": "user", "content": "hello"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(s.MessagesPath())
	if err != nil {
		t.Fatal(err)
	}
	if err = s.VisitMessagesFrom(info, 0, func(_ map[string]any, offset int64) error { _, err := s.ReadMessageAt(offset, 1024); return err }); err != nil {
		t.Fatal(err)
	}
}

func TestDiscardAndMaintenanceTolerateConcurrentRemoval(t *testing.T) {
	store := NewStore(t.TempDir())
	s, err := store.Create(CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, release, err := store.OpenForWrite(s.ID())
	if err != nil {
		t.Fatal(err)
	}
	err = s.DiscardUnstarted()
	release()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Open(s.ID()); err != nil {
		t.Fatal(err)
	}
	if err = s.DiscardUnstarted(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(s.Dir()); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err = s.DiscardUnstarted(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(s.Dir()), "."+s.ID()+".context.lock")); !os.IsNotExist(err) {
		t.Fatal("cleanup recreated the context lock", err)
	}
	if err = store.maintain(s.ID()); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(s.Dir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err = store.maintain(s.ID()); !os.IsNotExist(err) {
		t.Fatal("missing metadata should be reported", err)
	}
}
