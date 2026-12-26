package main

import (
	"context"
	"crypto/md5"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestArchiveCandidatesKeepRecentFilesAndLocalFloor(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	item := func(name string, age int, size int64, watched bool) recording {
		return recording{Name: name, Modified: now.Add(-time.Duration(age) * 24 * time.Hour), Size: size, Watched: watched}
	}
	favorite := item("favorite.ts", 12, 3_000_000_000, true)
	favorite.Favorite = true
	local := []recording{
		item("today.ts", 0, 2_000_000_000, false),
		item("seven-days.ts", 7, 1_000_000_000, true),
		item("fills-floor.ts", 8, 7_000_000_000, true),
		item("watched.ts", 9, 1_000_000_000, true),
		item("unwatched.ts", 10, 1_000_000_000, false),
		item("oldest-watched.ts", 11, 1_000_000_000, true),
		favorite,
	}
	var names []string
	for _, candidate := range archiveCandidates(local, now) {
		names = append(names, candidate.Name)
	}
	if want := []string{"oldest-watched.ts", "watched.ts", "unwatched.ts"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("candidates = %v, want %v", names, want)
	}
}

func TestEvictionRequiresVerifiedMediaAndChat(t *testing.T) {
	dir := t.TempDir()
	store, err := loadWatched(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := &app{dir: dir, store: store}
	media := "test-2026-12-01.ts"
	chat := chatPath(media)
	write := func(name, contents string) archiveEntry {
		t.Helper()
		data := []byte(contents)
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
		return archiveEntry{Name: name, Size: int64(len(data)), Hashes: map[string]string{"MD5": fmt.Sprintf("%x", md5.Sum(data))}}
	}
	entry := write(media, "recording")
	sidecar := write(chat, "chat")
	local, err := a.localFiles()
	if err != nil || len(local) != 1 {
		t.Fatalf("local files = %v, error = %v", local, err)
	}
	if err := store.set([]string{media}, true); err != nil {
		t.Fatal(err)
	}
	for _, remote := range []map[string]archiveEntry{nil, {chat: {Size: sidecar.Size, Hashes: entry.Hashes}}} {
		if _, err := a.evictArchiveCopy(local[0], entry, remote); err == nil {
			t.Fatal("eviction accepted a missing or corrupt remote chat file")
		}
		for _, name := range []string{media, chat} {
			if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
				t.Fatalf("local file was removed: %v", err)
			}
		}
	}
	if moved, err := a.evictArchiveCopy(local[0], entry, map[string]archiveEntry{chat: sidecar}); err != nil || moved != entry.Size {
		t.Fatalf("moved %d bytes, error = %v", moved, err)
	}
	for _, name := range []string{media, chat} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, got %v", name, err)
		}
	}
	if watched, _, _ := store.status(media); !watched {
		t.Fatal("archive move cleared watched state")
	}
}

func TestArchiveBatchAllowsOversizedRecordingAfterFirstPass(t *testing.T) {
	large := recording{Name: "long.ts", Size: archiveBatchBytes + 1}
	small := recording{Name: "short.ts", Size: 1}
	candidates := []recording{large, small}
	if got := selectArchiveBatch(candidates, true); !reflect.DeepEqual(got, []recording{small}) {
		t.Fatalf("first batch = %v", got)
	}
	if got := selectArchiveBatch(candidates, false); !reflect.DeepEqual(got, []recording{large}) {
		t.Fatalf("later batch = %v", got)
	}
}

func TestBackupReportsSameNameConflictWithoutEviction(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "recording.ts")
	if err := os.WriteFile(path, []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	a := &app{dir: dir, archive: &driveArchive{verified: make(map[string]verifiedArchiveFile)}}
	files := map[string]archiveEntry{"recording.ts": {
		Name: "recording.ts", Size: 5, Hashes: map[string]string{"MD5": fmt.Sprintf("%x", md5.Sum([]byte("other")))},
	}}
	_, err := a.backupRecordings(context.Background(), []recording{{Name: "recording.ts"}}, files)
	if err == nil || !strings.Contains(err.Error(), "checksum differs") {
		t.Fatalf("expected an archive conflict, got %v", err)
	}
}

func TestArchiveMP4PlaybackAndVerifiedLocalRemoval(t *testing.T) {
	for _, name := range []string{"rclone", "ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is required for the local archive integration test", name)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir, drive := t.TempDir(), t.TempDir()
	t.Setenv("RCLONE_CONFIG", filepath.Join(t.TempDir(), "rclone.conf"))
	t.Setenv("RCLONE_CONFIG_ARCHIVETEST_TYPE", "alias")
	t.Setenv("RCLONE_CONFIG_ARCHIVETEST_REMOTE", drive)
	archive, err := newDriveArchive("archivetest:recordings")
	if err != nil {
		t.Fatal(err)
	}
	remoteDir := filepath.Join(drive, "recordings")
	if err := os.Mkdir(remoteDir, 0700); err != nil {
		t.Fatal(err)
	}
	const name = "recording.ts"
	remoteMedia := filepath.Join(remoteDir, name)
	command := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "2", "-c:a", "aac", "-f", "mp4", remoteMedia)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("create MP4 fixture: %v: %s", err, output)
	}
	media, err := os.ReadFile(remoteMedia)
	if err != nil {
		t.Fatal(err)
	}
	localMedia := filepath.Join(dir, name)
	localChat := chatPath(localMedia)
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(localMedia, media)
	write(localChat, []byte("chat"))
	store, err := loadWatched(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.set([]string{name}, true); err != nil {
		t.Fatal(err)
	}
	a := &app{archive: archive, dir: dir, store: store, ffmpeg: "ffmpeg", ffprobe: "ffprobe", meta: make(map[string]cachedInfo)}
	mux, err := a.routes()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mux)
	defer server.Close()
	archive.base = server.URL
	response := func(method, path string) (int, []byte) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, method, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		result, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Body.Close()
		body, err := io.ReadAll(result.Body)
		if err != nil {
			t.Fatal(err)
		}
		return result.StatusCode, body
	}
	url := "/api/recordings/" + name
	remove := func(want int) {
		t.Helper()
		if status, body := response(http.MethodDelete, url+"?local=1"); status != want {
			t.Fatalf("remove status = %d, want %d, body = %s", status, want, body)
		}
	}
	remove(http.StatusConflict) // Drive is missing the local chat sidecar.
	for _, path := range []string{localMedia, localChat} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("unverified file was removed: %v", err)
		}
	}
	write(chatPath(remoteMedia), []byte("chat"))
	modified := append([]byte(nil), media...)
	modified[len(modified)-1] ^= 1
	write(localMedia, modified)
	remove(http.StatusConflict) // Drive has a same-size recording with a different checksum.
	write(localMedia, media)
	remove(http.StatusOK)
	for _, path := range []string{localMedia, localChat} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("verified copy was not removed: %v", err)
		}
	}
	if !store.isWatched(name) {
		t.Fatal("local removal cleared the watched flag")
	}
	if status, body := response(http.MethodGet, url+"/stream?start=1"); status != http.StatusOK || !strings.Contains(string(body), "moof") {
		t.Fatalf("archived MP4 failed to stream after seeking, status = %d, bytes = %d", status, len(body))
	}

	const newName = "new-recording.ts"
	write(filepath.Join(dir, newName), media)
	write(filepath.Join(dir, chatPath(newName)), []byte("new chat"))
	write(filepath.Join(dir, "unfinished.ts.part"), media)
	catalog, err := a.backupRecordings(ctx, []recording{{Name: newName, HasChat: true}}, a.archive.entries())
	if err != nil {
		t.Fatal(err)
	}
	for _, filename := range []string{newName, chatPath(newName)} {
		if entry, exists := catalog[filename]; !exists || entry.Hashes["MD5"] == "" {
			t.Fatalf("%s is missing from the verified Drive listing", filename)
		}
	}
	if _, err := os.Stat(filepath.Join(remoteDir, "unfinished.ts.part")); !os.IsNotExist(err) {
		t.Fatal("batch upload copied an unfinished file")
	}
}
