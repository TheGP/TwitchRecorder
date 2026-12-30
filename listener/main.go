package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed web/*
var webFiles embed.FS

type config struct {
	ArchiveRemote    string `json:"archive_remote,omitempty"`
	ArchiveEvict     bool   `json:"archive_evict,omitempty"`
	LiveRecorderPort int    `json:"live_recorder_port,omitempty"`
	MediaDir         string `json:"media_dir"`
	ListenAddr       string `json:"listen_addr"`
	LANListenAddr    string `json:"lan_listen_addr,omitempty"`
	LANPasswordHash  string `json:"lan_password_hash,omitempty"`
	LANCertFile      string `json:"lan_cert_file,omitempty"`
	LANKeyFile       string `json:"lan_key_file,omitempty"`
}

type recording struct {
	Remote        bool          `json:"remote,omitempty"`
	Archived      bool          `json:"archived,omitempty"`
	Live          bool          `json:"live,omitempty"`
	Name          string        `json:"name"`
	Size          int64         `json:"size"`
	Modified      time.Time     `json:"modified"`
	Watched       bool          `json:"watched"`
	Favorite      bool          `json:"favorite"`
	Progress      float64       `json:"progress,omitempty"`
	ProgressStamp progressStamp `json:"progress_stamp"`
	HasChat       bool          `json:"has_chat"`
	Bookmarks     []bookmark    `json:"bookmarks,omitempty"`
}

type mediaInfo struct {
	hasAudio bool
	audio    *fragmentAudio
	Kind     string  `json:"kind"`
	Duration float64 `json:"duration"`
}

type probeVersion struct {
	key      string
	size     int64
	modified time.Time
	hash     string
}

type pendingProbe struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	info    mediaInfo
	err     error
}

type cachedInfo struct {
	hash     string
	size     int64
	modified time.Time
	info     mediaInfo
}

func (c cachedInfo) matches(entry archiveEntry) bool {
	return c.size == entry.Size && c.modified.Equal(entry.ModTime) && c.hash == entry.Hashes["MD5"]
}

type avatarInfo struct {
	url     string
	expires time.Time
}

var progressClientID = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

var twitchLogin = regexp.MustCompile(`^[a-z0-9_]{1,25}$`)
var imageTag = regexp.MustCompile(`(?i)<meta\b[^>]*\b(?:property|name)=["'](?:og:image|twitter:image)["'][^>]*>`)
var imageContent = regexp.MustCompile(`(?i)\bcontent=["']([^"']+)["']`)

type watchedFile struct {
	HistoryID      string                   `json:"history_id,omitempty"`
	History        map[string]historyEntry  `json:"history,omitempty"`
	ArchiveBatch   string                   `json:"archive_batch,omitempty"`
	Watched        map[string]bool          `json:"watched"`
	Progress       map[string]float64       `json:"progress,omitempty"`
	ProgressStamps map[string]progressStamp `json:"progress_stamps,omitempty"`
	Favorites      map[string]bool          `json:"favorites,omitempty"`
	Bookmarks      map[string][]bookmark    `json:"bookmarks,omitempty"`
}

type progressStamp struct {
	Revision uint64 `json:"revision"`
	Client   string `json:"client"`
	Sequence uint64 `json:"sequence"`
}

var errStaleProgress = errors.New("newer listening progress is already saved; reload the player")

type watchedStore struct {
	mu   sync.Mutex
	path string
	data watchedFile
}

type app struct {
	downloadMu       sync.Mutex
	downloadRevision string
	downloadNames    []string
	archive          *driveArchive
	archiveEvict     bool
	restoreMu        sync.Mutex
	restoring        map[string]bool
	liveRecorderPort int
	recordingMu      sync.Mutex // Serializes favorite changes with deletion.
	dir              string
	ffmpeg           string
	ffprobe          string
	store            *watchedStore
	metaMu           sync.Mutex
	meta             map[string]cachedInfo
	probes           map[probeVersion]*pendingProbe
	avatarMu         sync.Mutex
	avatars          map[string]avatarInfo
}

func main() {
	configPath := flag.String("config", "config.json", "path to listener config")
	flag.Parse()
	absoluteConfig, err := filepath.Abs(*configPath)
	if err != nil {
		log.Fatal(err)
	}
	logFile, err := os.OpenFile(filepath.Join(filepath.Dir(absoluteConfig), "listener.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		log.Fatal(err)
	}
	log.SetOutput(logFile)
	if err := run(absoluteConfig); err != nil {
		log.Print(err)
		logFile.Close()
		os.Exit(1)
	}
	logFile.Close()
}

func run(configPath string) error {
	rawConfig, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read %s: %w", configPath, err)
	}
	var cfg config
	if err := json.Unmarshal(rawConfig, &cfg); err != nil {
		return fmt.Errorf("parse listener config: %w", err)
	}
	if cfg.MediaDir == "" || cfg.ListenAddr == "" {
		return errors.New("media_dir and listen_addr are required")
	}
	if cfg.LiveRecorderPort < 0 || cfg.LiveRecorderPort > 65535 {
		return errors.New("live_recorder_port must be a port number from 1 to 65535, or 0 to disable live playback")
	}
	addresses, err := listenAddresses(cfg)
	if err != nil {
		return err
	}
	mediaDir, err := filepath.Abs(cfg.MediaDir)
	if err != nil {
		return err
	}
	dirInfo, err := os.Stat(mediaDir)
	if err != nil || !dirInfo.IsDir() {
		return fmt.Errorf("media folder is unavailable: %s", mediaDir)
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return errors.New("FFmpeg is required on PATH")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		return errors.New("FFprobe is required on PATH")
	}
	store, err := loadWatched(filepath.Join(filepath.Dir(configPath), "state.json"))
	if err != nil {
		return err
	}
	serverApp := &app{liveRecorderPort: cfg.LiveRecorderPort, dir: mediaDir, ffmpeg: ffmpeg, ffprobe: ffprobe, store: store, meta: make(map[string]cachedInfo)}
	if cfg.ArchiveRemote != "" {
		serverApp.archive, err = newDriveArchive(cfg.ArchiveRemote)
		if err != nil {
			return err
		}
		serverApp.archive.loadFormats(filepath.Join(filepath.Dir(configPath), "archive-formats.json"))
		serverApp.archiveEvict = cfg.ArchiveEvict
	}
	mux, err := serverApp.routes()
	if err != nil {
		return err
	}
	var lanTLS *tls.Config
	var lanHandler http.Handler = mux
	if cfg.LANPasswordHash != "" {
		lanHandler, err = newLANPasswordGate(cfg.LANPasswordHash, mux)
		if err != nil {
			return fmt.Errorf("LAN password configuration: %w", err)
		}
		certificate, err := tls.LoadX509KeyPair(cfg.LANCertFile, cfg.LANKeyFile)
		if err != nil {
			return fmt.Errorf("protected LAN access requires a TLS certificate and key: %w", err)
		}
		lanTLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}
	}
	listeners := make([]net.Listener, 0, len(addresses))
	defer func() {
		for _, listener := range listeners {
			listener.Close()
		}
	}()
	for i, addr := range addresses {
		listener, err := net.Listen("tcp", addr)
		if err != nil {
			if i > 0 {
				log.Printf("LAN player unavailable at %s: %v", addr, err)
				continue
			}
			return fmt.Errorf("listen at %s: %w", addr, err)
		}
		listeners = append(listeners, listener)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if serverApp.archive != nil {
		serverApp.archive.base = "http://" + listeners[0].Addr().String()
		defer serverApp.archive.stopFormats(2 * time.Second)
		defer serverApp.archive.server.stop()
		go serverApp.archiveLoop(ctx)
		if remote, folder, _ := strings.Cut(serverApp.archive.folder, ":"); folder == "TwitchRecorder" {
			go serverApp.historyLoop(ctx, remote+":")
		}
	}
	serverErrors := make(chan error, len(listeners))
	for i, listener := range listeners {
		addr := listener.Addr().String()
		handler := http.Handler(mux)
		scheme := "http"
		if i > 0 && lanTLS != nil {
			listener = tls.NewListener(listener, lanTLS)
			handler = lanHandler
			scheme = "https"
		}
		server := &http.Server{
			Addr:              addr,
			Handler:           localHostOnly(addr, handler),
			ReadHeaderTimeout: 5 * time.Second,
		}
		log.Printf("Listening at %s://%s; media folder %s", scheme, addr, mediaDir)
		go func() { serverErrors <- server.Serve(listener) }()
	}
	select {
	case err := <-serverErrors:
		return err
	case <-ctx.Done():
		return nil
	}
}

func listenAddresses(cfg config) ([]string, error) {
	host, _, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return nil, errors.New("listen_addr must use a loopback IP, for example 127.0.0.1:8787")
	}
	addresses := []string{cfg.ListenAddr}
	if cfg.LANListenAddr != "" {
		host, _, err = net.SplitHostPort(cfg.LANListenAddr)
		if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsPrivate() {
			return nil, errors.New("lan_listen_addr must use this computer's private LAN IP, for example 192.168.1.10:8787")
		}
		addresses = append(addresses, cfg.LANListenAddr)
	}
	return addresses, nil
}

func localHostOnly(addr string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != addr {
			http.Error(w, "invalid host", http.StatusForbidden)
			return
		}
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		ip := net.ParseIP(host)
		if err != nil || ip == nil || (!ip.IsLoopback() && !ip.IsPrivate()) {
			http.Error(w, "local network access only", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			if origin := r.Header.Get("Origin"); origin != "" && origin != scheme+"://"+addr {
				http.Error(w, "cross-origin writes are not allowed", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (a *app) routes() (http.Handler, error) {
	staticFiles, err := fs.Sub(webFiles, "web")
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServer(http.FS(staticFiles)))
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /api/recordings", a.listHandler)
	mux.HandleFunc("GET /api/downloads", a.downloadsHandler)
	mux.HandleFunc("GET /api/archive/media/{name}", a.archiveMediaHandler)
	mux.HandleFunc("POST /api/recordings/{name}/download", a.restoreHandler)
	mux.HandleFunc("GET /api/live/{name}/stream", a.liveStreamHandler)
	mux.HandleFunc("PATCH /api/watched", a.watchedHandler)
	mux.HandleFunc("PATCH /api/progress", a.progressHandler)
	mux.HandleFunc("PATCH /api/favorites", a.favoriteHandler)
	mux.HandleFunc("GET /api/recordings/{name}/info", a.infoHandler)
	mux.HandleFunc("GET /api/recordings/{name}/chat", a.chatHandler)
	mux.HandleFunc("GET /api/recordings/{name}/stream", a.streamHandler)
	mux.HandleFunc("GET /api/recordings/{name}/bookmarks", a.bookmarkHandler)
	mux.HandleFunc("POST /api/recordings/{name}/bookmarks", a.bookmarkHandler)
	mux.HandleFunc("DELETE /api/recordings/{name}/bookmarks/{id}", a.bookmarkHandler)
	mux.HandleFunc("GET /api/avatars/{login}", a.avatarHandler)
	mux.HandleFunc("DELETE /api/recordings/{name}", a.deleteHandler)
	return mux, nil
}

// The transfer script publishes verified files by renaming their .download copies.
func (a *app) downloadsHandler(w http.ResponseWriter, r *http.Request) {
	revision, names, err := a.downloads()
	if err != nil {
		http.Error(w, "cannot read media folder", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	active := make(map[string]int64)
	for _, name := range names {
		stat, err := os.Lstat(filepath.Join(a.dir, name+".download"))
		if err == nil && stat.Mode().IsRegular() && time.Since(stat.ModTime()) < 5*time.Minute {
			active[name] = stat.Size()
		}
	}
	writeJSON(w, map[string]any{"revision": revision, "active": active})
}

// Directory timestamps track renames, but writes only update the file itself.
// Share the immutable list across tabs and keep tracking stalled files.
func (a *app) downloads() (string, []string, error) {
	a.downloadMu.Lock()
	defer a.downloadMu.Unlock()
	info, err := os.Stat(a.dir)
	if err != nil {
		return "", nil, err
	}
	revision := strconv.FormatInt(info.ModTime().UnixNano(), 10)
	if revision != a.downloadRevision {
		dir, err := os.Open(a.dir)
		if err != nil {
			return "", nil, err
		}
		defer dir.Close()
		var names []string
		for {
			entries, err := dir.Readdirnames(64)
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", nil, err
			}
			for _, entry := range entries {
				name, ok := strings.CutSuffix(entry, ".download")
				if !ok {
					continue
				}
				base, chat := strings.CutSuffix(name, ".chat.jsonl")
				if validName(name) || chat && validName(base+".ts") {
					names = append(names, name)
				}
			}
		}
		a.downloadNames, a.downloadRevision = names, revision
	}
	return revision, a.downloadNames, nil
}

func (a *app) localFiles() ([]recording, error) {
	entries, err := os.ReadDir(a.dir)
	if err != nil {
		return nil, err
	}
	files := make([]recording, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !validName(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		chatInfo, chatErr := os.Lstat(chatPath(filepath.Join(a.dir, name)))
		hasChat := chatErr == nil && chatInfo.Mode().IsRegular()
		files = append(files, a.recording(name, info.Size(), info.ModTime(), hasChat))
	}
	sortRecordings(files)
	return files, nil
}

func (a *app) recording(name string, size int64, modified time.Time, hasChat bool) recording {
	watched, progress, stamp := a.store.status(name)
	return recording{Name: name, Size: size, Modified: modified, Watched: watched, Favorite: a.store.isFavorite(name), Progress: progress, ProgressStamp: stamp, HasChat: hasChat, Bookmarks: a.store.bookmarks(name)}
}

func (a *app) files() ([]recording, error) {
	files, err := a.localFiles()
	if err != nil || a.archive == nil {
		return files, err
	}
	archived := a.archive.entries()
	local := make(map[string]bool, len(files))
	for i := range files {
		name := files[i].Name
		local[name] = true
		_, files[i].Archived = archived[name]
		_, cloudChat := archived[chatPath(name)]
		files[i].HasChat = files[i].HasChat || cloudChat
	}
	for name, entry := range archived {
		if !validName(name) || local[name] {
			continue
		}
		_, hasChat := archived[chatPath(name)]
		item := a.recording(name, entry.Size, entry.ModTime, hasChat)
		item.Remote = true
		item.Archived = true
		files = append(files, item)
	}
	sortRecordings(files)
	return files, nil
}

func sortRecordings(files []recording) {
	sort.Slice(files, func(i, j int) bool {
		if files[i].Modified.Equal(files[j].Modified) {
			return files[i].Name < files[j].Name
		}
		return files[i].Modified.After(files[j].Modified)
	})
}

func validName(name string) bool {
	if !strings.EqualFold(filepath.Ext(name), ".ts") || len(name) < 4 {
		return false
	}
	for _, char := range strings.TrimSuffix(name, filepath.Ext(name)) {
		if !((char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '_' || char == '-') {
			return false
		}
	}
	return true
}

func (a *app) file(name string) (string, os.FileInfo, error) {
	if !validName(name) {
		return "", nil, os.ErrNotExist
	}
	path := filepath.Join(a.dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, os.ErrNotExist
	}
	return path, info, nil
}

func (a *app) listHandler(w http.ResponseWriter, r *http.Request) {
	files, err := a.files()
	if err != nil {
		http.Error(w, "cannot read media folder", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	result := map[string]any{"folder": a.dir, "recordings": files}
	if a.archive != nil && a.archive.unavailable() {
		result["archive_unavailable"] = true
	}
	if a.liveRecorderPort != 0 {
		live, err := a.listLive(r.Context())
		if err != nil {
			result["live_unavailable"] = true
		}
		known := make(map[string]bool, len(files))
		for _, file := range files {
			known[file.Name] = true
		}
		for _, file := range live {
			if !known[file.Name] {
				files = append(files, file)
				known[file.Name] = true
			}
		}
		result["recordings"] = files
	}
	writeJSON(w, result)
}

func (a *app) deleteHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if r.URL.Query().Get("local") == "1" {
		a.removeLocalArchiveCopy(w, r, name)
		return
	}
	a.recordingMu.Lock()
	defer a.recordingMu.Unlock()
	path, _, err := a.file(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if a.store.isFavorite(name) {
		http.Error(w, "favorite recordings are protected; remove the star before deleting", http.StatusConflict)
		return
	}
	if status, err := a.removeUnarchivedFiles(name, path); err != nil {
		http.Error(w, err.Error(), status)
		return
	}
	a.metaMu.Lock()
	delete(a.meta, name)
	a.metaMu.Unlock()
	if err := a.store.remove(name); err != nil {
		log.Printf("Deleted %s but could not clear its saved status: %v", name, err)
	}
	writeJSON(w, map[string]bool{"deleted": true})
}

// Keep the catalog stable through both unlinks, then release it before taking metaMu.
func (a *app) removeUnarchivedFiles(name, path string) (int, error) {
	if a.archive != nil {
		a.archive.mu.RLock()
		defer a.archive.mu.RUnlock()
		if a.archive.files == nil || a.archive.stale {
			return http.StatusConflict, errors.New("Drive listing unavailable; local copy kept")
		}
		if _, archived := a.archive.files[name]; archived {
			return http.StatusConflict, errors.New("use Remove local copy for archived recordings")
		}
	}
	if err := os.Remove(path); err != nil {
		log.Printf("Delete failed for %s: %v", name, err)
		return http.StatusInternalServerError, errors.New("cannot delete recording")
	}
	sidecar := chatPath(path)
	if info, err := os.Lstat(sidecar); err == nil {
		if info.Mode().IsRegular() {
			if err := os.Remove(sidecar); err != nil {
				log.Printf("Deleted %s but could not delete its chat sidecar: %v", name, err)
			}
		} else {
			log.Printf("Deleted %s but kept non-regular chat sidecar %s", name, sidecar)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Printf("Deleted %s but could not inspect its chat sidecar: %v", name, err)
	}
	return http.StatusOK, nil
}

func chatPath(mediaPath string) string {
	return strings.TrimSuffix(mediaPath, filepath.Ext(mediaPath)) + ".chat.jsonl"
}

func (a *app) chatHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !a.hasRecording(name) {
		http.NotFound(w, r)
		return
	}
	sidecar := chatPath(filepath.Join(a.dir, name))
	entry, err := os.Lstat(sidecar)
	if errors.Is(err, os.ErrNotExist) && a.archive != nil {
		a.serveArchive(w, r, chatPath(name), "application/x-ndjson; charset=utf-8")
		return
	}
	if err != nil || !entry.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(sidecar)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(entry, info) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, filepath.Base(sidecar), info.ModTime(), file)
}

func (a *app) watchedHandler(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Names   []string `json:"names"`
		All     bool     `json:"all"`
		Watched bool     `json:"watched"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	var names []string
	if request.All {
		files, err := a.files()
		if err != nil {
			http.Error(w, "cannot read media folder", http.StatusInternalServerError)
			return
		}
		for _, file := range files {
			names = append(names, file.Name)
		}
	} else {
		if len(request.Names) == 0 {
			http.Error(w, "select at least one recording", http.StatusBadRequest)
			return
		}
		for _, name := range request.Names {
			if !a.hasRecording(name) {
				http.Error(w, "recording not found", http.StatusBadRequest)
				return
			}
		}
		names = request.Names
	}
	if err := a.store.set(names, request.Watched); err != nil {
		http.Error(w, "cannot save watched status", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]int{"updated": len(names)})
}

func (a *app) favoriteHandler(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Name     string `json:"name"`
		Favorite *bool  `json:"favorite"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || request.Favorite == nil {
		http.Error(w, "invalid favorite request", http.StatusBadRequest)
		return
	}
	a.recordingMu.Lock()
	defer a.recordingMu.Unlock()
	if !a.hasRecording(request.Name) {
		http.Error(w, "recording not found", http.StatusBadRequest)
		return
	}
	if err := a.store.setFavorite(request.Name, *request.Favorite); err != nil {
		http.Error(w, "cannot save favorite", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]bool{"saved": true})
}

func (a *app) progressHandler(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Name    string         `json:"name"`
		Seconds float64        `json:"seconds"`
		Stamp   *progressStamp `json:"stamp"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || math.IsNaN(request.Seconds) || math.IsInf(request.Seconds, 0) || request.Seconds < 0 {
		http.Error(w, "invalid progress", http.StatusBadRequest)
		return
	}
	if !a.hasRecording(request.Name) {
		http.Error(w, "recording not found", http.StatusBadRequest)
		return
	}
	if request.Stamp == nil || !progressClientID.MatchString(request.Stamp.Client) || request.Stamp.Sequence == 0 || request.Stamp.Sequence > 1<<53-1 || request.Stamp.Revision > 1<<53-1 {
		http.Error(w, "reload the player to save progress", http.StatusBadRequest)
		return
	}
	stamp, err := a.store.setProgress(request.Name, request.Seconds, *request.Stamp)
	if errors.Is(err, errStaleProgress) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "cannot save progress", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"seconds": request.Seconds, "stamp": stamp})
}

func (a *app) infoHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	path, size, modified, err := a.mediaSource(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	info, err := a.probe(r.Context(), name, path, size, modified)
	if err != nil {
		log.Printf("Probe failed for %s: %v", name, err)
		http.Error(w, "cannot inspect recording", http.StatusUnprocessableEntity)
		return
	}
	writeJSON(w, info)
}

func (a *app) avatarHandler(w http.ResponseWriter, r *http.Request) {
	login := strings.ToLower(r.PathValue("login"))
	if !twitchLogin.MatchString(login) {
		http.Error(w, "invalid Twitch login", http.StatusBadRequest)
		return
	}
	a.avatarMu.Lock()
	cached, ok := a.avatars[login]
	a.avatarMu.Unlock()
	if ok && time.Now().Before(cached.expires) {
		serveAvatar(w, r, cached.url)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.twitch.tv/"+login, nil)
	if err != nil {
		http.Error(w, "cannot fetch Twitch profile", http.StatusBadGateway)
		return
	}
	request.Header.Set("User-Agent", "Mozilla/5.0")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		http.Error(w, "cannot fetch Twitch profile", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		http.Error(w, "cannot fetch Twitch profile", http.StatusBadGateway)
		return
	}
	page, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		http.Error(w, "cannot read Twitch profile", http.StatusBadGateway)
		return
	}
	imageURL := profileImageURL(page)
	if imageURL != "" {
		a.avatarMu.Lock()
		if a.avatars == nil {
			a.avatars = make(map[string]avatarInfo)
		}
		a.avatars[login] = avatarInfo{url: imageURL, expires: time.Now().Add(24 * time.Hour)}
		a.avatarMu.Unlock()
	}
	serveAvatar(w, r, imageURL)
}

func serveAvatar(w http.ResponseWriter, r *http.Request, imageURL string) {
	if r.URL.Query().Get("image") != "1" {
		if imageURL == "" {
			w.Header().Set("Cache-Control", "no-store")
		}
		writeJSON(w, map[string]string{"url": imageURL})
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if imageURL == "" {
		http.Error(w, "profile picture unavailable", http.StatusNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		http.Error(w, "cannot fetch profile picture", http.StatusBadGateway)
		return
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		http.Error(w, "cannot fetch profile picture", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		http.Error(w, "cannot fetch profile picture", http.StatusBadGateway)
		return
	}
	const maxAvatarBytes = 2 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxAvatarBytes+1))
	if err != nil || len(data) > maxAvatarBytes {
		http.Error(w, "profile picture is unavailable", http.StatusBadGateway)
		return
	}
	contentType := http.DetectContentType(data)
	switch contentType {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
	default:
		http.Error(w, "profile picture is not an image", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(data)
}

func profileImageURL(page []byte) string {
	for _, tag := range imageTag.FindAll(page, -1) {
		match := imageContent.FindSubmatch(tag)
		if len(match) < 2 {
			continue
		}
		imageURL := html.UnescapeString(string(match[1]))
		if strings.HasPrefix(imageURL, "https://static-cdn.jtvnw.net/jtv_user_pictures/") {
			return imageURL
		}
	}
	return ""
}

func (a *app) probe(ctx context.Context, name, path string, size int64, modified time.Time) (mediaInfo, error) {
	entry := archiveEntry{Name: name, Size: size, ModTime: modified}
	if len(a.archiveInputOptions(path)) != 0 {
		current, ok := a.archive.entries()[name]
		if !ok || current.Size != size || !current.ModTime.Equal(modified) {
			return mediaInfo{}, errors.New("Drive recording changed before probe")
		}
		entry = current
	}
	return a.sharedProbe(ctx, path, entry, false)
}

// Share only identical revisions. A canceled tab cannot cancel another
// listener's probe, but the last waiter cancels any remaining work.
func (a *app) sharedProbe(ctx context.Context, path string, entry archiveEntry, fresh bool) (mediaInfo, error) {
	if err := ctx.Err(); err != nil {
		return mediaInfo{}, err
	}
	remote := len(a.archiveInputOptions(path)) != 0
	key := entry.Name
	if remote {
		key = path
	}
	v := probeVersion{key, entry.Size, entry.ModTime, entry.Hashes["MD5"]}
	a.metaMu.Lock()
	if cached, ok := a.meta[key]; !fresh && ok && (!remote || v.hash != "") && cached.matches(entry) {
		a.metaMu.Unlock()
		return cached.info, nil
	}
	if a.probes == nil {
		a.probes = make(map[probeVersion]*pendingProbe)
	}
	call := a.probes[v]
	if call == nil {
		work, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &pendingProbe{done: make(chan struct{}), cancel: cancel}
		a.probes[v] = call
		go func() {
			defer cancel()
			if remote {
				call.info, call.err = a.checkPlayback(work, entry)
			} else {
				call.info, call.err = a.probeSource(work, path)
			}
			a.metaMu.Lock()
			if remote && call.err == nil && !a.archive.matchesRevision(entry.Name, v.size, v.modified, v.hash) {
				call.err = errors.New("Drive recording changed during probe")
			}
			if a.probes[v] == call {
				delete(a.probes, v)
				if call.err == nil && (!remote || v.hash != "") {
					if a.meta == nil {
						a.meta = make(map[string]cachedInfo)
					}
					a.meta[key] = cachedInfo{hash: v.hash, size: v.size, modified: v.modified, info: call.info}
				}
			}
			close(call.done)
			a.metaMu.Unlock()
		}()
	}
	call.waiters++
	a.metaMu.Unlock()
	select {
	case <-call.done:
		return call.info, call.err
	case <-ctx.Done():
		a.metaMu.Lock()
		call.waiters--
		if call.waiters == 0 && a.probes[v] == call {
			delete(a.probes, v)
			call.cancel()
		}
		a.metaMu.Unlock()
		return mediaInfo{}, ctx.Err()
	}
}

func (a *app) probeSource(ctx context.Context, path string) (mediaInfo, error) {
	return a.inspect(ctx, path, a.archiveInputOptions(path))
}

// FFprobe and FFmpeg open independent loopback requests. Share each
// command's deadline with the proxy so a stalled request can be retried.
func (a *app) probeInput(ctx context.Context, path string) string {
	if end, ok := ctx.Deadline(); ok && a.archive != nil && strings.HasPrefix(path, a.archive.mediaURL("")) {
		return path + "?probeUntil=" + strconv.FormatInt(end.UnixMilli(), 10)
	}
	return path
}

func (a *app) inspect(ctx context.Context, path string, options []string) (mediaInfo, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-show_entries", "format=duration:stream=codec_type", "-of", "json"}
	args = append(args, options...)
	command := exec.CommandContext(probeCtx, a.ffprobe, append(args, a.probeInput(probeCtx, path))...)
	hideCommandWindow(command)
	output, err := command.Output()
	if err != nil {
		return mediaInfo{}, err
	}
	var result struct {
		Streams []struct {
			CodecType string `json:"codec_type"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		return mediaInfo{}, err
	}
	duration, err := strconv.ParseFloat(result.Format.Duration, 64)
	if err != nil || duration <= 0 || math.IsNaN(duration) || math.IsInf(duration, 0) {
		return mediaInfo{}, errors.New("recording duration is unavailable")
	}
	info := mediaInfo{Duration: duration}
	for _, stream := range result.Streams {
		switch stream.CodecType {
		case "video":
			info.Kind = "video"
		case "audio":
			info.hasAudio = true
			if info.Kind == "" {
				info.Kind = "audio"
			}
		}
	}
	if info.Kind == "" {
		return mediaInfo{}, errors.New("recording has no audio or video stream")
	}
	return info, nil
}

type flushWriter struct{ http.ResponseWriter }

func (w flushWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
	return n, err
}

func (a *app) streamHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	path, size, modified, err := a.mediaSource(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	info, err := a.probe(r.Context(), name, path, size, modified)
	if err != nil {
		http.Error(w, "cannot inspect recording", http.StatusUnprocessableEntity)
		return
	}
	start := 0.0
	if raw := r.URL.Query().Get("start"); raw != "" {
		start, err = strconv.ParseFloat(raw, 64)
		if err != nil || start < 0 || start >= info.Duration || start != start {
			http.Error(w, "invalid start time", http.StatusBadRequest)
			return
		}
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error"}
	var input io.ReadCloser
	if info.audio != nil {
		var skip float64
		input, skip, err = a.audioInput(r.Context(), name, size, info, start)
		if err != nil {
			http.Error(w, "cannot open archived audio", http.StatusBadGateway)
			return
		}
		defer input.Close()
		args = append(args, "-protocol_whitelist", "pipe", "-format_whitelist", "mov", "-i", "pipe:0")
		if skip > 0 {
			args = append(args, "-ss", strconv.FormatFloat(skip, 'f', 3, 64))
		}
	} else {
		if start > 0 {
			args = append(args, "-ss", strconv.FormatFloat(start, 'f', 3, 64))
		}
		args = append(args, a.archiveInputOptions(path)...)
		args = append(args, "-i", path)
	}
	args = append(args, "-map", "0:v:0?", "-map", "0:a:0?",
		"-dn", "-sn", "-c:v", "copy", "-c:a", "aac", "-b:a", "320k", "-avoid_negative_ts", "make_zero",
		"-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-frag_duration", "2000000", "-f", "mp4", "pipe:1")
	command := exec.CommandContext(r.Context(), a.ffmpeg, args...)
	if input != nil {
		command.Stdin = input
	}
	hideCommandWindow(command)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	if info.Kind == "audio" {
		w.Header().Set("Content-Type", "audio/mp4")
	} else {
		w.Header().Set("Content-Type", "video/mp4")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	command.Stdout = flushWriter{w}
	if err := command.Run(); err != nil && r.Context().Err() == nil {
		log.Printf("Stream failed for %s: %v: %s", name, err, strings.TrimSpace(stderr.String()))
	}
}

func loadWatched(path string) (*watchedStore, error) {
	store := &watchedStore{path: path, data: watchedFile{Watched: make(map[string]bool), Progress: make(map[string]float64), ProgressStamps: make(map[string]progressStamp), Favorites: make(map[string]bool)}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return store, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &store.data); err != nil {
		return nil, fmt.Errorf("read watched state: %w", err)
	}
	if store.data.Watched == nil {
		store.data.Watched = make(map[string]bool)
	}
	if store.data.Progress == nil {
		store.data.Progress = make(map[string]float64)
	}
	if store.data.ProgressStamps == nil {
		store.data.ProgressStamps = make(map[string]progressStamp)
	}
	if store.data.Favorites == nil {
		store.data.Favorites = make(map[string]bool)
	}
	if store.data.Bookmarks == nil {
		store.data.Bookmarks = make(map[string][]bookmark)
	}
	return store, nil
}

func (s *watchedStore) isFavorite(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.Favorites[name]
}

func (s *watchedStore) setFavorite(name string, favorite bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	favorites := make(map[string]bool, len(s.data.Favorites)+1)
	for key, value := range s.data.Favorites {
		favorites[key] = value
	}
	if favorite {
		favorites[name] = true
	} else {
		delete(favorites, name)
	}
	next := s.data
	next.Favorites = favorites
	return s.saveChanges(next, map[string]string{name + "|f": historyFlag(favorite)})
}

func (s *watchedStore) isWatched(name string) bool {
	checked, _, _ := s.status(name)
	return checked
}

func (s *watchedStore) status(name string) (bool, float64, progressStamp) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.Watched[name], s.data.Progress[name], s.data.ProgressStamps[name]
}

func (s *watchedStore) set(names []string, watched bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]bool, len(s.data.Watched))
	for name, value := range s.data.Watched {
		next[name] = value
	}
	changes := make(map[string]string, len(names))
	for _, name := range names {
		changes[name+"|w"] = historyFlag(watched)
		if watched {
			next[name] = true
		} else {
			delete(next, name)
		}
	}
	state := s.data
	state.Watched = next
	return s.saveChanges(state, changes)
}

func (s *watchedStore) setProgress(name string, seconds float64, stamp progressStamp) (progressStamp, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current := s.data.ProgressStamps[name]
	// Saves from one page can arrive in any order. A different page or device
	// must have read the current revision before it can take over saving.
	if (stamp.Client == current.Client && stamp.Sequence <= current.Sequence) ||
		(stamp.Client != current.Client && stamp.Revision != current.Revision) || stamp.Revision > current.Revision {
		return current, errStaleProgress
	}
	progress := make(map[string]float64, len(s.data.Progress))
	for key, value := range s.data.Progress {
		progress[key] = value
	}
	if seconds == 0 {
		delete(progress, name)
	} else {
		progress[name] = seconds
	}
	next := s.data
	next.Progress = progress
	next.ProgressStamps = maps.Clone(s.data.ProgressStamps)
	stamp.Revision = current.Revision + 1
	next.ProgressStamps[name] = stamp
	return stamp, s.saveChanges(next, map[string]string{name + "|p": historyMillis(seconds)})
}

func (s *watchedStore) remove(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.data.Watched[name] && s.data.Progress[name] == 0 && len(s.data.Bookmarks[name]) == 0 && s.data.ProgressStamps[name].Revision == 0 {
		return nil
	}
	checked := make(map[string]bool, len(s.data.Watched))
	for key, value := range s.data.Watched {
		if key != name {
			checked[key] = value
		}
	}
	progress := make(map[string]float64, len(s.data.Progress))
	for key, value := range s.data.Progress {
		if key != name {
			progress[key] = value
		}
	}
	bookmarks := make(map[string][]bookmark, len(s.data.Bookmarks))
	for key, value := range s.data.Bookmarks {
		if key != name {
			bookmarks[key] = value
		}
	}
	next := s.data
	next.Watched, next.Progress, next.Bookmarks = checked, progress, bookmarks
	next.ProgressStamps = maps.Clone(s.data.ProgressStamps)
	delete(next.ProgressStamps, name)
	changes := map[string]string{name + "|p": "0", name + "|w": "0"}
	for _, item := range s.data.Bookmarks[name] {
		changes[name+"|b"+item.ID] = ""
	}
	return s.saveChanges(next, changes)
}

// save is called with the store mutex held.
func (s *watchedStore) save(next watchedFile) error {
	if err := saveJSON(s.path, next); err != nil {
		return err
	}
	s.data = next
	return nil
}

func saveJSON(path string, value any) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".state-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err := temp.Chmod(0600); err != nil {
		temp.Close()
		return err
	}
	if err := json.NewEncoder(temp).Encode(value); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(temp.Name(), path)
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("Write JSON response: %v", err)
	}
}
