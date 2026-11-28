// Package engine downloads one file over several network links at once.
//
// Each link gets its own HTTP client whose sockets are pinned to that adapter.
// The file is cut into byte ranges (HTTP Range requests, RFC 9110 §14) handed
// out on demand: a connection that finishes asks for the next range, sized to
// its own measured speed, so a fast link simply comes back more often. When no
// fresh ranges are left, an idle connection takes over the far part of the
// slowest range still in flight, so a slow link never holds up the end.
// Servers that ignore Range get one plain stream on the best link.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mild-Solvent/Ropewalk/internal/links"
)

// Options for one download.
type Options struct {
	URL          string
	OutDir       string // folder for the file; ignored when OutFile is set
	OutFile      string // exact output path (optional)
	Links        []links.Link
	ConnsPerLink int           // parallel connections on each link (default 2)
	ChunkTime    time.Duration // how long one range should take on its link (default 2s)
	MinChunk     int64         // default 256 KiB
	MaxChunk     int64         // default 32 MiB
	SHA256       string        // optional expected hash
	OnUpdate     func(Snapshot)
	Every        time.Duration // OnUpdate interval (default 250ms)
	UserAgent    string

	// For tests: build the HTTP client for a link.
	ClientFor func(links.Link) *http.Client
}

// LinkStat is the live state of one strand.
type LinkStat struct {
	Name   string  `json:"name"`
	IP     string  `json:"ip"`
	Bytes  int64   `json:"bytes"`
	Speed  float64 `json:"speed"` // bytes/s, smoothed
	Peak   float64 `json:"peak"`
	Active int     `json:"active"` // connections moving data right now
	State  string  `json:"state"`  // probing, pulling, idle, resting, dropped
	Note   string  `json:"note,omitempty"`
	Ranges int     `json:"ranges"` // ranges completed
}

// Snapshot is what the UI draws.
type Snapshot struct {
	File     string     `json:"file"`
	Path     string     `json:"path"`
	Size     int64      `json:"size"` // -1 when unknown
	Done     int64      `json:"done"`
	Speed    float64    `json:"speed"`
	Elapsed  float64    `json:"elapsed"`
	Ranged   bool       `json:"ranged"`
	Links    []LinkStat `json:"links"`
	Cells    []int8     `json:"cells"` // rope map: link index per cell, -1 empty
	Finished bool       `json:"finished"`
	Err      string     `json:"err,omitempty"`
	Note     string     `json:"note,omitempty"`
	Verified bool       `json:"verified,omitempty"`
}

const cells = 480

// span is one byte range [start,end) owned by one link. pos is the next byte to
// fetch. end can shrink while it runs (stolen tail or a failure).
type span struct {
	start, pos, end int64
	link            int
	running         bool
}

type linkState struct {
	link   links.Link
	client *http.Client
	bytes  atomic.Int64
	active atomic.Int32
	ranges atomic.Int32

	mu      sync.Mutex
	speed   float64
	peak    float64
	last    int64
	state   string
	note    string
	fails   int
	dropped bool
}

type job struct {
	o        Options
	target   string // final URL after redirects
	ranged   bool
	validate string // If-Range value (ETag or Last-Modified)
	size     int64
	file     *os.File
	ls       []*linkState
	start    time.Time

	mu    sync.Mutex
	next  int64 // first byte never handed out
	queue []*span
	spans []*span // every span ever, for the rope map
	done  atomic.Int64
}

var errNoRange = errors.New("server does not take range requests")

// Run downloads the file and returns its path.
func Run(ctx context.Context, o Options) (string, error) {
	if len(o.Links) == 0 {
		return "", errors.New("no network links to use")
	}
	if o.ConnsPerLink <= 0 {
		o.ConnsPerLink = 2
	}
	if o.ChunkTime <= 0 {
		o.ChunkTime = 2 * time.Second
	}
	if o.MinChunk <= 0 {
		o.MinChunk = 256 << 10
	}
	if o.MaxChunk <= 0 {
		o.MaxChunk = 32 << 20
	}
	if o.Every <= 0 {
		o.Every = 250 * time.Millisecond
	}
	if o.UserAgent == "" {
		o.UserAgent = "Ropewalk/1.0"
	}
	if o.ClientFor == nil {
		o.ClientFor = DefaultClient
	}
	j := &job{o: o, start: time.Now(), size: -1}
	for _, l := range o.Links {
		j.ls = append(j.ls, &linkState{link: l, client: o.ClientFor(l), state: "probing"})
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	stopTicker := j.ticker(ctx)
	p, err := j.run(ctx)
	stopTicker()
	snap := j.snapshot()
	snap.Finished = true
	if err != nil {
		snap.Err = err.Error()
	} else if o.SHA256 != "" {
		snap.Verified = true
	}
	if o.OnUpdate != nil {
		o.OnUpdate(snap)
	}
	return p, err
}

// DefaultClient is an HTTP/1.1 client whose sockets leave through link l only.
// HTTP/2 stays off on purpose: one TCP connection per range keeps the links apart.
func DefaultClient(l links.Link) *http.Client {
	tr := &http.Transport{
		Proxy:                 nil, // a proxy would send every link the same way
		DialContext:           l.DialContext,
		ForceAttemptHTTP2:     false,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		DisableCompression:    true,
	}
	return &http.Client{Transport: tr}
}

type probe struct {
	i        int
	resp     *http.Response
	took     time.Duration
	err      error
	size     int64
	ranged   bool
	validate string
}

func (j *job) run(ctx context.Context) (string, error) {
	// 1. Ask every link for byte 0 at the same time. Links that cannot reach the
	// server drop out; the first good answer tells us the size and Range support.
	pr := make(chan probe, len(j.ls))
	pctx, pcancel := context.WithTimeout(ctx, 20*time.Second)
	defer pcancel()
	for i := range j.ls {
		go func(i int) { pr <- j.probe(pctx, i) }(i)
	}
	var best *probe
	var firstErr error
	for range j.ls {
		p := <-pr
		ls := j.ls[p.i]
		if p.err != nil {
			ls.setState("dropped", short(p.err))
			ls.dropped = true
			if firstErr == nil {
				firstErr = p.err
			}
			continue
		}
		ls.setState("idle", fmt.Sprintf("answered in %d ms", p.took.Milliseconds()))
		if best == nil || (p.ranged && !best.ranged) {
			if best != nil && best.resp != nil {
				best.resp.Body.Close()
			}
			pp := p
			best = &pp
		} else if p.resp != nil {
			p.resp.Body.Close()
		}
	}
	if best == nil {
		return "", fmt.Errorf("no link reached the server: %w", firstErr)
	}
	resp := best.resp
	j.target = resp.Request.URL.String()
	j.size = best.size
	j.validate = best.validate

	out, err := j.outPath(resp)
	if err != nil {
		resp.Body.Close()
		return "", err
	}
	part := out + ".ropewalk"
	f, err := os.Create(part)
	if err != nil {
		resp.Body.Close()
		return "", err
	}
	j.file = f
	j.o.OutFile = out

	if !best.ranged || j.size <= 0 {
		err = j.single(ctx, best.i, resp)
	} else {
		resp.Body.Close()
		j.ranged = true
		if err = f.Truncate(j.size); err == nil {
			err = j.parallel(ctx)
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return part, err
	}
	if j.o.SHA256 != "" {
		if err := checkSHA(part, j.o.SHA256); err != nil {
			return part, err
		}
	}
	os.Remove(out)
	if err := os.Rename(part, out); err != nil {
		return part, err
	}
	return out, nil
}

func (j *job) probe(ctx context.Context, i int) probe {
	t0 := time.Now()
	req, err := http.NewRequestWithContext(ctx, "GET", j.o.URL, nil)
	if err != nil {
		return probe{i: i, err: err}
	}
	req.Header.Set("Range", "bytes=0-0")
	req.Header.Set("User-Agent", j.o.UserAgent)
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := j.ls[i].client.Do(req)
	if err != nil {
		return probe{i: i, err: err}
	}
	p := probe{i: i, resp: resp, took: time.Since(t0), size: -1}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if total, ok := totalFromContentRange(resp.Header.Get("Content-Range")); ok {
			p.size, p.ranged = total, true
		}
		if et := resp.Header.Get("ETag"); et != "" && !strings.HasPrefix(et, "W/") {
			p.validate = et
		} else {
			p.validate = resp.Header.Get("Last-Modified")
		}
	case http.StatusOK:
		p.size = resp.ContentLength
	default:
		resp.Body.Close()
		return probe{i: i, err: fmt.Errorf("server said %s", resp.Status)}
	}
	return p
}

func totalFromContentRange(v string) (int64, bool) {
	// "bytes 0-0/12345"
	k := strings.LastIndexByte(v, '/')
	if k < 0 || !strings.HasPrefix(v, "bytes ") {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v[k+1:]), 10, 64)
	return n, err == nil && n > 0
}

// single streams the whole body on one link (no Range support).
func (j *job) single(ctx context.Context, i int, resp *http.Response) error {
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusPartialContent {
		// The server answered the probe with a range but no usable total.
		resp.Body.Close()
		req, _ := http.NewRequestWithContext(ctx, "GET", j.target, nil)
		req.Header.Set("User-Agent", j.o.UserAgent)
		r2, err := j.ls[i].client.Do(req)
		if err != nil {
			return err
		}
		resp = r2
		defer r2.Body.Close()
	}
	if j.size <= 0 && resp.ContentLength > 0 {
		j.size = resp.ContentLength
	}
	ls := j.ls[i]
	for k, o := range j.ls {
		if k != i && !o.dropped {
			o.setState("idle", "server sends one stream only")
		}
	}
	ls.setState("pulling", "single stream: server ignores Range")
	sp := &span{start: 0, pos: 0, end: 1<<62 - 1, link: i, running: true}
	j.mu.Lock()
	j.spans = append(j.spans, sp)
	j.mu.Unlock()
	ls.active.Add(1)
	defer ls.active.Add(-1)
	buf := make([]byte, 128<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := j.file.WriteAt(buf[:n], sp.pos); werr != nil {
				return werr
			}
			j.mu.Lock()
			sp.pos += int64(n)
			j.mu.Unlock()
			ls.bytes.Add(int64(n))
			j.done.Add(int64(n))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("stream broke on %s: %w", ls.link.Name, err)
		}
	}
	j.mu.Lock()
	sp.end, sp.running = sp.pos, false
	j.mu.Unlock()
	if j.size > 0 && j.done.Load() != j.size {
		return fmt.Errorf("got %d of %d bytes", j.done.Load(), j.size)
	}
	j.size = j.done.Load()
	ls.setState("idle", "")
	return nil
}

func (j *job) parallel(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	errc := make(chan error, 1)
	for i, ls := range j.ls {
		if ls.dropped {
			continue
		}
		for c := 0; c < j.o.ConnsPerLink; c++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if err := j.worker(ctx, i); err != nil {
					select {
					case errc <- err:
					default:
					}
					cancel()
				}
			}(i)
		}
	}
	wg.Wait()
	select {
	case err := <-errc:
		return err
	default:
	}
	if err := ctx.Err(); err != nil && j.done.Load() < j.size {
		return err
	}
	if d := j.done.Load(); d != j.size {
		return fmt.Errorf("got %d of %d bytes", d, j.size)
	}
	return nil
}

// errAllDropped ends the job when every link has given up.
var errAllDropped = errors.New("every link failed; the download stopped")

func (j *job) worker(ctx context.Context, i int) error {
	ls := j.ls[i]
	for ctx.Err() == nil {
		if ls.isDropped() {
			if j.allDropped() {
				return errAllDropped
			}
			return nil // the other links finish the job
		}
		sp := j.take(i)
		if sp == nil {
			if j.done.Load() >= j.size {
				return nil
			}
			// Everything left is running elsewhere; stay ready in case it fails.
			select {
			case <-time.After(150 * time.Millisecond):
			case <-ctx.Done():
			}
			continue
		}
		err := j.fetch(ctx, i, sp)
		if err == nil {
			ls.ranges.Add(1)
			ls.mu.Lock()
			ls.fails = 0
			ls.mu.Unlock()
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errNoRange) {
			return err
		}
		j.giveBack(sp)
		ls.mu.Lock()
		ls.fails++
		fails := ls.fails
		ls.mu.Unlock()
		if fails >= 6 {
			ls.mu.Lock()
			ls.dropped = true
			ls.mu.Unlock()
			ls.setState("dropped", short(err))
			if j.allDropped() {
				return errAllDropped
			}
			return nil
		}
		ls.setState("resting", short(err))
		wait := time.Duration(1<<min(fails, 4)) * 500 * time.Millisecond
		select {
		case <-time.After(wait):
		case <-ctx.Done():
		}
	}
	return nil
}

func (ls *linkState) isDropped() bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.dropped
}

func (j *job) allDropped() bool {
	for _, ls := range j.ls {
		if !ls.isDropped() {
			return false
		}
	}
	return true
}

// chunkFor sizes the next range so it takes about ChunkTime on this link.
func (j *job) chunkFor(i int) int64 {
	ls := j.ls[i]
	ls.mu.Lock()
	sp := ls.speed
	ls.mu.Unlock()
	per := sp / float64(j.o.ConnsPerLink)
	n := int64(per * j.o.ChunkTime.Seconds())
	if sp == 0 {
		n = 1 << 20
	}
	return max(j.o.MinChunk, min(n, j.o.MaxChunk))
}

// take hands link i its next range: a returned piece first, then fresh bytes,
// then the far half of the range that will finish last.
func (j *job) take(i int) *span {
	want := j.chunkFor(i)
	j.mu.Lock()
	defer j.mu.Unlock()
	if n := len(j.queue); n > 0 {
		sp := j.queue[n-1]
		j.queue = j.queue[:n-1]
		if sp.end-sp.pos > want*2 { // too big for this link: keep the rest queued
			rest := &span{start: sp.pos + want, pos: sp.pos + want, end: sp.end, link: -1}
			sp.end = rest.start
			j.queue = append(j.queue, rest)
			j.spans = append(j.spans, rest)
		}
		sp.link, sp.running = i, true
		return sp
	}
	if j.next < j.size {
		end := min(j.next+want, j.size)
		if j.size-end < j.o.MinChunk { // don't leave a crumb behind
			end = j.size
		}
		sp := &span{start: j.next, pos: j.next, end: end, link: i, running: true}
		j.next = end
		j.spans = append(j.spans, sp)
		return sp
	}
	return j.steal(i)
}

// steal splits the running range with the longest time left. The thief gets the
// far part, sized so both links should finish together. Caller holds j.mu.
func (j *job) steal(i int) *span {
	mySpeed := j.ls[i].speedNow() / float64(j.o.ConnsPerLink)
	var victim *span
	var worst float64
	for _, sp := range j.spans {
		if !sp.running || sp.link == i {
			continue
		}
		left := sp.end - sp.pos
		if left < 2*j.o.MinChunk {
			continue
		}
		v := j.ls[sp.link].speedNow() / float64(j.o.ConnsPerLink)
		eta := float64(left) / max(v, 1)
		if eta > worst {
			worst, victim = eta, sp
		}
	}
	if victim == nil {
		return nil
	}
	left := victim.end - victim.pos
	vSpeed := j.ls[victim.link].speedNow() / float64(j.o.ConnsPerLink)
	// Only worth it if the thief would beat the owner on the tail.
	if mySpeed > 0 && vSpeed > 0 {
		mine := mySpeed / (mySpeed + vSpeed)
		if float64(left)/mySpeed > float64(left)/vSpeed && worst < 2 {
			return nil
		}
		cut := victim.pos + int64(float64(left)*(1-mine))
		cut = max(cut, victim.pos+j.o.MinChunk)
		if victim.end-cut < j.o.MinChunk {
			return nil
		}
		sp := &span{start: cut, pos: cut, end: victim.end, link: i, running: true}
		victim.end = cut
		j.spans = append(j.spans, sp)
		return sp
	}
	cut := victim.pos + left/2
	sp := &span{start: cut, pos: cut, end: victim.end, link: i, running: true}
	victim.end = cut
	j.spans = append(j.spans, sp)
	return sp
}

// giveBack returns the unfetched part of a failed range to the queue.
func (j *job) giveBack(sp *span) {
	j.mu.Lock()
	defer j.mu.Unlock()
	sp.running = false
	if sp.pos >= sp.end {
		return
	}
	rest := &span{start: sp.pos, pos: sp.pos, end: sp.end, link: -1}
	sp.end = sp.pos
	j.queue = append(j.queue, rest)
	j.spans = append(j.spans, rest)
}

func (j *job) fetch(ctx context.Context, i int, sp *span) error {
	ls := j.ls[i]
	j.mu.Lock()
	from, to := sp.pos, sp.end
	j.mu.Unlock()
	if from >= to {
		j.finish(sp)
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, "GET", j.target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to-1))
	req.Header.Set("User-Agent", j.o.UserAgent)
	req.Header.Set("Accept-Encoding", "identity")
	if j.validate != "" {
		req.Header.Set("If-Range", j.validate)
	}
	resp, err := ls.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && from == 0 && to == j.size {
		// whole file asked for: a 200 is fine
	} else if resp.StatusCode != http.StatusPartialContent {
		if resp.StatusCode == http.StatusOK {
			return fmt.Errorf("%w (the file changed on the server or a mirror ignores Range)", errNoRange)
		}
		return fmt.Errorf("server said %s", resp.Status)
	}
	ls.active.Add(1)
	ls.setState("pulling", "")
	defer ls.active.Add(-1)

	buf := make([]byte, 64<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			j.mu.Lock()
			allowed := sp.end - sp.pos
			at := sp.pos
			w := min(int64(n), allowed)
			sp.pos += w
			j.mu.Unlock()
			if w > 0 {
				if _, werr := j.file.WriteAt(buf[:w], at); werr != nil {
					return werr
				}
				ls.bytes.Add(w)
				j.done.Add(w)
			}
			if w < int64(n) || sp.pos >= sp.end {
				break // range done, or its tail was taken by another link
			}
		}
		if rerr != nil {
			j.mu.Lock()
			left := sp.end - sp.pos
			j.mu.Unlock()
			if left <= 0 {
				break
			}
			if rerr == io.EOF {
				return fmt.Errorf("server ended the range %d bytes early", left)
			}
			return rerr
		}
		j.mu.Lock()
		over := sp.pos >= sp.end
		j.mu.Unlock()
		if over {
			break
		}
	}
	j.finish(sp)
	return nil
}

func (j *job) finish(sp *span) {
	j.mu.Lock()
	sp.running = false
	j.mu.Unlock()
}

func (ls *linkState) setState(s, note string) {
	ls.mu.Lock()
	if !ls.dropped || s == "dropped" {
		ls.state = s
		if note != "" || s != "pulling" {
			ls.note = note
		}
	}
	ls.mu.Unlock()
}

func (ls *linkState) speedNow() float64 {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.speed
}

func (j *job) ticker(ctx context.Context) func() {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(j.o.Every)
		defer t.Stop()
		lastT := time.Now()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case now := <-t.C:
				dt := now.Sub(lastT).Seconds()
				lastT = now
				for _, ls := range j.ls {
					b := ls.bytes.Load()
					ls.mu.Lock()
					inst := float64(b-ls.last) / dt
					ls.last = b
					if ls.speed == 0 {
						ls.speed = inst
					} else {
						ls.speed = 0.7*ls.speed + 0.3*inst
					}
					ls.peak = max(ls.peak, ls.speed)
					if ls.active.Load() == 0 && ls.state == "pulling" {
						ls.state = "idle"
					}
					ls.mu.Unlock()
				}
				if j.o.OnUpdate != nil {
					j.o.OnUpdate(j.snapshot())
				}
			}
		}
	}()
	return func() { close(stop); <-done }
}

func (j *job) snapshot() Snapshot {
	s := Snapshot{
		File:    filepath.Base(j.o.OutFile),
		Path:    j.o.OutFile,
		Size:    j.size,
		Done:    j.done.Load(),
		Elapsed: time.Since(j.start).Seconds(),
		Note:    "",
	}
	for _, ls := range j.ls {
		ls.mu.Lock()
		st := LinkStat{Name: ls.link.Name, IP: ls.link.IP, Bytes: ls.bytes.Load(), Speed: ls.speed,
			Peak: ls.peak, Active: int(ls.active.Load()), State: ls.state, Note: ls.note, Ranges: int(ls.ranges.Load())}
		ls.mu.Unlock()
		s.Speed += st.Speed
		s.Links = append(s.Links, st)
	}
	j.mu.Lock()
	s.Ranged = j.ranged
	size := j.size
	if size <= 0 {
		size = max(j.done.Load(), 1)
	}
	type seg struct {
		a, b int64
		l    int
	}
	segs := make([]seg, 0, len(j.spans))
	for _, sp := range j.spans {
		if sp.pos > sp.start && sp.link >= 0 {
			segs = append(segs, seg{sp.start, sp.pos, sp.link})
		}
	}
	j.mu.Unlock()
	sort.Slice(segs, func(a, b int) bool { return segs[a].a < segs[b].a })
	s.Cells = make([]int8, cells)
	for c := range s.Cells {
		mid := int64((float64(c) + 0.5) / cells * float64(size))
		k := sort.Search(len(segs), func(x int) bool { return segs[x].a > mid }) - 1
		s.Cells[c] = -1
		if k >= 0 && mid < segs[k].b {
			s.Cells[c] = int8(segs[k].l)
		}
	}
	return s
}

func (j *job) outPath(resp *http.Response) (string, error) {
	if j.o.OutFile != "" {
		return j.o.OutFile, nil
	}
	name := ""
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			name = params["filename"]
		}
	}
	if name == "" {
		if u, err := url.Parse(j.target); err == nil {
			name = path.Base(u.Path)
		}
	}
	name = cleanName(name)
	dir := j.o.OutDir
	if dir == "" {
		dir = "."
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for k := 2; ; k++ {
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			return p, nil
		}
		p = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, k, ext))
	}
}

func cleanName(n string) string {
	n = filepath.Base(strings.ReplaceAll(n, "\\", "/"))
	n = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"/\|?*`, r) || r < 32 {
			return '_'
		}
		return r
	}, n)
	n = strings.Trim(n, ". ")
	if n == "" || n == "_" {
		n = "download"
	}
	return n
}

func checkSHA(p, want string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, strings.TrimSpace(want)) {
		return fmt.Errorf("SHA-256 mismatch: got %s", got)
	}
	return nil
}

func short(err error) string {
	s := err.Error()
	if len(s) > 90 {
		s = s[:90] + "…"
	}
	return s
}
