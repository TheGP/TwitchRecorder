package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const archiveBatchBytes int64 = 10_000_000_000
const archiveKeepBytes int64 = 10_000_000_000
const archiveKeepAge = 7 * 24 * time.Hour

var archiveRemotePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+:[a-zA-Z0-9_-]+(/[a-zA-Z0-9_-]+)*$`)

type archiveEntry struct {
	Name    string
	Size    int64
	ModTime time.Time
	Hashes  map[string]string
}

type driveArchive struct {
	server        archiveServer
	probeTimeout  time.Duration
	refreshMu     sync.Mutex
	stale         bool
	retryAfter    map[string]time.Time
	retryTurn     bool
	binary        string
	folder        string
	base          string
	mu            sync.RWMutex
	files         map[string]archiveEntry
	formatMu      sync.Mutex
	writeFormats  func(map[string]bool) error
	formatDone    chan struct{}
	formatStop    chan struct{}
	formatDirty   bool
	sampleFormats map[string]bool // keyed by Drive checksum and size
	// Used only by the archive maintenance goroutine.
	verified map[string]verifiedArchiveFile
}

type verifiedArchiveFile struct {
	info os.FileInfo
	size int64
	time time.Time
	hash string
}

func newDriveArchive(folder string) (*driveArchive, error) {
	if !archiveRemotePattern.MatchString(folder) {
		return nil, errors.New("archive_remote must name an rclone remote and a dedicated folder, for example gdrive:TwitchRecorder")
	}
	binary, err := exec.LookPath("rclone")
	if err != nil {
		return nil, errors.New("rclone is required when archive_remote is enabled")
	}
	return &driveArchive{retryAfter: make(map[string]time.Time), binary: binary, folder: folder, verified: make(map[string]verifiedArchiveFile)}, nil
}

// Only scheduling hints survive a restart. Never persist a successful
// playback check or use a hint to authorize local removal.
func (e archiveEntry) formatKey() string {
	if hash := e.Hashes["MD5"]; hash != "" {
		return fmt.Sprintf("%s:%d", hash, e.Size)
	}
	return ""
}

func (d *driveArchive) loadFormats(path string) {
	d.writeFormats = func(formats map[string]bool) error { return saveJSON(path, formats) }
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var formats map[string]bool
	if err != nil || json.Unmarshal(data, &formats) != nil {
		log.Print("Ignoring unreadable Drive format cache")
		return
	}
	d.sampleFormats = formats
}

// Called with formatMu held. A single writer coalesces changes made
// during a save. No disk I/O runs under the lookup lock.
func (d *driveArchive) queueFormatSave() {
	if d.writeFormats == nil {
		return
	}
	d.formatDirty = true
	if d.formatDone != nil {
		return
	}
	d.formatDone = make(chan struct{})
	d.formatStop = make(chan struct{})
	write := d.writeFormats
	go func() {
		delay := time.Second
		d.formatMu.Lock()
		for d.formatDirty {
			d.formatDirty = false
			snapshot := maps.Clone(d.sampleFormats)
			d.formatMu.Unlock()
			err := write(snapshot)
			if err != nil {
				log.Printf("Save Drive format cache: %v", err)
				// Keep one writer and retry the latest snapshot, even when
				// no other recording is opened after a transient failure.
				select {
				case <-time.After(delay):
					delay = min(2*delay, time.Minute)
				case <-d.formatStop:
				}
			} else {
				delay = time.Second
			}
			d.formatMu.Lock()
			if err != nil && d.writeFormats != nil {
				d.formatDirty = true
			}
		}
		close(d.formatDone)
		d.formatDone = nil
		d.formatMu.Unlock()
	}()
}

// Stop accepting cache work and interrupt retry sleeps. A stuck filesystem
// must not keep the listener alive for an optional cache.
func (d *driveArchive) stopFormats(timeout time.Duration) {
	d.formatMu.Lock()
	if d.writeFormats != nil && d.formatDone != nil {
		close(d.formatStop)
	}
	d.writeFormats = nil
	d.formatMu.Unlock()
	if !d.waitFormats(timeout) {
		log.Print("Timed out saving Drive format cache during shutdown")
	}
}

func (d *driveArchive) waitFormats(timeout time.Duration) bool {
	d.formatMu.Lock()
	done := d.formatDone
	d.formatMu.Unlock()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (d *driveArchive) pruneFormats(files map[string]archiveEntry) {
	d.formatMu.Lock()
	defer d.formatMu.Unlock()
	if len(d.sampleFormats) == 0 {
		return
	}
	active := make(map[string]bool)
	for _, entry := range files {
		if key := entry.formatKey(); key != "" {
			if supported, ok := d.sampleFormats[key]; ok {
				active[key] = supported
			}
		}
	}
	if len(active) != len(d.sampleFormats) {
		d.sampleFormats = active
		d.queueFormatSave()
	}
}

func (d *driveArchive) rememberFormat(entry archiveEntry, supported bool) {
	d.formatMu.Lock()
	defer d.formatMu.Unlock()
	key := entry.formatKey()
	if key == "" || !sameBackup(d.entries()[entry.Name], entry) {
		return
	}
	if old, ok := d.sampleFormats[key]; ok && old == supported {
		return
	}
	if d.sampleFormats == nil {
		d.sampleFormats = make(map[string]bool)
	}
	d.sampleFormats[key] = supported
	d.queueFormatSave()
}

// A failed fallback should get a fresh header on the next attempt.
func (d *driveArchive) forgetUnsupported(entry archiveEntry) {
	d.formatMu.Lock()
	defer d.formatMu.Unlock()
	key := entry.formatKey()
	if supported, ok := d.sampleFormats[key]; ok && !supported {
		delete(d.sampleFormats, key)
		d.queueFormatSave()
	}
}

func (d *driveArchive) command(ctx context.Context, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, d.binary, args...)
	hideCommandWindow(command)
	return command
}

func (d *driveArchive) remote(name string) string {
	return d.folder + "/" + name
}

func (d *driveArchive) entries() map[string]archiveEntry {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.files
}

// Playback can use modification time when a catalog has no MD5. Local
// removal still requires a checksum through sameBackup.
func (d *driveArchive) matchesRevision(name string, size int64, modified time.Time, hash string) bool {
	current, ok := d.entries()[name]
	return ok && current.Size == size && current.Hashes["MD5"] == hash &&
		(hash != "" || current.ModTime.Equal(modified))
}

func (d *driveArchive) unavailable() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.files == nil || d.stale
}

// Only a successful catalog refresh can retire cached Drive metadata.
// Keep local entries and the last known catalog during an outage.
func (a *app) refreshArchive(ctx context.Context) (map[string]archiveEntry, error) {
	files, err := a.archive.refresh(ctx)
	if err != nil {
		return nil, err
	}
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	current := a.archive.entries()
	prefix := a.archive.mediaURL("")
	for key, cached := range a.meta {
		if name, remote := strings.CutPrefix(key, prefix); remote {
			entry, ok := current[name]
			if !ok || !cached.matches(entry) {
				delete(a.meta, key)
			}
		}
	}
	return files, nil
}

func (d *driveArchive) refresh(ctx context.Context) (result map[string]archiveEntry, refreshErr error) {
	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	defer func() {
		d.mu.Lock()
		d.stale = refreshErr != nil
		// A first successful listing must prune persisted hints even when
		// the remote is empty (maps.EqualFunc treats nil and empty alike).
		changed := refreshErr == nil && (d.files == nil || !maps.EqualFunc(d.files, result, func(a, b archiveEntry) bool {
			return a.Size == b.Size && a.ModTime.Equal(b.ModTime) && a.Hashes["MD5"] == b.Hashes["MD5"]
		}))
		if changed {
			d.server.invalidate()
			d.files = result
		}
		d.mu.Unlock()
		if changed {
			d.pruneFormats(result)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	output, err := d.command(ctx, "lsjson", d.folder, "--files-only", "--hash-type", "MD5").Output()
	if err != nil {
		return nil, fmt.Errorf("list archive: %w: %s", err, exitStderr(err))
	}
	var entries []archiveEntry
	if err := json.Unmarshal(output, &entries); err != nil {
		return nil, err
	}
	files := make(map[string]archiveEntry)
	duplicates := make(map[string]bool)
	for _, entry := range entries {
		media := entry.Name
		if stem, ok := strings.CutSuffix(media, ".chat.jsonl"); ok {
			media = stem + ".ts"
		}
		if !validName(media) || entry.Size < 0 {
			continue
		}
		if _, exists := files[entry.Name]; exists {
			duplicates[entry.Name] = true
		}
		files[entry.Name] = entry
	}
	for name := range duplicates {
		delete(files, name)
	}
	return files, nil
}

func exitStderr(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return driveDiagnostic(string(exit.Stderr))
	}
	return ""
}

func (a *app) mediaSource(name string) (string, int64, time.Time, error) {
	path, info, err := a.file(name)
	if err == nil {
		return path, info.Size(), info.ModTime(), nil
	}
	if a.archive != nil && validName(name) && errors.Is(err, os.ErrNotExist) {
		if entry, ok := a.archive.entries()[name]; ok {
			return a.archive.mediaURL(name), entry.Size, entry.ModTime, nil
		}
	}
	return "", 0, time.Time{}, err
}

func (d *driveArchive) mediaURL(name string) string {
	return d.base + "/api/archive/media/" + name
}

const archiveFormats = "mpegts,mov,aac,mp3,matroska,ogg"

func (a *app) archiveInputOptions(path string) []string {
	if a.archive != nil && strings.HasPrefix(path, a.archive.base+"/api/archive/media/") {
		return []string{"-protocol_whitelist", "http,tcp", "-format_whitelist", archiveFormats}
	}
	return nil
}

func (a *app) hasRecording(name string) bool {
	_, _, _, err := a.mediaSource(name)
	return err == nil
}

func (a *app) archiveMediaHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if a.archive == nil || !validName(name) {
		http.NotFound(w, r)
		return
	}
	a.serveArchive(w, r, name, "application/octet-stream")
}

func (a *app) restoreHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if a.archive == nil || !validName(name) {
		http.NotFound(w, r)
		return
	}
	files := a.archive.entries()
	entry, ok := files[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	a.restoreMu.Lock()
	if a.restoring == nil {
		a.restoring = make(map[string]bool)
	}
	if a.restoring[name] || len(a.restoring) >= 2 {
		a.restoreMu.Unlock()
		http.Error(w, "download already running or both download slots busy", http.StatusTooManyRequests)
		return
	}
	a.restoring[name] = true
	a.restoreMu.Unlock()
	defer func() { a.restoreMu.Lock(); delete(a.restoring, name); a.restoreMu.Unlock() }()
	if _, _, err := a.file(name); err == nil {
		writeJSON(w, map[string]bool{"downloaded": true})
		return
	}
	if chat, ok := files[chatPath(name)]; ok {
		if err := a.archive.restore(r.Context(), a.dir, chat); err != nil {
			log.Printf("Restore failed for %s: %v", chat.Name, err)
			http.Error(w, "could not download chat", http.StatusBadGateway)
			return
		}
	}
	if err := a.archive.restore(r.Context(), a.dir, entry); err != nil {
		log.Printf("Restore failed for %s: %v", name, err)
		http.Error(w, "could not download recording", http.StatusBadGateway)
		return
	}
	writeJSON(w, map[string]bool{"downloaded": true})
}

func (d *driveArchive) restore(ctx context.Context, dir string, entry archiveEntry) error {
	destination := filepath.Join(dir, entry.Name)
	if info, err := os.Lstat(destination); err == nil {
		return verifyArchiveCopy(destination, info, entry)
	}
	stage, err := os.MkdirTemp(dir, ".restore-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	path := filepath.Join(stage, entry.Name)
	output, err := d.command(ctx, "copyto", d.remote(entry.Name), path).CombinedOutput()
	if err != nil {
		return fmt.Errorf("download: %w: %s", err, driveDiagnostic(string(output)))
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if err := verifyArchiveCopy(path, info, entry); err != nil {
		return err
	}
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		return err
	}
	// Publish atomically without overwriting a recording delivered by the transfer job.
	return os.Link(path, destination)
}

func verifyArchiveCopy(path string, info os.FileInfo, entry archiveEntry) error {
	expected := entry.Hashes["MD5"]
	if expected == "" || !info.Mode().IsRegular() || info.Size() != entry.Size {
		return errors.New("archive size or checksum unavailable or different")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	current, err := file.Stat()
	if err != nil || !os.SameFile(info, current) {
		return errors.New("local file changed")
	}
	hash := md5.New() // Matches Google Drive's file-integrity checksum.
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	current, err = os.Lstat(path)
	if err != nil || !os.SameFile(info, current) || current.Size() != info.Size() || !current.ModTime().Equal(info.ModTime()) {
		return errors.New("local file changed while reading")
	}
	if hex.EncodeToString(hash.Sum(nil)) != expected {
		return errors.New("archive checksum differs")
	}
	return nil
}

func (a *app) archiveLoop(ctx context.Context) {
	for {
		delay := time.Hour
		if err := a.maintainArchive(ctx, time.Now()); err != nil {
			log.Printf("Archive maintenance: %v", err)
			delay = 5 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

func (a *app) maintainArchive(ctx context.Context, now time.Time) error {
	files, err := a.refreshArchive(ctx)
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 3 {
			return err
		}
		if output, mkdirErr := a.archive.command(ctx, "mkdir", a.archive.folder).CombinedOutput(); mkdirErr != nil {
			return fmt.Errorf("create archive folder: %w: %s", mkdirErr, driveDiagnostic(string(output)))
		}
		files, err = a.refreshArchive(ctx)
		if err != nil {
			return err
		}
	}
	local, err := a.localFiles()
	if err != nil {
		return err
	}
	// Upload all pending files before potentially slow playback checks.
	files, backupErr := a.backupRecordings(ctx, local, files)
	if files == nil || !a.archiveEvict {
		return backupErr
	}
	return errors.Join(backupErr, a.evictAfterBackup(ctx, now, files))
}

func (a *app) evictAfterBackup(ctx context.Context, now time.Time, files map[string]archiveEntry) error {
	// Uploads can take hours. Recalculate the retention floor from files still on disk.
	local, err := a.localFiles()
	if err != nil {
		return err
	}
	var maintenanceErrors []error
	a.archive.pruneRetries(local)
	firstPass := !a.store.archiveBatchComplete(a.archive.folder)
	batch := a.archive.nextBatch(archiveCandidates(local, now), now, firstPass)
	var moved int64
	for _, item := range batch {
		entry, exists := files[item.Name]
		var moveErr error
		if !exists {
			moveErr = errors.New("missing from Drive after backup")
		} else if err := a.verifyPlayback(ctx, entry); err != nil {
			moveErr = fmt.Errorf("check Drive playback: %w", err)
		} else {
			var bytes int64
			bytes, moveErr = a.evictArchiveCopy(item, entry, files)
			moved += bytes
		}
		if moveErr != nil {
			a.archive.retryAfter[item.Name] = time.Now().Add(time.Hour)
			maintenanceErrors = append(maintenanceErrors, fmt.Errorf("archive %s: %w", item.Name, moveErr))
		} else {
			delete(a.archive.retryAfter, item.Name)
		}
	}
	if firstPass && ctx.Err() == nil {
		maintenanceErrors = append(maintenanceErrors, a.store.saveArchiveBatchComplete(a.archive.folder))
	}
	if moved > 0 {
		log.Printf("Moved %d recording bytes to Drive", moved)
	}
	return errors.Join(maintenanceErrors...)
}

func (a *app) backupRecordings(ctx context.Context, local []recording, files map[string]archiveEntry) (map[string]archiveEntry, error) {
	var backupErrors []error
	var pending []string
	for _, recording := range local {
		media := filepath.Join(a.dir, recording.Name)
		paths := []string{media}
		if recording.HasChat {
			paths = []string{chatPath(media), media}
		}
		for _, path := range paths {
			name := filepath.Base(path)
			info, err := os.Lstat(path)
			if err != nil || !info.Mode().IsRegular() {
				backupErrors = append(backupErrors, fmt.Errorf("local file unavailable: %s", name))
				continue
			}
			if remote, exists := files[name]; exists {
				if err := a.archive.checkBackup(path, info, remote); err != nil {
					backupErrors = append(backupErrors, fmt.Errorf("existing Drive copy of %s: %w", name, err))
				}
				continue
			}
			pending = append(pending, name)
		}
	}
	if len(pending) == 0 {
		return files, errors.Join(backupErrors...)
	}
	command := a.archive.command(ctx, "copy", a.dir, a.archive.folder, "--files-from-raw", "-",
		"--immutable", "--checksum", "--transfers", "2", "--checkers", "2")
	command.Stdin = strings.NewReader(strings.Join(pending, "\n") + "\n")
	if output, err := command.CombinedOutput(); err != nil {
		backupErrors = append(backupErrors, fmt.Errorf("copy to Drive: %w: %s", err, driveDiagnostic(string(output))))
	}
	refreshed, err := a.refreshArchive(ctx)
	if err != nil {
		// Skip removal and further uploads until the archive can be read again.
		return nil, errors.Join(append(backupErrors, err)...)
	}
	return refreshed, errors.Join(backupErrors...)
}

func (d *driveArchive) checkBackup(path string, info os.FileInfo, entry archiveEntry) error {
	hash := entry.Hashes["MD5"]
	if previous, exists := d.verified[path]; exists && os.SameFile(previous.info, info) &&
		previous.size == info.Size() && previous.time.Equal(info.ModTime()) &&
		previous.size == entry.Size && previous.hash == hash {
		return nil
	}
	if err := verifyArchiveCopy(path, info, entry); err != nil {
		delete(d.verified, path)
		return err
	}
	d.verified[path] = verifiedArchiveFile{info: info, size: info.Size(), time: info.ModTime(), hash: hash}
	return nil
}

// Use the full local listing so protected recordings keep their cooldown.
func (d *driveArchive) pruneRetries(local []recording) {
	if len(d.retryAfter) == 0 {
		return
	}
	missing := maps.Clone(d.retryAfter)
	for _, item := range local {
		delete(missing, item.Name)
	}
	for name := range missing {
		delete(d.retryAfter, name)
	}
}

// Alternate when both queues have work. Oldest due retries go first so
// even a file larger than the normal batch eventually gets its own pass.
func (d *driveArchive) nextBatch(candidates []recording, now time.Time, first bool) []recording {
	var fresh, retry []recording
	for _, item := range candidates {
		when, failed := d.retryAfter[item.Name]
		if !failed {
			fresh = append(fresh, item)
		} else if !now.Before(when) {
			retry = append(retry, item)
		}
	}
	sort.SliceStable(retry, func(i, j int) bool { return d.retryAfter[retry[i].Name].Before(d.retryAfter[retry[j].Name]) })
	if len(fresh) > 0 && len(retry) > 0 {
		retryFirst := d.retryTurn
		d.retryTurn = !retryFirst
		if retryFirst {
			return selectArchiveBatch(append(retry, fresh...), first)
		}
	}
	return selectArchiveBatch(append(fresh, retry...), first)
}

func selectArchiveBatch(candidates []recording, firstPass bool) []recording {
	if !firstPass && len(candidates) > 0 && candidates[0].Size > archiveBatchBytes {
		return candidates[:1]
	}
	var batch []recording
	var bytes int64
	for _, item := range candidates {
		if item.Size <= archiveBatchBytes-bytes {
			batch = append(batch, item)
			bytes += item.Size
		}
	}
	return batch
}

// localFiles supplies newest first. Keep the entire recent window, then fill the floor with the newest older recordings.
func archiveCandidates(local []recording, now time.Time) []recording {
	var candidates []recording
	var kept int64
	cutoff := now.Add(-archiveKeepAge)
	for _, item := range local {
		if !item.Modified.Before(cutoff) || kept < archiveKeepBytes || item.Favorite {
			kept += item.Size
			continue
		}
		candidates = append(candidates, item)
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].Watched != candidates[j].Watched {
			return candidates[i].Watched
		}
		return candidates[i].Modified.Before(candidates[j].Modified)
	})
	return candidates
}

func (s *watchedStore) archiveBatchComplete(folder string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.ArchiveBatch == folder
}

func (s *watchedStore) saveArchiveBatchComplete(folder string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.data
	next.ArchiveBatch = folder
	return s.save(next)
}

// Eviction always needs a fresh playback check. Keep the result so the
// player does not immediately repeat the same two Drive reads.
func (a *app) verifyPlayback(ctx context.Context, entry archiveEntry) error {
	_, err := a.sharedProbe(ctx, a.archive.mediaURL(entry.Name), entry, true)
	return err
}

func (a *app) removeLocalArchiveCopy(w http.ResponseWriter, r *http.Request, name string) {
	if _, _, err := a.file(name); err != nil {
		http.NotFound(w, r)
		return
	}
	if a.store.isFavorite(name) {
		http.Error(w, "favorite recordings are protected; remove the star before deleting", http.StatusConflict)
		return
	}
	if a.archive == nil {
		http.Error(w, "Drive archive is unavailable; local copy kept", http.StatusConflict)
		return
	}
	files, err := a.refreshArchive(r.Context())
	if err != nil {
		log.Printf("Check Drive before local removal of %s: %v", name, err)
		http.Error(w, "could not verify Google Drive; local copy kept", http.StatusBadGateway)
		return
	}
	entry, exists := files[name]
	if !exists {
		http.Error(w, "recording is missing from Google Drive; local copy kept", http.StatusConflict)
		return
	}
	if err := a.verifyPlayback(r.Context(), entry); err != nil {
		log.Printf("Check Drive playback before local removal of %s: %v", name, err)
		http.Error(w, "could not verify Drive playback; local copy kept", http.StatusConflict)
		return
	}
	path, info, err := a.file(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if a.store.isFavorite(name) {
		http.Error(w, "favorite recordings are protected; remove the star before deleting", http.StatusConflict)
		return
	}
	if _, err := a.removeVerifiedLocalCopy(path, info, entry, files, 0); err != nil {
		log.Printf("Remove verified local copy of %s: %v", name, err)
		http.Error(w, "could not safely remove the local copy", http.StatusConflict)
		return
	}
	writeJSON(w, map[string]bool{"deleted": true})
}

func (a *app) evictArchiveCopy(recording recording, entry archiveEntry, files map[string]archiveEntry) (int64, error) {
	if a.store.isFavorite(recording.Name) {
		return 0, nil
	}
	path, info, err := a.file(recording.Name)
	if err != nil {
		return 0, err
	}
	if !info.ModTime().Equal(recording.Modified) || info.Size() != recording.Size {
		return 0, errors.New("local recording changed during archive pass")
	}
	return a.removeVerifiedLocalCopy(path, info, entry, files, archiveKeepBytes)
}

// Hash outside the lock, then recheck both file identities and the star before unlinking.
func (a *app) removeVerifiedLocalCopy(path string, info os.FileInfo, entry archiveEntry, files map[string]archiveEntry, keepBytes int64) (int64, error) {
	if err := verifyArchiveCopy(path, info, entry); err != nil {
		return 0, err
	}
	chat := chatPath(path)
	chatInfo, chatErr := os.Lstat(chat)
	if chatErr == nil {
		if err := verifyArchiveCopy(chat, chatInfo, files[filepath.Base(chat)]); err != nil {
			return 0, err
		}
	} else if !errors.Is(chatErr, os.ErrNotExist) {
		return 0, chatErr
	}
	a.recordingMu.Lock()
	defer a.recordingMu.Unlock()
	if a.store.isFavorite(entry.Name) {
		return 0, errors.New("recording was starred during verification")
	}
	// Manual removals can finish while playback or checksums are being verified.
	// Count only other regular recordings, under the same lock as deletion.
	if keepBytes > 0 {
		enough, err := a.hasRetainedBytes(entry.Name, keepBytes)
		if err != nil || !enough {
			return 0, err
		}
	}
	if a.archive != nil {
		// Hold the same catalog snapshot through both unlinks. Refresh can
		// still perform its network I/O while we finish the local operation.
		a.archive.mu.RLock()
		defer a.archive.mu.RUnlock()
		current := a.archive.files
		if a.archive.stale || !sameBackup(current[entry.Name], entry) || (chatInfo != nil && !sameBackup(current[filepath.Base(chat)], files[filepath.Base(chat)])) {
			return 0, errors.New("Drive listing changed during verification")
		}
	}
	if !unchanged(path, info) || !unchanged(chat, chatInfo) {
		return 0, errors.New("recording or chat changed during verification")
	}
	if err := os.Remove(path); err != nil {
		return 0, err
	}
	if chatErr == nil {
		return info.Size(), os.Remove(chat)
	}
	return info.Size(), nil
}

// Read in directory order and stop as soon as the retention floor is met.
func (a *app) hasRetainedBytes(exclude string, remaining int64) (bool, error) {
	dir, err := os.Open(a.dir)
	if err != nil {
		return false, err
	}
	defer dir.Close()
	for {
		entries, err := dir.ReadDir(64)
		for _, other := range entries {
			if other.Name() == exclude || !validName(other.Name()) {
				continue
			}
			if stat, statErr := other.Info(); statErr == nil && stat.Mode().IsRegular() {
				remaining -= stat.Size()
				if remaining <= 0 {
					return true, nil
				}
			}
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func unchanged(path string, before os.FileInfo) bool {
	after, err := os.Lstat(path)
	if before == nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return err == nil && os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

func sameBackup(current, verified archiveEntry) bool {
	return current.Size == verified.Size && current.Hashes["MD5"] != "" && current.Hashes["MD5"] == verified.Hashes["MD5"]
}
