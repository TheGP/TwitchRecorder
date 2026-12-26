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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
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
	binary string
	folder string
	base   string
	mu     sync.RWMutex
	files  map[string]archiveEntry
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
	return &driveArchive{binary: binary, folder: folder, verified: make(map[string]verifiedArchiveFile)}, nil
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

func (d *driveArchive) refresh(ctx context.Context) (map[string]archiveEntry, error) {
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
	d.mu.Lock()
	d.files = files
	d.mu.Unlock()
	return files, nil
}

func exitStderr(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return strings.TrimSpace(string(exit.Stderr))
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

func (a *app) archiveInputOptions(path string) []string {
	if a.archive != nil && strings.HasPrefix(path, a.archive.base+"/api/archive/media/") {
		return []string{"-protocol_whitelist", "http,tcp", "-format_whitelist", "mpegts,mov,aac,mp3,matroska,ogg"}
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

func (a *app) serveArchive(w http.ResponseWriter, r *http.Request, name, contentType string) {
	entry, ok := a.archive.entries()[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	source := archiveReader{ctx: r.Context(), archive: a.archive, entry: entry}
	defer source.close()
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, name, entry.ModTime, &source)
}

type archiveReader struct {
	ctx     context.Context
	archive *driveArchive
	entry   archiveEntry
	offset  int64
	command *exec.Cmd
	pipe    io.ReadCloser
	cancel  context.CancelFunc
}

func (r *archiveReader) close() {
	if r.command != nil {
		r.pipe.Close()
		r.cancel()
		r.command.Wait()
		r.command = nil
	}
}

func (r *archiveReader) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += r.offset
	case io.SeekEnd:
		offset += r.entry.Size
	}
	if offset < 0 {
		return 0, errors.New("negative archive offset")
	}
	if r.offset != offset {
		r.close()
		r.offset = offset
	}
	return offset, nil
}

func (r *archiveReader) Read(data []byte) (int, error) {
	if r.offset >= r.entry.Size {
		return 0, io.EOF
	}
	if r.command == nil {
		ctx, cancel := context.WithCancel(r.ctx)
		command := r.archive.command(ctx, "cat", r.archive.remote(r.entry.Name), "--offset", strconv.FormatInt(r.offset, 10))
		pipe, err := command.StdoutPipe()
		if err != nil {
			cancel()
			return 0, err
		}
		if err := command.Start(); err != nil {
			cancel()
			pipe.Close()
			return 0, err
		}
		r.command, r.pipe, r.cancel = command, pipe, cancel
	}
	n, err := r.pipe.Read(data)
	r.offset += int64(n)
	return n, err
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
	defer a.restoreMu.Unlock()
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
		return fmt.Errorf("download: %w: %s", err, output)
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
	files, err := a.archive.refresh(ctx)
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 3 {
			return err
		}
		if output, mkdirErr := a.archive.command(ctx, "mkdir", a.archive.folder).CombinedOutput(); mkdirErr != nil {
			return fmt.Errorf("create archive folder: %w: %s", mkdirErr, output)
		}
		files, err = a.archive.refresh(ctx)
		if err != nil {
			return err
		}
	}
	local, err := a.localFiles()
	if err != nil {
		return err
	}
	var maintenanceErrors []error
	if a.archiveEvict {
		firstPass := !a.store.archiveBatchComplete(a.archive.folder)
		batch := selectArchiveBatch(archiveCandidates(local, now), firstPass)
		files, err = a.backupRecordings(ctx, batch, files)
		if files == nil {
			return err
		}
		maintenanceErrors = append(maintenanceErrors, err)
		var moved int64
		for _, item := range batch {
			entry, exists := files[item.Name]
			if !exists {
				continue
			}
			if _, err := a.probeSource(ctx, a.archive.mediaURL(item.Name)); err != nil {
				maintenanceErrors = append(maintenanceErrors, fmt.Errorf("check Drive playback for %s: %w", item.Name, err))
				continue
			}
			bytes, err := a.evictArchiveCopy(item, entry, files)
			moved += bytes
			if err != nil {
				maintenanceErrors = append(maintenanceErrors, fmt.Errorf("archive %s: %w", item.Name, err))
			}
		}
		if firstPass && ctx.Err() == nil {
			maintenanceErrors = append(maintenanceErrors, a.store.saveArchiveBatchComplete(a.archive.folder))
		}
		if moved > 0 {
			log.Printf("Moved %d recording bytes to Drive", moved)
		}
		// Re-read the local directory after moving the first batch.
		local, err = a.localFiles()
		if err != nil {
			return errors.Join(append(maintenanceErrors, err)...)
		}
	}
	_, backupErr := a.backupRecordings(ctx, local, files)
	return errors.Join(append(maintenanceErrors, backupErr)...)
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
		backupErrors = append(backupErrors, fmt.Errorf("copy to Drive: %w: %s", err, output))
	}
	refreshed, err := a.archive.refresh(ctx)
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
	files, err := a.archive.refresh(r.Context())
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
	if _, err := a.probeSource(r.Context(), a.archive.mediaURL(name)); err != nil {
		log.Printf("Check Drive playback before local removal of %s: %v", name, err)
		http.Error(w, "could not verify Drive playback; local copy kept", http.StatusConflict)
		return
	}
	a.recordingMu.Lock()
	defer a.recordingMu.Unlock()
	path, info, err := a.file(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if a.store.isFavorite(name) {
		http.Error(w, "favorite recordings are protected; remove the star before deleting", http.StatusConflict)
		return
	}
	if _, err := removeVerifiedLocalCopy(path, info, entry, files); err != nil {
		log.Printf("Remove verified local copy of %s: %v", name, err)
		http.Error(w, "could not safely remove the local copy", http.StatusConflict)
		return
	}
	writeJSON(w, map[string]bool{"deleted": true})
}

func (a *app) evictArchiveCopy(recording recording, entry archiveEntry, files map[string]archiveEntry) (int64, error) {
	a.recordingMu.Lock()
	defer a.recordingMu.Unlock()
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
	return removeVerifiedLocalCopy(path, info, entry, files)
}

// The caller holds recordingMu while verifying and publishing the removal.
func removeVerifiedLocalCopy(path string, info os.FileInfo, entry archiveEntry, files map[string]archiveEntry) (int64, error) {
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
	if err := os.Remove(path); err != nil {
		return 0, err
	}
	if chatErr == nil {
		return info.Size(), os.Remove(chat)
	}
	return info.Size(), nil
}
