package wechat

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/sjzar/chatlog/pkg/filemonitor"
)

type testConfig struct{ source, output, platform string }

func (c testConfig) GetDataDir() string { return c.source }
func (c testConfig) GetWorkDir() string { return c.output }
func (c testConfig) GetDataKey() string {
	return "0000000000000000000000000000000000000000000000000000000000000000"
}
func (c testConfig) GetPlatform() string { return c.platform }
func (c testConfig) GetVersion() int     { return 3 }

func TestWALAndBaseSharePendingAction(t *testing.T) {
	s := NewService(testConfig{platform: "darwin"})
	name := "/test/session.db"
	s.pendingActions[name] = true
	if err := s.DecryptFileCallback(fsnotify.Event{Name: name + "-wal", Op: fsnotify.Write}); err != nil {
		t.Fatal(err)
	}
	if len(s.lastEvents) != 1 || s.lastEvents[name].IsZero() {
		t.Fatal("WAL not mapped to base database")
	}
	s.DecryptFileCallback(fsnotify.Event{Name: name, Op: fsnotify.Write})
	if len(s.lastEvents) != 1 {
		t.Fatal("separate WAL worker created")
	}
	s.StopAutoDecrypt()
}

func TestFailedDecryptPreservesOutput(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source")
	out := filepath.Join(dir, "output")
	os.Mkdir(src, 0700)
	os.Mkdir(out, 0700)
	os.WriteFile(filepath.Join(src, "test.db"), make([]byte, 1024), 0600)
	previous := []byte("existing good snapshot")
	os.WriteFile(filepath.Join(out, "test.db"), previous, 0600)
	s := NewService(testConfig{src, out, "darwin"})
	if err := s.DecryptDBFile(filepath.Join(src, "test.db")); err == nil {
		t.Fatal("invalid encrypted database accepted")
	}
	got, _ := os.ReadFile(filepath.Join(out, "test.db"))
	if !bytes.Equal(got, previous) {
		t.Fatal("previous output overwritten")
	}
	files, _ := os.ReadDir(out)
	if len(files) != 1 {
		t.Fatal("failed stage not cleaned up")
	}
}

func TestWorkerCompletesAndStops(t *testing.T) {
	old := DebounceTime
	DebounceTime = time.Millisecond
	defer func() { DebounceTime = old }()
	dir := t.TempDir()
	src := filepath.Join(dir, "source")
	out := filepath.Join(dir, "output")
	os.Mkdir(src, 0700)
	os.Mkdir(out, 0700)
	b := make([]byte, 4096)
	copy(b, "SQLite format 3\x00")
	name := filepath.Join(src, "test.db")
	os.WriteFile(name, b, 0600)
	s := NewService(testConfig{src, out, "windows"})
	stop := make(chan struct{})
	s.stop = stop
	s.lastEvents[name] = time.Now()
	s.pendingActions[name] = true
	done := make(chan struct{})
	go func() { s.waitAndProcess(name, stop); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker did not finish")
	}
	if s.pendingActions[name] {
		t.Fatal("worker still pending")
	}
	// Failed snapshots retry, but stopping the service must interrupt the retry wait.
	os.WriteFile(name, []byte("invalid"), 0600)
	s.lastEvents[name] = time.Now()
	done = make(chan struct{})
	go func() { s.waitAndProcess(name, stop); close(done) }()
	time.Sleep(10 * time.Millisecond)
	s.StopAutoDecrypt()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("retry worker did not stop")
	}
}

func TestPollSnapshotChanges(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "Message")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dir, "msg_0.db")
	if err := os.WriteFile(base, []byte("base"), 0600); err != nil {
		t.Fatal(err)
	}
	group, err := filemonitor.NewFileGroup("test", root, `.*\.db(-wal)?$`, []string{"fts"})
	if err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(base)
	seen := map[string]os.FileInfo{base: info}
	dirs := make(map[string]os.FileInfo)
	if got := pollSnapshotChanges(group, seen, dirs); len(got) != 0 {
		t.Fatal("unchanged source scheduled")
	}
	wal := base + "-wal"
	if _, ok := seen[wal]; !ok {
		t.Fatal("absent WAL not tracked")
	}
	if err := os.WriteFile(wal, []byte("commit"), 0600); err != nil {
		t.Fatal(err)
	}
	// Even without a parent-directory notification, the known WAL is polled.
	dirs[dir], _ = os.Stat(dir)
	got := pollSnapshotChanges(group, seen, dirs)
	if len(got) != 1 || got[0] != wal {
		t.Fatal("new WAL not detected")
	}
	if got = pollSnapshotChanges(group, seen, dirs); len(got) != 0 {
		t.Fatal("unchanged WAL scheduled")
	}
	if err := os.WriteFile(wal, []byte("another committed transaction"), 0600); err != nil {
		t.Fatal(err)
	}
	got = pollSnapshotChanges(group, seen, dirs)
	if len(got) != 1 || got[0] != wal {
		t.Fatal("existing WAL update not detected")
	}
	if err := os.Remove(wal); err != nil {
		t.Fatal(err)
	}
	got = pollSnapshotChanges(group, seen, dirs)
	if len(got) != 1 || got[0] != wal {
		t.Fatal("WAL removal not detected")
	}
	shard := filepath.Join(dir, "msg_1.db")
	if err := os.WriteFile(shard, []byte("shard"), 0600); err != nil {
		t.Fatal(err)
	}
	// Force the metadata transition explicitly to avoid timestamp-resolution flakes.
	dirs[dir] = nil
	got = pollSnapshotChanges(group, seen, dirs)
	if len(got) != 1 || got[0] != shard {
		t.Fatal("new shard not detected")
	}
	nested := filepath.Join(root, "NewDatabaseDirectory")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(nested, "new.db")
	if err := os.WriteFile(fresh, []byte("db"), 0600); err != nil {
		t.Fatal(err)
	}
	if got = pollSnapshotChanges(group, seen, dirs); len(got) != 0 {
		t.Fatal("fast pass traversed unrelated directories")
	}

}

func TestSnapshotBatchInterval(t *testing.T) {
	if snapshotInterval != time.Minute {
		t.Fatalf("snapshot interval = %v, want 1 minute", snapshotInterval)
	}
}

func TestSnapshotBatchCoalescesAndRetries(t *testing.T) {
	s := NewService(testConfig{platform: "darwin"})
	s.stop = make(chan struct{})
	s.queuedSnapshots = make(map[string]struct{})
	name := "/test/session.db"
	for _, path := range []string{name, name + "-wal", name + "-wal"} {
		if err := s.DecryptFileCallback(fsnotify.Event{Name: path, Op: fsnotify.Write}); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	s.processSnapshotBatch(s.stop, func(path string) error {
		calls++
		if path != name {
			t.Fatalf("unexpected database: %s", path)
		}
		return errors.New("temporary error")
	})
	if calls != 1 {
		t.Fatalf("first batch processed %d times", calls)
	}
	s.processSnapshotBatch(s.stop, func(path string) error {
		calls++
		// An update during processing belongs to the next batch.
		return s.DecryptFileCallback(fsnotify.Event{Name: path + "-wal", Op: fsnotify.Write})
	})
	s.processSnapshotBatch(s.stop, func(string) error { calls++; return nil })
	s.processSnapshotBatch(s.stop, func(string) error { t.Fatal("empty batch attempted sync"); return nil })
	if calls != 3 {
		t.Fatalf("expected one retry and one later update, got %d calls", calls)
	}
}
