package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	liveReadInterval = 250 * time.Millisecond
	liveStartBuffer  = 64 * 1024
)

type liveCapture struct {
	path    string
	started time.Time
	done    chan struct{}
}

type liveRecordings struct {
	mu       sync.RWMutex
	captures map[string]liveCapture
}

func serveLiveRecordings(port string) (*liveRecordings, func()) {
	addr := net.JoinHostPort("127.0.0.1", port)
	socket, err := net.Listen("tcp", addr)
	if err != nil {
		log.Printf("Live playback unavailable: %v", err)
		return nil, func() {}
	}
	live := &liveRecordings{captures: make(map[string]liveCapture)}
	server := &http.Server{Handler: live.routes(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := server.Serve(socket); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("Live playback stopped: %v", err)
		}
	}()
	log.Printf("Live playback is available at %s", addr)
	return live, func() { _ = server.Close() }
}

func (l *liveRecordings) add(recording recordingFile, started time.Time) func() {
	name := filepath.Base(recording.final)
	capture := liveCapture{path: recording.part, started: started, done: make(chan struct{})}
	l.mu.Lock()
	l.captures[name] = capture
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		delete(l.captures, name)
		close(capture.done)
		l.mu.Unlock()
	}
}

func (l *liveRecordings) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /live", l.list)
	mux.HandleFunc("GET /live/{name}", l.stream)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil || host != "127.0.0.1" {
			http.Error(w, "invalid live playback host", http.StatusBadRequest)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}

func (l *liveRecordings) list(w http.ResponseWriter, r *http.Request) {
	type entry struct {
		Name    string    `json:"name"`
		Started time.Time `json:"started"`
	}
	l.mu.RLock()
	captures := make([]entry, 0, len(l.captures))
	for name, capture := range l.captures {
		if info, err := os.Lstat(capture.path); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			captures = append(captures, entry{Name: name, Started: capture.started})
		}
	}
	l.mu.RUnlock()
	slices.SortFunc(captures, func(a, b entry) int { return b.Started.Compare(a.Started) })
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(captures)
}

func (l *liveRecordings) stream(w http.ResponseWriter, r *http.Request) {
	l.mu.RLock()
	capture, active := l.captures[r.PathValue("name")]
	l.mu.RUnlock()
	if !active {
		http.NotFound(w, r)
		return
	}
	file, err := openLiveFile(capture.path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		http.NotFound(w, r)
		return
	}
	if _, err := file.Seek(max(0, info.Size()-liveStartBuffer), io.SeekStart); err != nil {
		http.Error(w, "cannot open live recording", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "video/mp2t")
	if r.Method == http.MethodHead {
		return
	}
	controller := http.NewResponseController(w)
	ticker := time.NewTicker(liveReadInterval)
	defer ticker.Stop()
	buffer := make([]byte, 32*1024)
	finished := false
	for r.Context().Err() == nil {
		n, err := file.Read(buffer)
		if n > 0 {
			_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if _, err := w.Write(buffer[:n]); err != nil {
				return
			}
			if err := controller.Flush(); err != nil {
				return
			}
		}
		if err == nil {
			continue
		}
		if err != io.EOF || finished {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-capture.done:
			finished = true // Read once more after the writer closes to drain the file.
		case <-ticker.C:
		}
	}
}
