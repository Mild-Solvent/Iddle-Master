// Package ui serves Ropewalk's window: a local page on 127.0.0.1 opened as an
// app window (Edge --app on Windows), fed by Server-Sent Events.
package ui

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/Mild-Solvent/Ropewalk/internal/engine"
	"github.com/Mild-Solvent/Ropewalk/internal/links"
)

//go:embed web
var webFS embed.FS

type laid struct {
	File    string  `json:"file"`
	Path    string  `json:"path"`
	Size    int64   `json:"size"`
	Seconds float64 `json:"seconds"`
	Gain    float64 `json:"gain"` // average speed / best single link average
	Err     string  `json:"err,omitempty"`
	Strands int     `json:"strands"`
}

type app struct {
	mu      sync.Mutex
	cancel  context.CancelFunc
	last    *engine.Snapshot
	subs    map[chan []byte]struct{}
	history []laid
	seen    time.Time // last time a window was connected
	version string
}

// Serve starts the window and blocks until it has been closed for a while.
func Serve(version string, openWindow bool) error {
	a := &app{subs: map[chan []byte]struct{}{}, seen: time.Now(), version: version}
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServer(http.FS(sub)))
	mux.HandleFunc("/api/hello", a.hello)
	mux.HandleFunc("/api/links", a.links)
	mux.HandleFunc("/api/start", a.start)
	mux.HandleFunc("/api/cancel", a.stop)
	mux.HandleFunc("/api/events", a.events)
	mux.HandleFunc("/api/reveal", a.reveal)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://%s/", ln.Addr())
	fmt.Println("Ropewalk window:", url)
	srv := &http.Server{Handler: guard(mux), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	if openWindow {
		Open(url)
	}
	// Quit once no window has been connected for 20 s and nothing is running.
	for {
		time.Sleep(2 * time.Second)
		a.mu.Lock()
		idle := len(a.subs) == 0 && a.cancel == nil && time.Since(a.seen) > 20*time.Second
		a.mu.Unlock()
		if idle {
			ctx, c := context.WithTimeout(context.Background(), 2*time.Second)
			srv.Shutdown(ctx)
			c()
			return nil
		}
	}
}

// guard rejects requests from other sites (DNS rebinding, CSRF from a web page).
func guard(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.Host)
		if host != "127.0.0.1" {
			http.Error(w, "local only", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
			http.Error(w, "local only", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (a *app) hello(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	writeJSON(w, map[string]any{"version": a.version, "dir": DefaultDir(), "history": a.history})
}

func (a *app) links(w http.ResponseWriter, r *http.Request) {
	ls, err := links.List()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	writeJSON(w, ls)
}

type startReq struct {
	URL   string   `json:"url"`
	Dir   string   `json:"dir"`
	Links []string `json:"links"` // adapter names
	Conns int      `json:"conns"`
	SHA   string   `json:"sha256"`
}

func (a *app) start(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST", 405)
		return
	}
	var q startReq
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil || q.URL == "" {
		http.Error(w, "need a link to a file", 400)
		return
	}
	all, err := links.List()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	use, err := links.Select(all, q.Links)
	if err != nil || len(use) == 0 {
		http.Error(w, "pick at least one network", 400)
		return
	}
	a.mu.Lock()
	if a.cancel != nil {
		a.mu.Unlock()
		http.Error(w, "a rope is already being laid", 409)
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.cancel = cancel
	a.mu.Unlock()
	dir := q.Dir
	if dir == "" {
		dir = DefaultDir()
	}
	go func() {
		var best float64
		var final engine.Snapshot
		_, err := engine.Run(ctx, engine.Options{
			URL: q.URL, OutDir: dir, Links: use, ConnsPerLink: q.Conns, SHA256: q.SHA,
			OnUpdate: func(s engine.Snapshot) {
				for _, l := range s.Links {
					best = max(best, l.Peak)
				}
				final = s
				a.publish(s)
			},
		})
		h := laid{File: final.File, Path: final.Path, Size: final.Done, Seconds: final.Elapsed}
		for _, l := range final.Links {
			if l.Bytes > 0 {
				h.Strands++
			}
		}
		if err != nil {
			h.Err = err.Error()
		} else if best > 0 && final.Elapsed > 0 {
			h.Gain = float64(final.Done) / final.Elapsed / best
		}
		a.mu.Lock()
		a.cancel = nil
		a.history = append([]laid{h}, a.history...)
		if len(a.history) > 12 {
			a.history = a.history[:12]
		}
		a.mu.Unlock()
		a.broadcast("laid", h)
	}()
	writeJSON(w, map[string]any{"ok": true, "dir": dir})
}

func (a *app) stop(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	if a.cancel != nil {
		a.cancel()
	}
	a.mu.Unlock()
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *app) publish(s engine.Snapshot) {
	a.mu.Lock()
	a.last = &s
	a.mu.Unlock()
	a.broadcast("rope", s)
}

func (a *app) broadcast(kind string, v any) {
	b, _ := json.Marshal(v)
	msg := []byte(fmt.Sprintf("event: %s\ndata: %s\n\n", kind, b))
	a.mu.Lock()
	defer a.mu.Unlock()
	for c := range a.subs {
		select {
		case c <- msg:
		default: // slow window: skip a frame
		}
	}
}

func (a *app) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	c := make(chan []byte, 16)
	a.mu.Lock()
	a.subs[c] = struct{}{}
	a.seen = time.Now()
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.subs, c)
		a.seen = time.Now()
		a.mu.Unlock()
	}()
	fmt.Fprint(w, ": hello\n\n")
	fl.Flush()
	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case m := <-c:
			w.Write(m)
			fl.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}

func (a *app) reveal(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	a.mu.Lock()
	ok := false
	for _, h := range a.history {
		if h.Path == p {
			ok = true
		}
	}
	a.mu.Unlock()
	if !ok {
		http.Error(w, "unknown file", 404)
		return
	}
	if runtime.GOOS == "windows" {
		exec.Command("explorer", "/select,", p).Start()
	} else {
		exec.Command("xdg-open", filepath.Dir(p)).Start()
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// DefaultDir is the user's Downloads folder.
func DefaultDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	d := filepath.Join(home, "Downloads")
	if _, err := os.Stat(d); errors.Is(err, os.ErrNotExist) {
		return home
	}
	return d
}

// Open shows url as an app window: Edge in --app mode on Windows (no tabs or
// address bar), else the default browser.
func Open(url string) {
	switch runtime.GOOS {
	case "windows":
		for _, p := range []string{
			os.Getenv("ProgramFiles(x86)") + `\Microsoft\Edge\Application\msedge.exe`,
			os.Getenv("ProgramFiles") + `\Microsoft\Edge\Application\msedge.exe`,
		} {
			if _, err := os.Stat(p); err == nil {
				if exec.Command(p, "--app="+url, "--window-size=1120,820").Start() == nil {
					return
				}
			}
		}
		exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		exec.Command("open", url).Start()
	default:
		exec.Command("xdg-open", url).Start()
	}
}
