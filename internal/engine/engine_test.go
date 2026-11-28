package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Mild-Solvent/Ropewalk/internal/links"
)

// Three fake "networks": loopback addresses on Linux all reach the test server,
// and the server throttles each source address to its own speed, the way three
// real links with different speeds would behave.
var fake = []links.Link{
	{Name: "Wi-Fi", IP: "127.0.0.1"},
	{Name: "Wi-Fi 2", IP: "127.0.0.2"},
	{Name: "Phone", IP: "127.0.0.3"},
}

type bucket struct {
	mu   sync.Mutex
	rate float64 // bytes per second for this source IP, across all its connections
	next time.Time
}

func (b *bucket) wait(n int) {
	b.mu.Lock()
	now := time.Now()
	if b.next.Before(now) {
		b.next = now
	}
	b.next = b.next.Add(time.Duration(float64(n) / b.rate * float64(time.Second)))
	until := b.next
	b.mu.Unlock()
	time.Sleep(time.Until(until))
}

type throttled struct {
	http.ResponseWriter
	b *bucket
}

func (t throttled) Write(p []byte) (int, error) {
	const step = 16 << 10
	w := 0
	for len(p) > 0 {
		n := min(step, len(p))
		t.b.wait(n)
		k, err := t.ResponseWriter.Write(p[:n])
		w += k
		if err != nil {
			return w, err
		}
		p = p[n:]
	}
	return w, nil
}

type server struct {
	data    []byte
	rates   map[string]float64
	noRange bool
	broken  map[string]bool // source IPs whose connections die mid-range
	mu      sync.Mutex
	buckets map[string]*bucket
	served  map[string]int64
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	s.mu.Lock()
	b := s.buckets[ip]
	if b == nil {
		rate := s.rates[ip]
		if rate == 0 {
			rate = 50 << 20
		}
		b = &bucket{rate: rate}
		s.buckets[ip] = b
	}
	s.mu.Unlock()
	cw := &counting{ResponseWriter: throttled{w, b}}
	defer func() {
		s.mu.Lock()
		s.served[ip] += cw.n
		s.mu.Unlock()
	}()
	if s.broken[ip] && r.Header.Get("Range") != "bytes=0-0" {
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close()
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if s.noRange {
		w.Header().Set("Content-Length", itoa(len(s.data)))
		cw.Write(s.data)
		return
	}
	w.Header().Set("ETag", `"v1"`)
	http.ServeContent(cw, r, "pack.bin", time.Unix(1700000000, 0), bytes.NewReader(s.data))
}

type counting struct {
	http.ResponseWriter
	n int64
}

func (c *counting) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	return n, err
}

func itoa(n int) string { return string(appendInt(nil, n)) }
func appendInt(b []byte, n int) []byte {
	if n >= 10 {
		b = appendInt(b, n/10)
	}
	return append(b, byte('0'+n%10))
}

func newServer(t *testing.T, size int) (*server, *httptest.Server) {
	data := make([]byte, size)
	rand.Read(data)
	s := &server{data: data, rates: map[string]float64{}, broken: map[string]bool{},
		buckets: map[string]*bucket{}, served: map[string]int64{}}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, ts
}

func run(t *testing.T, url string, ls []links.Link, mod func(*Options)) (string, []Snapshot) {
	t.Helper()
	dir := t.TempDir()
	var mu sync.Mutex
	var snaps []Snapshot
	o := Options{URL: url, OutDir: dir, Links: ls, ChunkTime: 300 * time.Millisecond,
		MinChunk: 64 << 10, Every: 50 * time.Millisecond,
		OnUpdate: func(s Snapshot) { mu.Lock(); snaps = append(snaps, s); mu.Unlock() }}
	if mod != nil {
		mod(&o)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	p, err := Run(ctx, o)
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	return p, snaps
}

func sameFile(t *testing.T, p string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("file differs: got %d bytes, want %d", len(got), len(want))
	}
	if _, err := os.Stat(p + ".ropewalk"); err == nil {
		t.Fatal("partial file left behind")
	}
}

func TestFastLinkCarriesMore(t *testing.T) {
	s, ts := newServer(t, 12<<20)
	s.rates["127.0.0.1"] = 8 << 20
	s.rates["127.0.0.2"] = 4 << 20
	s.rates["127.0.0.3"] = 1 << 20
	t0 := time.Now()
	p, snaps := run(t, ts.URL+"/files/pack.bin", fake, nil)
	took := time.Since(t0)
	sameFile(t, p, s.data)
	if filepath.Base(p) != "pack.bin" {
		t.Fatalf("name from URL: %s", p)
	}
	last := snaps[len(snaps)-1]
	if !last.Ranged || !last.Finished {
		t.Fatalf("want ranged+finished, got %+v", last)
	}
	b := map[string]int64{}
	for _, l := range last.Links {
		b[l.Name] = l.Bytes
	}
	t.Logf("took %v, bytes per link %v, cells sample %v", took, b, last.Cells[:20])
	if b["Wi-Fi"] <= b["Wi-Fi 2"] || b["Wi-Fi 2"] <= b["Phone"] {
		t.Fatalf("faster links should carry more: %v", b)
	}
	if b["Phone"] == 0 {
		t.Fatal("slow link was never used")
	}
	// 13 MB/s combined -> ~1s ideal; the best single link alone needs 1.5s.
	if took > 1400*time.Millisecond {
		t.Fatalf("no faster than the best single link: %v", took)
	}
	for _, c := range last.Cells {
		if c < 0 {
			t.Fatal("rope map has holes after finish")
		}
	}
}

func TestNoRangeFallsBackToOneLink(t *testing.T) {
	s, ts := newServer(t, 3<<20)
	s.noRange = true
	p, snaps := run(t, ts.URL+"/x/plain.iso", fake, nil)
	sameFile(t, p, s.data)
	last := snaps[len(snaps)-1]
	if last.Ranged {
		t.Fatal("should report a single stream")
	}
	used := 0
	for _, l := range last.Links {
		if l.Bytes > 0 {
			used++
		}
	}
	if used != 1 {
		t.Fatalf("want exactly one link used, got %d", used)
	}
}

func TestBrokenLinkIsDroppedAndOthersFinish(t *testing.T) {
	s, ts := newServer(t, 6<<20)
	s.rates["127.0.0.1"] = 6 << 20
	s.rates["127.0.0.2"] = 6 << 20
	s.broken["127.0.0.3"] = true
	p, snaps := run(t, ts.URL+"/a.bin", fake, nil)
	sameFile(t, p, s.data)
	last := snaps[len(snaps)-1]
	if st := last.Links[2]; st.Bytes != 0 {
		t.Fatalf("broken link should not have delivered bytes: %+v", st)
	}
}

func TestUnreachableLinkDropsAtProbe(t *testing.T) {
	s, ts := newServer(t, 2<<20)
	ls := append([]links.Link{{Name: "Ghost", IP: "192.0.2.77"}}, fake[:2]...)
	p, snaps := run(t, ts.URL+"/g.bin", ls, nil)
	sameFile(t, p, s.data)
	if st := snaps[len(snaps)-1].Links[0]; st.State != "dropped" {
		t.Fatalf("ghost link should be dropped, got %+v", st)
	}
}

func TestSHA256(t *testing.T) {
	s, ts := newServer(t, 1<<20)
	sum := sha256.Sum256(s.data)
	p, _ := run(t, ts.URL+"/h.bin", fake, func(o *Options) { o.SHA256 = hex.EncodeToString(sum[:]) })
	sameFile(t, p, s.data)

	dir := t.TempDir()
	_, err := Run(context.Background(), Options{URL: ts.URL + "/h.bin", OutDir: dir, Links: fake, SHA256: "00"})
	if err == nil {
		t.Fatal("wrong hash should fail")
	}
}

func TestExistingFileGetsNewName(t *testing.T) {
	s, ts := newServer(t, 300<<10)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "d.bin"), []byte("old"), 0o644)
	p, err := Run(context.Background(), Options{URL: ts.URL + "/d.bin", OutDir: dir, Links: fake})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(p) != "d (2).bin" {
		t.Fatalf("got %s", p)
	}
	sameFile(t, p, s.data)
}

func TestOneLinkOnly(t *testing.T) {
	s, ts := newServer(t, 2<<20)
	p, _ := run(t, ts.URL+"/one.bin", fake[:1], nil)
	sameFile(t, p, s.data)
}

func TestContentRange(t *testing.T) {
	for in, want := range map[string]int64{"bytes 0-0/12345": 12345, "bytes 0-0/*": 0, "junk": 0} {
		got, _ := totalFromContentRange(in)
		if got != want {
			t.Errorf("%q: got %d want %d", in, got, want)
		}
	}
	if cleanName(`..\..\evil:name?.exe`) != "evil_name_.exe" {
		t.Errorf("cleanName: %q", cleanName(`..\..\evil:name?.exe`))
	}
}
