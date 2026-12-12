package darwin

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/sjzar/chatlog/internal/wechat/decrypt/common"
)

// SnapshotState is published only after the staged output is atomically installed.
// A checkpoint, WAL reset, or replaced output forces a new base snapshot.
type SnapshotState struct {
	Source   os.FileInfo
	Output   os.FileInfo
	Header   [32]byte
	Frames   int
	Checksum [2]uint32
}

type walSnapshot struct {
	data     []byte
	header   [32]byte
	frames   int
	pages    uint32
	checksum [2]uint32
}

func walChecksum(b []byte, order binary.ByteOrder, s [2]uint32) [2]uint32 {
	for i := 0; i < len(b); i += 8 {
		s[0] += order.Uint32(b[i:]) + s[1]
		s[1] += order.Uint32(b[i+4:]) + s[0]
	}
	return s
}

// Ignore an incomplete/uncommitted tail, but never apply it to the output.
func readWAL(path string, pageSize int) (walSnapshot, error) {
	var w walSnapshot
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return w, nil
	}
	if err != nil {
		return w, err
	}
	if len(b) == 0 {
		return w, nil
	}
	if len(b) < 32 {
		return w, fmt.Errorf("incomplete WAL header")
	}
	magic := binary.BigEndian.Uint32(b)
	var order binary.ByteOrder = binary.LittleEndian
	if magic == 0x377f0683 {
		order = binary.BigEndian
	} else if magic != 0x377f0682 {
		return w, fmt.Errorf("invalid WAL magic")
	}
	if binary.BigEndian.Uint32(b[4:]) != 3007000 || binary.BigEndian.Uint32(b[8:]) != uint32(pageSize) {
		return w, fmt.Errorf("unsupported WAL format")
	}
	sum := walChecksum(b[:24], order, [2]uint32{})
	if sum[0] != binary.BigEndian.Uint32(b[24:]) || sum[1] != binary.BigEndian.Uint32(b[28:]) {
		return w, fmt.Errorf("invalid WAL header checksum")
	}
	copy(w.header[:], b[:32])
	w.data = b
	for off, n := 32, 1; off+24+pageSize <= len(b); off, n = off+24+pageSize, n+1 {
		f := b[off : off+24+pageSize]
		if !bytes.Equal(f[8:16], b[16:24]) {
			break
		}
		next := walChecksum(f[:8], order, sum)
		next = walChecksum(f[24:], order, next)
		if next[0] != binary.BigEndian.Uint32(f[16:]) || next[1] != binary.BigEndian.Uint32(f[20:]) {
			break
		}
		if binary.BigEndian.Uint32(f) == 0 {
			return w, fmt.Errorf("invalid WAL page number")
		}
		sum = next
		if pages := binary.BigEndian.Uint32(f[4:]); pages != 0 {
			w.frames = n
			w.pages = pages
			w.checksum = sum
		}
	}
	return w, nil
}

func sameFile(a, b os.FileInfo) bool {
	return a != nil && b != nil && os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime() == b.ModTime()
}

// SyncSnapshot reads source files only. It writes a private stage and renames it
// after checking the base and committed WAL prefix have not changed underneath us.
// Only new committed frames require AES/HMAC work when the base is unchanged.
func (d *V3Decryptor) SyncSnapshot(ctx context.Context, source, output, keyHex string, previous *SnapshotState) (*SnapshotState, error) {
	before, err := os.Stat(source)
	if err != nil {
		return nil, err
	}
	w, err := readWAL(source+"-wal", d.pageSize)
	if err != nil {
		return nil, err
	}
	oi, _ := os.Stat(output)
	if oi != nil && os.SameFile(before, oi) {
		return nil, fmt.Errorf("source and output must differ")
	}
	if previous != nil && sameFile(previous.Source, before) && previous.Header == w.header && previous.Frames > w.frames {
		return nil, fmt.Errorf("committed WAL prefix unavailable; retry required")
	}
	incremental := previous != nil && sameFile(previous.Source, before) && sameFile(previous.Output, oi) && previous.Header == w.header && previous.Frames <= w.frames
	if incremental && previous.Frames > 0 {
		off := 32 + (previous.Frames-1)*(24+d.pageSize)
		incremental = binary.BigEndian.Uint32(w.data[off+16:]) == previous.Checksum[0] && binary.BigEndian.Uint32(w.data[off+20:]) == previous.Checksum[1]
	}
	if incremental && previous.Frames == w.frames {
		return previous, nil
	}
	// The private directory reserves an unused destination for clonefile.
	stageDir, err := os.MkdirTemp(filepath.Dir(output), ".chatlog-snapshot-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stageDir)
	stagePath := filepath.Join(stageDir, "snapshot")
	var stage *os.File
	if incremental {
		stage, err = stageSnapshot(output, stagePath, oi)
	} else {
		stage, err = os.OpenFile(stagePath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	}
	if err != nil {
		return nil, err
	}
	defer stage.Close()
	start := 0
	if incremental {
		start = previous.Frames
	} else {
		err = d.Decrypt(ctx, source, keyHex, stage)
	}
	if err != nil {
		return nil, err
	}
	if w.frames > start {
		key, e := hex.DecodeString(keyHex)
		if e != nil {
			return nil, fmt.Errorf("invalid key encoding")
		}
		info, e := common.OpenDBFile(source, d.pageSize)
		if e != nil {
			return nil, e
		}
		if !d.Validate(info.FirstPage, key) {
			return nil, fmt.Errorf("invalid decryption key")
		}
		enc, mac := d.deriveKeys(key, info.Salt)
		// Retain only the last committed version of each changed page.
		pages := make(map[uint32][]byte)
		for n := start; n < w.frames; n++ {
			off := 32 + n*(24+d.pageSize)
			pg := binary.BigEndian.Uint32(w.data[off:])
			if pg <= w.pages {
				pages[pg] = w.data[off+24 : off+24+d.pageSize]
			}
		}
		for pg, b := range pages {
			if err = ctx.Err(); err != nil {
				return nil, err
			}
			plain, e := common.DecryptPage(b, enc, mac, int64(pg)-1, d.hashFunc, d.hmacSize, d.reserve, d.pageSize)
			if e != nil {
				return nil, e
			}
			if pg == 1 {
				plain = append([]byte(common.SQLiteHeader), plain...)
				plain[18], plain[19] = 1, 1
			}
			if _, err = stage.WriteAt(plain, int64(pg-1)*int64(d.pageSize)); err != nil {
				return nil, err
			}
		}
		if err = stage.Truncate(int64(w.pages) * int64(d.pageSize)); err != nil {
			return nil, err
		}
	}
	after, err := os.Stat(source)
	if err != nil {
		return nil, err
	}
	if !sameFile(before, after) {
		return nil, fmt.Errorf("source changed during snapshot; retry required")
	}
	latest, err := readWAL(source+"-wal", d.pageSize)
	if err != nil {
		return nil, err
	}
	prefix := 32 + w.frames*(24+d.pageSize)
	if w.header != latest.header || len(latest.data) < prefix && w.frames > 0 || w.frames > 0 && !bytes.Equal(w.data[:prefix], latest.data[:prefix]) {
		return nil, fmt.Errorf("WAL changed during snapshot; retry required")
	}
	// Publish a standalone rollback-mode database; never open a source SQLite handle.
	if !incremental {
		if _, err = stage.WriteAt([]byte{1, 1}, 18); err != nil {
			return nil, err
		}
	}
	if err = stage.Sync(); err != nil {
		return nil, err
	}
	if err = stage.Close(); err != nil {
		return nil, err
	}
	if err = os.Rename(stage.Name(), output); err != nil {
		return nil, err
	}
	out, err := os.Stat(output)
	if err != nil {
		return nil, err
	}
	return &SnapshotState{Source: after, Output: out, Header: w.header, Frames: w.frames, Checksum: w.checksum}, nil
}

// stageSnapshot clones only the local plaintext snapshot. The OS keeps its
// extents shared until the stage writes to them.
func stageSnapshot(output, destination string, expected os.FileInfo) (*os.File, error) {
	base, err := os.Open(output)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	info, err := base.Stat()
	if err != nil {
		return nil, err
	}
	if !sameFile(expected, info) {
		return nil, fmt.Errorf("local snapshot changed before staging; retry required")
	}
	cloned, err := cloneSnapshot(base, destination)
	if err != nil {
		return nil, err
	}
	if cloned {
		return os.OpenFile(destination, os.O_RDWR, 0)
	}
	stage, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(stage, base); err != nil {
		stage.Close()
		return nil, err
	}
	return stage, nil
}
