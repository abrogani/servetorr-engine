package torrServer

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
	"golang.org/x/time/rate"
)

// contentStore is read-only, already complete storage backed by the torrent's whole content.
type contentStore []byte

func (s contentStore) OpenTorrent(*metainfo.Info, metainfo.Hash) (storage.TorrentImpl, error) {
	return s, nil
}
func (s contentStore) Piece(p metainfo.Piece) storage.PieceImpl { return contentPiece{s[p.Offset():]} }
func (s contentStore) Close() error                             { return nil }

type contentPiece struct{ data []byte }

func (p contentPiece) ReadAt(b []byte, off int64) (int, error) { return copy(b, p.data[off:]), nil }
func (p contentPiece) WriteAt(b []byte, _ int64) (int, error)  { return len(b), nil }
func (p contentPiece) MarkComplete() error                     { return nil }
func (p contentPiece) MarkNotComplete() error                  { return nil }
func (p contentPiece) Completion() storage.Completion {
	return storage.Completion{Complete: true, Ok: true}
}

// seed serves content as a single-file torrent at bytesPerSecond and returns its magnet.
func seed(t *testing.T, content []byte, pieceLength int, bytesPerSecond rate.Limit) (string, *rate.Limiter) {
	t.Helper()
	var pieces []byte
	for off := 0; off < len(content); off += pieceLength {
		sum := sha1.Sum(content[off:min(off+pieceLength, len(content))])
		pieces = append(pieces, sum[:]...)
	}
	var info, file bytes.Buffer
	bencode(&info, map[string]any{"name": "video.mkv", "piece length": pieceLength, "pieces": pieces, "length": len(content)})
	fmt.Fprintf(&file, "d4:info%se", info.Bytes())
	hash := sha1.Sum(info.Bytes())
	torrentPath := filepath.Join(t.TempDir(), "video.torrent")
	if err := os.WriteFile(torrentPath, file.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	limiter := rate.NewLimiter(bytesPerSecond, 64<<10)
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = contentStore(content)
	cfg.Seed = true
	cfg.NoDHT = true
	cfg.DisableTrackers = true
	cfg.NoDefaultPortForwarding = true
	cfg.ListenPort = freePort(t)
	cfg.UploadRateLimiter = limiter
	seeder, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { seeder.Close() })
	tor, err := seeder.AddTorrentFromFile(torrentPath)
	if err != nil {
		t.Fatal(err)
	}
	tor.VerifyData()

	port := seeder.LocalPort()
	peer := append([]byte(net.IPv4(127, 0, 0, 1).To4()), byte(port>>8), byte(port))
	tracker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var b bytes.Buffer
		bencode(&b, map[string]any{"interval": 5, "peers": peer})
		w.Write(b.Bytes())
	}))
	t.Cleanup(tracker.Close)
	return "magnet:?xt=urn:btih:" + hex.EncodeToString(hash[:]) + "&tr=" + neturl.QueryEscape(tracker.URL+"/announce"), limiter
}

func TestReadStartsInsidePiece(t *testing.T) {
	const pieceLength = 8 << 20
	content := make([]byte, 2*pieceLength)
	rand.New(rand.NewSource(1)).Read(content)
	magnet, limiter := seed(t, content, pieceLength, 1<<20)

	port := startEngine(t)
	get := func(from, to int, timeout time.Duration) ([]byte, error) {
		req, _ := http.NewRequest("GET", url(port, "/stream/video.mkv?link="+neturl.QueryEscape(magnet)+"&index=1&play"), nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to-1))
		resp, err := (&http.Client{Timeout: timeout}).Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		return io.ReadAll(resp.Body)
	}

	if _, err := get(0, 1, 30*time.Second); err != nil {
		t.Fatalf("first byte: %v", err)
	}

	from, to := len(content)-1<<20, len(content)-1<<19
	begin := time.Now()
	got, err := get(from, to, 5*time.Second)
	if err != nil {
		t.Fatalf("range 7 MiB into an 8 MiB piece at 1 MiB/s: %d of %d bytes in %s: %v", len(got), to-from, time.Since(begin), err)
	}
	if !bytes.Equal(got, content[from:to]) {
		t.Error("the range has the wrong bytes")
	}
	t.Logf("range 7 MiB into the piece took %s", time.Since(begin))

	limiter.SetLimit(rate.Inf)
	got, err = get(0, len(content), 30*time.Second)
	if err != nil {
		t.Fatalf("whole file: %d bytes, %v", len(got), err)
	}
	if !bytes.Equal(got, content) {
		t.Error("the whole file has the wrong bytes")
	}
}
