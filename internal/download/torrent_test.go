package download

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cenkalti/rain/v2/torrent"
)

const (
	testPieceLength = 16 << 10
	testFileName    = "image.iso"
)

func TestTorrentDownloadsFromSeeder(t *testing.T) {
	content := make([]byte, 5*testPieceLength+123)
	_, _ = rand.Read(content)

	var seederPort atomic.Int64
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(announceResponse(int(seederPort.Load())))
	}))
	t.Cleanup(tracker.Close)

	metaInfo := buildMetaInfo(t, tracker.URL+"/announce", content)
	seederPort.Store(int64(startSeeder(t, metaInfo, content)))

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	dir := t.TempDir()
	path, err := Torrent(ctx, metaInfo, dir, false)
	if err != nil {
		t.Fatalf("Torrent() error = %v", err)
	}

	if want := filepath.Join(dir, testFileName); path != want {
		t.Errorf("Torrent() path = %q, want %q", path, want)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("cannot read downloaded file: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Error("downloaded content differs from seeded content")
	}
}

func TestTorrentRejectsMalformedMetaInfo(t *testing.T) {
	if _, err := Torrent(t.Context(), []byte("not a torrent"), t.TempDir(), false); err == nil {
		t.Fatal("Torrent() error = nil, want error")
	}
}

func TestTorrentStopsWhenContextEnds(t *testing.T) {
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(announceResponse(0))
	}))
	t.Cleanup(tracker.Close)

	metaInfo := buildMetaInfo(t, tracker.URL+"/announce", make([]byte, testPieceLength))

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	if _, err := Torrent(ctx, metaInfo, t.TempDir(), false); err == nil {
		t.Fatal("Torrent() error = nil, want context error")
	}
}

func startSeeder(t *testing.T, metaInfo, content []byte) int {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, testFileName), content, 0o600); err != nil {
		t.Fatalf("cannot write seed file: %v", err)
	}

	cfg := torrent.DefaultConfig
	cfg.Database = filepath.Join(dir, "seeder.db")
	cfg.DataDir = dir
	cfg.DataDirIncludesTorrentID = false
	cfg.RPCEnabled = false
	cfg.DHTEnabled = false

	session, err := torrent.NewSession(cfg)
	if err != nil {
		t.Fatalf("cannot start seeder session: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	seed, err := session.AddTorrent(bytes.NewReader(metaInfo), nil)
	if err != nil {
		t.Fatalf("cannot add seed torrent: %v", err)
	}

	select {
	case <-seed.NotifyComplete():
	case <-time.After(10 * time.Second):
		t.Fatal("seeder did not verify its data")
	}

	return seed.Port()
}

func announceResponse(port int) []byte {
	peers := []byte{}
	if port != 0 {
		peers = net.IPv4(127, 0, 0, 1).To4()
		peers = binary.BigEndian.AppendUint16(peers, uint16(port))
	}
	return bencodeDict(map[string][]byte{
		"interval": []byte("i60e"),
		"peers":    bencodeString(peers),
	})
}

func buildMetaInfo(t *testing.T, announce string, content []byte) []byte {
	t.Helper()

	var pieces []byte
	for chunk := range slices.Chunk(content, testPieceLength) {
		sum := sha1.Sum(chunk)
		pieces = append(pieces, sum[:]...)
	}

	info := bencodeDict(map[string][]byte{
		"length":       fmt.Appendf(nil, "i%de", len(content)),
		"name":         bencodeString([]byte(testFileName)),
		"piece length": fmt.Appendf(nil, "i%de", testPieceLength),
		"pieces":       bencodeString(pieces),
	})

	return bencodeDict(map[string][]byte{
		"announce": bencodeString([]byte(announce)),
		"info":     info,
	})
}

func bencodeString(b []byte) []byte {
	return append([]byte(strconv.Itoa(len(b))+":"), b...)
}

func bencodeDict(entries map[string][]byte) []byte {
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	out := []byte("d")
	for _, k := range keys {
		out = append(out, bencodeString([]byte(k))...)
		out = append(out, entries[k]...)
	}
	return append(out, 'e')
}
