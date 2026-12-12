package wechat

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/rs/zerolog/log"

	"github.com/sjzar/chatlog/internal/errors"
	"github.com/sjzar/chatlog/internal/wechat"
	"github.com/sjzar/chatlog/internal/wechat/decrypt"
	"github.com/sjzar/chatlog/internal/wechat/decrypt/darwin"
	"github.com/sjzar/chatlog/pkg/filemonitor"
	"github.com/sjzar/chatlog/pkg/util"
)

const snapshotInterval = 5 * time.Minute

var (
	DebounceTime = 1 * time.Second
	MaxWaitTime  = 10 * time.Second
)

type Service struct {
	conf            Config
	lastEvents      map[string]time.Time
	pendingActions  map[string]bool
	queuedSnapshots map[string]struct{}
	mutex           sync.Mutex
	fm              *filemonitor.FileMonitor
	decryptMutex    sync.Mutex
	decryptLocks    map[string]*sync.Mutex
	snapshots       map[string]*darwin.SnapshotState
	stop            chan struct{}
}

type Config interface {
	GetDataKey() string
	GetDataDir() string
	GetWorkDir() string
	GetPlatform() string
	GetVersion() int
}

func NewService(conf Config) *Service {
	return &Service{
		conf:           conf,
		lastEvents:     make(map[string]time.Time),
		pendingActions: make(map[string]bool),
		snapshots:      make(map[string]*darwin.SnapshotState),
		decryptLocks:   make(map[string]*sync.Mutex),
	}
}

// GetWeChatInstances returns all running WeChat instances
func (s *Service) GetWeChatInstances() []*wechat.Account {
	wechat.Load()
	return wechat.GetAccounts()
}

// GetDataKey extracts the encryption key from a WeChat process
func (s *Service) GetDataKey(info *wechat.Account) (string, error) {
	if info == nil {
		return "", fmt.Errorf("no WeChat instance selected")
	}

	key, _, err := info.GetKey(context.Background())
	if err != nil {
		return "", err
	}

	return key, nil
}

func (s *Service) StartAutoDecrypt() error {
	log.Info().Msgf("start auto decrypt, data dir: %s", s.conf.GetDataDir())
	dbGroup, err := filemonitor.NewFileGroup("wechat", s.conf.GetDataDir(), `.*\.db(-wal)?$`, []string{"fts"})
	if err != nil {
		return err
	}
	dbGroup.AddCallback(s.DecryptFileCallback)

	s.mutex.Lock()
	s.stop = make(chan struct{})
	s.pendingActions = make(map[string]bool)
	s.queuedSnapshots = make(map[string]struct{})
	stop := s.stop
	s.mutex.Unlock()
	s.fm = filemonitor.NewFileMonitor()
	s.fm.AddGroup(dbGroup)
	if err := s.fm.Start(); err != nil {
		log.Debug().Err(err).Msg("failed to start file monitor")
		return err
	}
	// Include existing WALs in the first batch; notifications report future writes.
	if s.conf.GetPlatform() == "darwin" && s.conf.GetVersion() == 3 {
		files, err := dbGroup.List()
		if err != nil {
			return err
		}
		seen := make(map[string]os.FileInfo)
		for _, name := range files {
			seen[name], _ = os.Stat(name)
			if strings.HasSuffix(name, "-wal") {
				s.DecryptFileCallback(fsnotify.Event{Name: name, Op: fsnotify.Write})
			}
		}
		go s.pollSnapshots(dbGroup, seen, stop)
	}
	return nil
}

// Each batch checks known paths for missed events before processing its queue.
func (s *Service) pollSnapshots(group *filemonitor.FileGroup, seen map[string]os.FileInfo, stop <-chan struct{}) {
	ticker := time.NewTicker(snapshotInterval)
	defer ticker.Stop()
	dirs := make(map[string]os.FileInfo)
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			for _, name := range pollSnapshotChanges(group, seen, dirs) {
				s.DecryptFileCallback(fsnotify.Event{Name: name, Op: fsnotify.Write})
			}
			s.processSnapshotBatch(stop, s.DecryptDBFile)
		}
	}
}

func (s *Service) processSnapshotBatch(stop <-chan struct{}, syncDB func(string) error) {
	s.mutex.Lock()
	if s.stop != stop {
		s.mutex.Unlock()
		return
	}
	batch := s.queuedSnapshots
	s.queuedSnapshots = make(map[string]struct{})
	s.mutex.Unlock()
	for name := range batch {
		select {
		case <-stop:
			return
		default:
		}
		if err := syncDB(name); err != nil {
			log.Error().Err(err).Msg("automatic database snapshot failed; retaining previous output")
			s.mutex.Lock()
			if s.stop == stop {
				s.queuedSnapshots[name] = struct{}{}
			}
			s.mutex.Unlock()
		}
	}
}

func sameSnapshotFile(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime() == b.ModTime()
}

func pollSnapshotChanges(group *filemonitor.FileGroup, seen, dirs map[string]os.FileInfo) []string {
	add := func(name string) {
		if _, ok := seen[name]; !ok {
			seen[name] = nil
		}
		// Remember absent WALs too, so their creation is covered by the metadata check.
		if strings.HasSuffix(name, ".db") {
			if _, ok := seen[name+"-wal"]; !ok {
				seen[name+"-wal"] = nil
			}
		}
		dir := filepath.Dir(name)
		if _, ok := dirs[dir]; !ok {
			dirs[dir] = nil
		}
	}
	for name := range seen {
		add(name)
	}
	for dir, old := range dirs {
		info, err := os.Stat(dir)
		if err != nil || sameSnapshotFile(old, info) {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".db") && !strings.HasSuffix(name, ".db-wal") {
				continue
			}
			path := filepath.Join(dir, name)
			if group.Match(path) {
				add(path)
			}
		}
		dirs[dir] = info
	}
	var changed []string
	for name, old := range seen {
		info, err := os.Stat(name)
		if err != nil && !os.IsNotExist(err) {
			continue
		}
		if old == nil && info == nil {
			continue
		}
		if !sameSnapshotFile(old, info) {
			changed = append(changed, name)
		}
		seen[name] = info
	}
	return changed
}

func (s *Service) StopAutoDecrypt() error {
	s.mutex.Lock()
	if s.stop != nil {
		select {
		case <-s.stop:
		default:
			close(s.stop)
		}
	}
	s.mutex.Unlock()
	if s.fm != nil {
		if err := s.fm.Stop(); err != nil {
			return err
		}
	}
	s.fm = nil
	return nil
}

func (s *Service) DecryptFileCallback(event fsnotify.Event) error {
	// Local file system
	// WRITE         "/db_storage/message/message_0.db"
	// WRITE         "/db_storage/message/message_0.db"
	// WRITE|CHMOD   "/db_storage/message/message_0.db"
	// Syncthing
	// REMOVE        "/app/data/db_storage/session/session.db"
	// CREATE        "/app/data/db_storage/session/session.db" ← "/app/data/db_storage/session/.syncthing.session.db.tmp"
	// CHMOD         "/app/data/db_storage/session/session.db"
	if !(event.Op.Has(fsnotify.Write) || event.Op.Has(fsnotify.Create)) {
		return nil
	}

	if strings.HasSuffix(event.Name, "-wal") {
		if s.conf.GetPlatform() != "darwin" || s.conf.GetVersion() != 3 {
			return nil
		}
		event.Name = strings.TrimSuffix(event.Name, "-wal")
	}
	s.mutex.Lock()
	if s.stop != nil {
		select {
		case <-s.stop:
			s.mutex.Unlock()
			return nil
		default:
		}
	}
	if s.queuedSnapshots != nil && s.conf.GetPlatform() == "darwin" && s.conf.GetVersion() == 3 {
		s.queuedSnapshots[event.Name] = struct{}{}
		s.mutex.Unlock()
		return nil
	}
	s.lastEvents[event.Name] = time.Now()

	if !s.pendingActions[event.Name] {
		s.pendingActions[event.Name] = true
		stop := s.stop
		s.mutex.Unlock()
		go s.waitAndProcess(event.Name, stop)
	} else {
		s.mutex.Unlock()
	}

	return nil
}

func (s *Service) waitAndProcess(dbFile string, stop <-chan struct{}) {
	start := time.Now()
	for {
		select {
		case <-stop:
			return
		case <-time.After(DebounceTime):
		}

		select {
		case <-stop:
			return
		default:
		}
		s.mutex.Lock()
		lastEventTime := s.lastEvents[dbFile]
		elapsed := time.Since(lastEventTime)
		totalElapsed := time.Since(start)

		if elapsed >= DebounceTime || totalElapsed >= MaxWaitTime {
			s.mutex.Unlock()

			log.Debug().Msgf("Processing file: %s", dbFile)
			err := s.DecryptDBFile(dbFile)
			if err != nil {
				log.Error().Err(err).Msg("automatic database snapshot failed; retaining previous output")
			}
			select {
			case <-stop:
				return
			default:
			}
			s.mutex.Lock()
			if err == nil && !s.lastEvents[dbFile].After(lastEventTime) {
				s.pendingActions[dbFile] = false
				s.mutex.Unlock()
				return
			}
			s.mutex.Unlock()
			// Retry unstable snapshots and failures without requiring a new notification.
			if err != nil {
				select {
				case <-stop:
					return
				case <-time.After(4 * time.Second):
				}
			}
			start = time.Now()
			continue
		}
		s.mutex.Unlock()
	}
}

func (s *Service) DecryptDBFile(dbFile string) error {
	s.decryptMutex.Lock()
	lock := s.decryptLocks[dbFile]
	if lock == nil {
		lock = new(sync.Mutex)
		s.decryptLocks[dbFile] = lock
	}
	s.decryptMutex.Unlock()
	lock.Lock()
	defer lock.Unlock()
	rel, err := filepath.Rel(s.conf.GetDataDir(), dbFile)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("database outside data directory")
	}
	output := filepath.Join(s.conf.GetWorkDir(), rel)
	if filepath.Clean(output) == filepath.Clean(dbFile) {
		return fmt.Errorf("source and output must differ")
	}
	if err := util.PrepareDir(filepath.Dir(output)); err != nil {
		return err
	}
	decryptor, err := decrypt.NewDecryptor(s.conf.GetPlatform(), s.conf.GetVersion())
	if err != nil {
		return err
	}
	if d, ok := decryptor.(*darwin.V3Decryptor); ok {
		s.decryptMutex.Lock()
		previous := s.snapshots[dbFile]
		s.decryptMutex.Unlock()
		state, err := d.SyncSnapshot(context.Background(), dbFile, output, s.conf.GetDataKey(), previous)
		if err == nil {
			s.decryptMutex.Lock()
			s.snapshots[dbFile] = state
			s.decryptMutex.Unlock()
		}
		if err != errors.ErrAlreadyDecrypted {
			return err
		}
	}
	stage, err := os.CreateTemp(filepath.Dir(output), ".chatlog-snapshot-*")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	defer stage.Close()
	err = decryptor.Decrypt(context.Background(), dbFile, s.conf.GetDataKey(), stage)
	if err == errors.ErrAlreadyDecrypted {
		var source *os.File
		source, err = os.Open(dbFile)
		if err == nil {
			_, err = io.Copy(stage, source)
			source.Close()
		}
	}
	if err != nil {
		return err
	}
	if err = stage.Sync(); err != nil {
		return err
	}
	if err = stage.Close(); err != nil {
		return err
	}
	return os.Rename(stage.Name(), output)
}

func (s *Service) DecryptDBFiles() error {
	dbGroup, err := filemonitor.NewFileGroup("wechat", s.conf.GetDataDir(), `.*\.db$`, []string{"fts"})
	if err != nil {
		return err
	}

	dbFiles, err := dbGroup.List()
	if err != nil {
		return err
	}

	for _, dbFile := range dbFiles {
		if err := s.DecryptDBFile(dbFile); err != nil {
			log.Debug().Msgf("DecryptDBFile %s failed: %v", dbFile, err)
			continue
		}
	}

	return nil
}
