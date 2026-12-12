package darwin

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func encryptedPage(d *V3Decryptor, key, salt []byte, pg uint32, value byte) []byte {
	b := make([]byte, 1024)
	off := 0
	if pg == 1 {
		copy(b, salt)
		off = 16
	}
	plain := bytes.Repeat([]byte{value}, 976-off)
	if pg == 1 {
		plain[2] = 1
		plain[3] = 1
	}
	iv := bytes.Repeat([]byte{7}, 16)
	copy(b[976:], iv)
	block, _ := aes.NewCipher(key)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(b[off:976], plain)
	_, mac := d.deriveKeys(key, salt)
	h := hmac.New(sha1.New, mac)
	h.Write(b[off:992])
	var n [4]byte
	binary.LittleEndian.PutUint32(n[:], pg)
	h.Write(n[:])
	copy(b[992:], h.Sum(nil))
	return b
}

func makeWAL(pages [][]byte, numbers, commits []uint32, big bool) []byte {
	b := make([]byte, 32)
	magic := uint32(0x377f0682)
	var order binary.ByteOrder = binary.LittleEndian
	if big {
		magic++
		order = binary.BigEndian
	}
	binary.BigEndian.PutUint32(b, magic)
	binary.BigEndian.PutUint32(b[4:], 3007000)
	binary.BigEndian.PutUint32(b[8:], 1024)
	copy(b[16:24], []byte("salt1234"))
	sum := walChecksum(b[:24], order, [2]uint32{})
	binary.BigEndian.PutUint32(b[24:], sum[0])
	binary.BigEndian.PutUint32(b[28:], sum[1])
	for i, page := range pages {
		f := make([]byte, 1048)
		binary.BigEndian.PutUint32(f, numbers[i])
		binary.BigEndian.PutUint32(f[4:], commits[i])
		copy(f[8:16], b[16:24])
		copy(f[24:], page)
		sum = walChecksum(f[:8], order, sum)
		sum = walChecksum(f[24:], order, sum)
		binary.BigEndian.PutUint32(f[16:], sum[0])
		binary.BigEndian.PutUint32(f[20:], sum[1])
		b = append(b, f...)
	}
	return b
}

func TestWALCommitBoundary(t *testing.T) {
	for _, big := range []bool{false, true} {
		p := filepath.Join(t.TempDir(), "db-wal")
		b := makeWAL([][]byte{make([]byte, 1024), make([]byte, 1024)}, []uint32{1, 2}, []uint32{2, 0}, big)
		if err := os.WriteFile(p, append(b, 1, 2), 0600); err != nil {
			t.Fatal(err)
		}
		w, err := readWAL(p, 1024)
		if err != nil || w.frames != 1 || w.pages != 2 {
			t.Fatalf("commit boundary: frames=%d err=%v", w.frames, err)
		}
		b[32+24] ^= 1
		os.WriteFile(p, b, 0600)
		w, err = readWAL(p, 1024)
		if err != nil || w.frames != 0 {
			t.Fatal("corrupt frame was accepted")
		}
		b[24] ^= 1
		os.WriteFile(p, b, 0600)
		if _, err = readWAL(p, 1024); err == nil {
			t.Fatal("corrupt header accepted")
		}
	}
}

func TestIncrementalSnapshot(t *testing.T) {
	d := NewV3Decryptor()
	key := bytes.Repeat([]byte{3}, 32)
	salt := bytes.Repeat([]byte{4}, 16)
	dir := t.TempDir()
	src := filepath.Join(dir, "source.db")
	out := filepath.Join(dir, "output.db")
	base := append(encryptedPage(d, key, salt, 1, 1), encryptedPage(d, key, salt, 2, 2)...)
	os.WriteFile(src, base, 0600)
	first := encryptedPage(d, key, salt, 2, 8)
	tail := encryptedPage(d, key, salt, 2, 9)
	wal := makeWAL([][]byte{first, tail}, []uint32{2, 2}, []uint32{2, 0}, false)
	os.WriteFile(src+"-wal", wal, 0600)
	state, err := d.SyncSnapshot(context.Background(), src, out, hex.EncodeToString(key), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	if b[1024] != 8 || state.Frames != 1 {
		t.Fatal("uncommitted frame leaked")
	}
	// Commit the formerly pending frame; only its changed page is applied.
	wal = makeWAL([][]byte{first, tail}, []uint32{2, 2}, []uint32{2, 2}, false)
	os.WriteFile(src+"-wal", wal, 0600)
	state, err = d.SyncSnapshot(context.Background(), src, out, hex.EncodeToString(key), state)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(out)
	if b[1024] != 9 || state.Frames != 2 {
		t.Fatal("incremental commit missing")
	}
	same, err := d.SyncSnapshot(context.Background(), src, out, hex.EncodeToString(key), state)
	if err != nil || same != state {
		t.Fatal("unchanged WAL republished")
	}
	// Valid WAL checksum, invalid encrypted page: preserve prior output.
	bad := append([]byte(nil), tail...)
	bad[30] ^= 1
	wal = makeWAL([][]byte{first, tail, bad}, []uint32{2, 2, 2}, []uint32{2, 2, 2}, false)
	os.WriteFile(src+"-wal", wal, 0600)
	if _, err = d.SyncSnapshot(context.Background(), src, out, hex.EncodeToString(key), state); err == nil {
		t.Fatal("bad page accepted")
	}
	kept, _ := os.ReadFile(out)
	if !bytes.Equal(b, kept) {
		t.Fatal("failure replaced previous output")
	}
	// WAL removal/reset returns to the current base, rather than retaining stale pages.
	os.Remove(src + "-wal")
	state, err = d.SyncSnapshot(context.Background(), src, out, hex.EncodeToString(key), state)
	if err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(out)
	if b[1024] != 2 || state.Frames != 0 {
		t.Fatal("WAL reset retained stale page")
	}
	got, _ := os.ReadFile(src)
	if !bytes.Equal(got, base) {
		t.Fatal("source modified")
	}
}
