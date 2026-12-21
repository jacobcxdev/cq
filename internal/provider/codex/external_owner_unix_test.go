//go:build unix

package codex

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestCodexBarUnixRevisionV1Compatibility(t *testing.T) {
	path := filepath.Join(t.TempDir(), "record.json")
	data := []byte("synthetic record")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	generation, ok := generationForExternalFile(info)
	if !ok {
		t.Fatal("missing Unix file identity")
	}

	// Previously persisted revisions used six consecutive little-endian words.
	stat := info.Sys().(*syscall.Stat_t)
	words := [6]uint64{
		uint64(stat.Dev), uint64(stat.Ino), uint64(stat.Uid),
		uint64(info.Size()), uint64(info.Mode()), uint64(info.ModTime().UnixNano()),
	}
	hash := sha256.New()
	hash.Write([]byte("cq-external-credential-v1\x00" + path + "\x00"))
	if err := binary.Write(hash, binary.LittleEndian, words); err != nil {
		t.Fatal(err)
	}
	hash.Write(data)
	if got := externalCredentialRevision(data, path, generation); got != Revision(hex.EncodeToString(hash.Sum(nil))) {
		t.Fatal("Unix external credential revision differs from the v1 encoding")
	}
}
