package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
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
	files := map[string]archiveEntry{chat: sidecar}
	if moved, err := a.evictArchiveCopy(local[0], entry, files); err != nil || moved != 0 {
		t.Fatalf("automatic removal below retention floor: moved %d, error = %v", moved, err)
	}
	path, info, err := a.file(media)
	if err != nil {
		t.Fatal(err)
	}
	// Explicit removal is allowed below the automatic retention floor.
	if moved, err := a.removeVerifiedLocalCopy(path, info, entry, files, 0); err != nil || moved != entry.Size {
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
	t.Cleanup(archive.server.stop)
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
	// Keep the real catalog and matching local copy, but return a playable
	// same-size replacement when the listener fetches the recording.
	t.Run("replacement after listing", func(t *testing.T) {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(modified))
		}))
		defer backend.Close()
		d := testArchive(backend.URL)
		d.binary, d.folder, d.files = archive.binary, archive.folder, archive.entries()
		player := app{archive: d, dir: dir, store: store, ffmpeg: "ffmpeg", ffprobe: "ffprobe"}
		testArchiveProxy(t, &player)
		if _, err := player.inspectSample(ctx, modified, archiveFormats); err != nil {
			t.Fatalf("replacement must be playable: %v", err)
		}
		entry := d.files[name]
		if err := player.verifyPlayback(ctx, entry); err == nil || !strings.Contains(err.Error(), "checksum") {
			t.Fatalf("expected a Drive checksum rejection, got %v", err)
		}
		req := httptest.NewRequest(http.MethodDelete, url+"?local=1", nil).WithContext(ctx)
		req.SetPathValue("name", name)
		w := httptest.NewRecorder()
		player.deleteHandler(w, req)
		if w.Code != http.StatusConflict || len(player.meta) != 0 {
			t.Fatalf("replacement was accepted: status %d, cached %d", w.Code, len(player.meta))
		}
		for _, path := range []string{localMedia, localChat} {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("local copy lost: %v", err)
			}
		}
	})
	t.Run("manual removal during playback verification", func(t *testing.T) {
		other := "other.ts"
		write(filepath.Join(dir, other), media)
		info, err := os.Stat(localMedia)
		if err != nil {
			t.Fatal(err)
		}
		d := testArchive("")
		d.files = archive.entries()
		player := app{archive: d, dir: dir, store: store, ffmpeg: "ffmpeg", ffprobe: "ffprobe"}
		entry := d.files[name]
		// The verifier is waiting for the range response while this handler
		// removes the only other recording through the same listener.
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req := httptest.NewRequest(http.MethodDelete, "/", nil)
			req.SetPathValue("name", other)
			result := httptest.NewRecorder()
			player.deleteHandler(result, req)
			if result.Code != http.StatusOK {
				t.Errorf("manual removal: %d", result.Code)
			}
			http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(media))
		}))
		defer backend.Close()
		d.server.current.url = backend.URL
		if err := player.verifyPlayback(ctx, entry); err != nil {
			t.Fatal(err)
		}
		if moved, err := player.removeVerifiedLocalCopy(localMedia, info, entry, d.files, entry.Size); err != nil || moved != 0 || !unchanged(localMedia, info) {
			t.Fatalf("retention floor violated: moved %d, err %v", moved, err)
		}
	})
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
	// A recent recording is outside the eviction batch but still needs backup.
	a.archiveEvict = true
	if err := a.maintainArchive(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	catalog := a.archive.entries()
	for _, filename := range []string{newName, chatPath(newName)} {
		if _, err := os.Stat(filepath.Join(dir, filename)); err != nil {
			t.Fatalf("recent local copy missing: %v", err)
		}
		if entry, exists := catalog[filename]; !exists || entry.Hashes["MD5"] == "" {
			t.Fatalf("%s is missing from the verified Drive listing", filename)
		}
	}
	if _, err := os.Stat(filepath.Join(remoteDir, "unfinished.ts.part")); !os.IsNotExist(err) {
		t.Fatal("batch upload copied an unfinished file")
	}
	// Keep valid transport headers and timestamps but destroy all AAC payloads.
	damaged, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "45", "-c:a", "aac", "-b:a", "160k", "-mpegts_start_pid", "256", "-f", "mpegts", "pipe:1").Output()
	if err != nil || len(damaged) <= 2*sampleBytes || len(damaged)%tsPacket != 0 {
		t.Fatalf("TS fixture: %v", err)
	}
	damageTrack(damaged, 256)
	write(remoteMedia, damaged)
	write(localMedia, damaged)
	write(localChat, []byte("chat"))
	if info, err := a.probeSource(ctx, localMedia); err != nil || info.Kind != "audio" || info.Duration < 40 {
		t.Fatalf("expected intact metadata: %+v %v", info, err)
	}
	remove(http.StatusConflict)
	if _, ok := a.meta[archive.mediaURL(name)]; ok {
		t.Fatal("replaced recording retained old playback metadata")
	}
	if _, err := a.probeAndDecode(ctx, name); err == nil {
		t.Fatal("generic decoder accepted damaged audio")
	}
	for _, path := range []string{localMedia, localChat} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("damaged archive caused local removal: %v", err)
		}
	}
	// A refresh retires deleted Drive entries without dropping local metadata.
	a.metaMu.Lock()
	a.meta[archive.mediaURL("gone.ts")] = cachedInfo{info: mediaInfo{audio: &fragmentAudio{init: []byte("old")}}}
	a.meta[name] = cachedInfo{size: int64(len(damaged))}
	a.metaMu.Unlock()
	if _, err := a.refreshArchive(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.meta[archive.mediaURL("gone.ts")]; ok {
		t.Fatal("deleted archive metadata retained")
	}
	if _, ok := a.meta[name]; !ok {
		t.Fatal("local metadata dropped")
	}

}

func TestFailedBatchDoesNotBlockOtherRecordings(t *testing.T) {
	now := time.Now()
	d := driveArchive{retryAfter: map[string]time.Time{"bad.ts": now.Add(time.Hour)}}
	bad := recording{Name: "bad.ts", Size: archiveBatchBytes + 1}
	good := recording{Name: "good.ts", Size: archiveBatchBytes}
	for _, at := range []time.Time{now, now.Add(2 * time.Hour)} {
		if got := d.nextBatch([]recording{bad, good}, at, false); len(got) != 1 || got[0].Name != good.Name {
			t.Fatalf("blocked batch: %v", got)
		}
	}
	if got := d.nextBatch([]recording{bad, good}, now.Add(3*time.Hour), false); len(got) != 1 || got[0].Name != bad.Name {
		t.Fatalf("overdue retry starved: %v", got)
	}
	if got := d.nextBatch([]recording{bad}, now, false); len(got) != 0 {
		t.Fatal("retried too early")
	}
	if got := d.nextBatch([]recording{bad}, now.Add(time.Hour), false); len(got) != 1 {
		t.Fatal("failed file never retried")
	}
}

func TestArchiveStaleListingPreservesPlayback(t *testing.T) {
	d := driveArchive{binary: filepath.Join(t.TempDir(), "missing"), files: map[string]archiveEntry{"old.ts": {Name: "old.ts"}}}
	if _, err := d.refresh(context.Background()); err == nil || !d.unavailable() {
		t.Fatal("failed refresh was not reported")
	}
	if _, ok := d.entries()["old.ts"]; !ok {
		t.Fatal("lost last successful listing")
	}
}

func TestExpandedFragmentsVerifyCompleteRecording(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=500", "-t", "80", "-c:a", "aac", "-b:a", "69k", "-movflags", "+empty_moov+default_base_moof", "-frag_duration", "35000000", "-f", "mp4", "pipe:1").Output()
	if err != nil || len(data) <= 2*sampleBytes || len(data) >= 3*sampleBytes {
		t.Fatalf("fragment fixture: %d bytes, %v", len(data), err)
	}
	// The second fragment lies in the gap. Extending the head reads
	// the entire remaining interval and makes trimming possible.
	audio := audioHeader(data[:sampleBytes])
	if audio == nil {
		t.Fatal("missing audio header")
	}
	next, _ := fragment(data[len(audio.init)+8 : sampleBytes])
	tail, _ := fragment(data[len(data)-sampleBytes:])
	middle, _ := fragment(data[sampleBytes : len(data)-sampleBytes])
	if next >= 0 || tail < 0 || middle < 0 {
		t.Fatal("unexpected fragment boundaries")
	}
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		http.ServeContent(w, r, "audio.ts", time.Time{}, bytes.NewReader(data))
	}))
	defer server.Close()
	entry := archiveEntry{Name: "audio.ts", Size: int64(len(data)), Hashes: map[string]string{"MD5": fmt.Sprintf("%x", md5.Sum(data))}}
	d := testArchive(server.URL)
	d.files = map[string]archiveEntry{entry.Name: entry}
	a := app{archive: d, ffmpeg: "ffmpeg", ffprobe: "ffprobe"}
	fallback := testArchiveProxy(t, &a)
	if info, err := a.checkPlayback(ctx, entry); err != nil || info.audio == nil || reads.Load() != 3 {
		t.Fatalf("valid complete recording: %v, reads=%d", err, reads.Load())
	}
	// Only change the catalog checksum. The served file remains playable.
	entry.Hashes = map[string]string{"MD5": strings.Repeat("0", 32)}
	d.files = map[string]archiveEntry{entry.Name: entry}
	if err := a.verifyPlayback(ctx, entry); err == nil || !strings.Contains(err.Error(), "checksum") || fallback.Load() || reads.Load() != 6 {
		t.Fatalf("checksum rejection: %v, fallback=%v, reads=%d", err, fallback.Load(), reads.Load())
	}
}

func TestFragmentedArchivePlayback(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe", "rclone"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dir := t.TempDir()
	t.Setenv("RCLONE_CONFIG", filepath.Join(dir, "rclone.conf"))
	t.Setenv("RCLONE_CONFIG_FIXTURE_TYPE", "alias")
	t.Setenv("RCLONE_CONFIG_FIXTURE_REMOTE", dir)
	if err := os.Mkdir(filepath.Join(dir, "archive"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, fragmentLength := range []string{"200000", "35000000"} {
		t.Run(fragmentLength, func(t *testing.T) {
			file := filepath.Join(dir, "archive", "audio.ts")
			cmd := exec.CommandContext(ctx, "ffmpeg", "-y", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=500", "-t", "100", "-c:a", "aac", "-movflags", "+empty_moov+default_base_moof", "-frag_duration", fragmentLength, "-f", "mp4", file)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			d, err := newDriveArchive("fixture:archive")
			if err != nil {
				t.Fatal(err)
			}
			defer d.server.stop()
			files, err := d.refresh(ctx)
			if err != nil {
				t.Fatal(err)
			}
			entry := files["audio.ts"]
			a := &app{archive: d, ffmpeg: "ffmpeg", ffprobe: "ffprobe"}
			info, err := a.checkPlayback(ctx, entry)
			if err != nil || info.audio == nil || info.audio.hash == "" || info.audio.hash != entry.Hashes["MD5"] || !info.audio.modified.Equal(entry.ModTime) || info.Duration < 99 || info.Duration > 101 {
				t.Fatalf("probe: %+v %v", info, err)
			}
			backend, err := d.acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			d.server.release(backend)
			resp, err := http.Get(backend.url + "/audio.ts")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unprotected backend: %d", resp.StatusCode)
			}
			input, skip, err := a.audioInput(ctx, entry.Name, entry.Size, info, 75)
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			if skip < 0 || skip > 6 || (fragmentLength == "200000" && skip > 1) {
				t.Fatalf("seek missed target by %f", skip)
			}
			cmd = exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", "pipe:0", "-frames:a", "1", "-f", "s16le", "pipe:1")
			cmd.Stdin = input
			if out, err := cmd.Output(); err != nil || len(out) == 0 {
				t.Fatalf("decode failed: %v", err)
			}

			// A catalog change must make new uploads visible immediately without
			// interrupting a reader on the previous rclone process.
			old, err := d.request(ctx, "GET", "audio.ts", "bytes=0-")
			if err != nil {
				t.Fatal(err)
			}
			defer old.Body.Close()
			newName := "new-" + fragmentLength + ".ts"
			if err := os.WriteFile(filepath.Join(dir, "archive", newName), []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := d.refresh(ctx); err != nil {
				t.Fatal(err)
			}
			if data, err := d.readRange(ctx, d.entries()[newName], 0, 3); err != nil || string(data) != "new" {
				t.Fatalf("new upload unavailable: %s %v", data, err)
			}
			if n, err := io.Copy(io.Discard, old.Body); err != nil || n != entry.Size {
				t.Fatalf("old stream interrupted: %d %v", n, err)
			}
		})
	}
}

func TestDownloadSlots(t *testing.T) {
	dir := t.TempDir()
	files := make(map[string]archiveEntry)
	for _, name := range []string{"first.ts", "second.ts", "third.ts"} {
		files[name] = archiveEntry{Name: name}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a := &app{dir: dir, archive: &driveArchive{files: files}, restoring: map[string]bool{"first.ts": true}}
	request := func(name string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.SetPathValue("name", name)
		w := httptest.NewRecorder()
		a.restoreHandler(w, req)
		if w.Code != want {
			t.Fatalf("download %s: got %d, want %d", name, w.Code, want)
		}
	}
	request("first.ts", http.StatusTooManyRequests)
	request("second.ts", http.StatusOK)
	if len(a.restoring) != 1 {
		t.Fatal("download slot leaked")
	}
	a.restoring["second.ts"] = true
	request("third.ts", http.StatusTooManyRequests)
}

func TestLocalRemovalRechecksStarAndChat(t *testing.T) {
	dir := t.TempDir()
	store, err := loadWatched(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := &app{dir: dir, store: store}
	name := "starred.ts"
	path := filepath.Join(dir, name)
	data := []byte("recording")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	entry := archiveEntry{Name: name, Size: info.Size(), Hashes: map[string]string{"MD5": fmt.Sprintf("%x", md5.Sum(data))}}
	if err := store.setFavorite(name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := a.removeVerifiedLocalCopy(path, info, entry, nil, 0); err == nil || !unchanged(path, info) {
		t.Fatal("starred recording was removed")
	}
	if !unchanged(chatPath(path), nil) {
		t.Fatal("missing chat reported changed")
	}
	if err := os.WriteFile(chatPath(path), data, 0600); err != nil {
		t.Fatal(err)
	}
	if unchanged(chatPath(path), nil) {
		t.Fatal("new chat was not detected")
	}
}

func TestArchiveRetriesTemporaryFailure(t *testing.T) {
	calls := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Header.Get("Range")
		if len(calls) == 1 {
			http.Error(w, "temporary", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Range", "bytes 10-12/20")
		w.Header().Set("Content-Length", "3")
		w.WriteHeader(http.StatusPartialContent)
		io.WriteString(w, "abc")
	}))
	defer server.Close()
	d := testArchive(server.URL)
	b, err := d.readRange(context.Background(), archiveEntry{Name: "audio.ts", Size: 20}, 10, 3)
	if err != nil || string(b) != "abc" || len(calls) != 2 || <-calls != "bytes=10-12" || <-calls != "bytes=10-12" {
		t.Fatalf("range retry failed: %s %v", b, err)
	}
}

func testArchive(url string) *driveArchive {
	ready := make(chan struct{})
	close(ready)
	return &driveArchive{server: archiveServer{current: &archiveBackend{ready: ready, url: url, cancel: func() {}}}}
}

func TestArchiveStartupWaitCancellation(t *testing.T) {
	b := &archiveBackend{ready: make(chan struct{}), cancel: func() {}}
	d := &driveArchive{server: archiveServer{current: b}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := d.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("startup wait: %v", err)
	}
	if b.users != 0 || d.server.current != b {
		t.Fatal("cancelled waiter disturbed shared startup")
	}
}

func TestArchiveReadDeadline(t *testing.T) {
	reader, writer := net.Pipe()
	defer reader.Close()
	defer writer.Close()
	c := archiveConn{reader, 50 * time.Millisecond}
	var data [1]byte
	if _, err := c.Read(data[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("stalled read: %v", err)
	}
	go writer.Write([]byte("x"))
	if _, err := c.Read(data[:]); err != nil || data[0] != 'x' {
		t.Fatalf("read deadline did not reset: %v", err)
	}
}

func TestSeekDoesNotRepeatEmptyRanges(t *testing.T) {
	seen := make(map[string]bool)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		interval := r.Header.Get("Range")
		if seen[interval] {
			t.Errorf("repeated %s", interval)
		}
		seen[interval] = true
		var from, to int64
		if _, err := fmt.Sscanf(interval, "bytes=%d-%d", &from, &to); err != nil {
			t.Errorf("unbounded fallback %q", interval)
			w.WriteHeader(416)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/500000000", from, to))
		w.Header().Set("Content-Length", fmt.Sprint(to-from+1))
		w.WriteHeader(206)
		w.Write(make([]byte, to-from+1))
	}))
	defer server.Close()
	a := app{archive: testArchive(server.URL)}
	a.archive.files = map[string]archiveEntry{"x.ts": {Size: 500000000}}
	info := mediaInfo{Duration: 20000, audio: &fragmentAudio{scale: 48000}}
	if input, _, err := a.audioInput(context.Background(), "x.ts", 500000000, info, 10000); err == nil {
		input.Close()
		t.Fatal("unbounded seek accepted")
	}
}

func archiveAudioFixture(t *testing.T) []byte {
	t.Helper()
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	data, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "45", "-c:a", "aac", "-b:a", "160k", "-f", "mpegts", "pipe:1").Output()
	if err != nil || len(data) <= 2*sampleBytes || !transportStream(data, int64(len(data))) {
		t.Fatalf("TS fixture: %d %v", len(data), err)
	}
	return data
}

func TestSharedDriveProbeAndChecksumChange(t *testing.T) {
	data := archiveAudioFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	t.Run("slow uncached header overlaps tail retries", func(t *testing.T) {
		var heads, tails atomic.Int32
		tailRetried := make(chan struct{})
		headRange := fmt.Sprintf("bytes=0-%d", sampleBytes-1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			head := r.Header.Get("Range") == headRange
			counter := &tails
			if head {
				counter = &heads
			}
			attempt := counter.Add(1)
			if attempt == 1 {
				<-r.Context().Done()
				return
			}
			if !head && attempt == 2 {
				close(tailRetried)
			}
			// The head can finish only if the second tail read is already
			// under way. This checks overlap without a narrow timing window.
			select {
			case <-tailRetried:
				http.ServeContent(w, r, "audio.ts", time.Time{}, bytes.NewReader(data))
			case <-r.Context().Done():
			}
		}))
		defer server.Close()
		d := testArchive(server.URL)
		d.probeTimeout = 10 * time.Second
		player := app{archive: d, ffprobe: "ffprobe", ffmpeg: "ffmpeg"}
		info, err := player.checkPlayback(ctx, archiveEntry{Name: "audio.ts", Size: int64(len(data))})
		if err != nil || info.Kind != "audio" || heads.Load() != 2 || tails.Load() != 2 {
			t.Fatalf("head=%d tail=%d info=%+v err=%v", heads.Load(), tails.Load(), info, err)
		}
	})
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		http.ServeContent(w, r, "audio.ts", time.Time{}, bytes.NewReader(data))
	}))
	defer server.Close()
	d := testArchive(server.URL)
	entry := archiveEntry{Name: "audio.ts", Size: int64(len(data)), Hashes: map[string]string{"MD5": "original"}}
	d.files = map[string]archiveEntry{entry.Name: entry}
	a := &app{archive: d, dir: t.TempDir(), ffprobe: "ffprobe", ffmpeg: "ffmpeg"}
	if err := os.WriteFile(filepath.Join(a.dir, entry.Name), data, 0600); err != nil {
		t.Fatal(err)
	}
	probe := func(ctx context.Context) error {
		info, err := a.probe(ctx, entry.Name, d.mediaURL(entry.Name), entry.Size, entry.ModTime)
		if err == nil && (info.Kind != "audio" || info.Duration < 44 || info.Duration > 46) {
			return fmt.Errorf("unexpected TS metadata: %+v", info)
		}
		return err
	}
	first, stop := context.WithCancel(ctx)
	defer stop()
	result := make(chan error, 2)
	go func() { result <- probe(first) }()
	go func() { result <- probe(ctx) }()
	for {
		a.metaMu.Lock()
		waiters := 0
		for _, call := range a.probes {
			waiters += call.waiters
		}
		a.metaMu.Unlock()
		if waiters == 2 && calls.Load() >= 2 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("concurrent samples did not start")
		}
		time.Sleep(time.Millisecond)
	}
	stop()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled probe: %v", err)
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := probe(ctx); err != nil || calls.Load() != 2 {
		t.Fatalf("expected one shared probe and a cache hit, calls=%d err=%v", calls.Load(), err)
	}
	entry.Hashes = map[string]string{"MD5": "replacement"}
	d.mu.Lock()
	d.files = map[string]archiveEntry{entry.Name: entry}
	d.mu.Unlock()
	if err := probe(ctx); err != nil || calls.Load() != 4 {
		t.Fatalf("checksum replacement reused old metadata, calls=%d err=%v", calls.Load(), err)
	}
	if err := a.verifyPlayback(ctx, entry); err != nil || calls.Load() != 6 {
		t.Fatalf("eviction requires fresh playback, calls=%d err=%v", calls.Load(), err)
	}
}

func TestSeekDeadlineEndsAtResponseHeaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow.ts" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Range", "bytes 0-2/3")
		w.Header().Set("Content-Length", "3")
		w.WriteHeader(http.StatusPartialContent)
		w.(http.Flusher).Flush()
		time.Sleep(250 * time.Millisecond)
		io.WriteString(w, "abc")
	}))
	defer server.Close()
	a := app{archive: testArchive(server.URL)}
	a.archive.files = map[string]archiveEntry{"slow.ts": {Size: 10000000}, "ok.ts": {Size: 3}}
	info := mediaInfo{Duration: 600, audio: &fragmentAudio{scale: 48000}}
	if _, _, err := a.openAudio(context.Background(), "slow.ts", 10000000, info, 300, 100*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("seek did not time out: %v", err)
	}
	input, _, err := a.openAudio(context.Background(), "ok.ts", 3, info, 0, 150*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if data, err := io.ReadAll(input); err != nil || string(data) != "abc" {
		t.Fatalf("setup deadline interrupted playback: %q %v", data, err)
	}
}

func TestDriveDiagnosticsDoNotExposeRawOutput(t *testing.T) {
	for _, line := range []string{"invalid_grant", "Error 403: quota exceeded", "429 Too Many Requests", "timeout", "unknown flag"} {
		if reason := driveDiagnostic(line + " secret=PRIVATE"); reason == "" || strings.Contains(reason, "PRIVATE") {
			t.Fatalf("unsafe or missing diagnostic: %q", reason)
		}
	}
	if driveDiagnostic("secret=PRIVATE") != "" || driveDiagnostic("temporary folder q_0tgkkn4299bwpz8xsl17m00000gn") != "" {
		t.Fatal("unrecognized output was logged")
	}
}

func TestRemovalRejectsStaleOrReplacedCatalog(t *testing.T) {
	dir := t.TempDir()
	store, err := loadWatched(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "test.ts")
	data := []byte("media")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	entry := archiveEntry{Name: "test.ts", Size: info.Size(), Hashes: map[string]string{"MD5": fmt.Sprintf("%x", md5.Sum(data))}}
	files := map[string]archiveEntry{entry.Name: entry}
	a := app{store: store, archive: &driveArchive{files: files, stale: true}}
	for _, stale := range []bool{true, false} {
		if !stale {
			a.archive.stale = false
			a.archive.files = map[string]archiveEntry{entry.Name: {Size: entry.Size, Hashes: map[string]string{"MD5": "different"}}}
		}
		if _, err := a.removeVerifiedLocalCopy(path, info, entry, files, 0); err == nil || !unchanged(path, info) {
			t.Fatal("removed recording without a current matching catalog")
		}
	}
}

func TestUnknownFormatSkipsTailSample(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Range") != fmt.Sprintf("bytes=0-%d", sampleBytes-1) {
			t.Errorf("unnecessary sample: %s", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", sampleBytes-1, 3*sampleBytes))
		w.Header().Set("Content-Length", fmt.Sprint(sampleBytes))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(make([]byte, sampleBytes))
	}))
	defer server.Close()
	a := app{archive: testArchive(server.URL), ffprobe: filepath.Join(t.TempDir(), "missing")}
	if _, err := a.checkPlayback(context.Background(), archiveEntry{Name: "unknown.ts", Size: 3 * sampleBytes}); err == nil || requests.Load() != 1 {
		t.Fatalf("expected only a header sample before fallback, requests=%d error=%v", requests.Load(), err)
	}
}

func TestSlowUnknownFormatCancelsTail(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	var tails atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != fmt.Sprintf("bytes=0-%d", sampleBytes-1) {
			if tails.Add(1) == 1 {
				close(started)
				defer close(stopped)
			}
			<-r.Context().Done()
			return
		}
		select {
		case <-started:
			http.ServeContent(w, r, "unknown.ts", time.Time{}, bytes.NewReader(make([]byte, 3*sampleBytes)))
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	d := testArchive(server.URL)
	d.probeTimeout = 4 * time.Second
	a := app{archive: d, ffprobe: filepath.Join(t.TempDir(), "missing")}
	_, err := a.checkPlayback(context.Background(), archiveEntry{Name: "unknown.ts", Size: 3 * sampleBytes})
	if !errors.Is(err, os.ErrNotExist) || tails.Load() != 1 {
		t.Fatalf("expected fallback after canceling one tail, got %d tails, %v", tails.Load(), err)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("unneeded tail remained open")
	}
}

func damageTrack(damaged []byte, pid int) {
	for i := 0; i < len(damaged); i += tsPacket {
		packet := damaged[i : i+tsPacket]
		if int(packet[1]&31)<<8|int(packet[2]) != pid || packet[3]&16 == 0 {
			continue
		}
		start := 4
		if packet[3]&32 != 0 {
			start += int(packet[start]) + 1
		}
		if packet[1]&64 != 0 {
			start += 9 + int(packet[start+8])
		}
		clear(packet[start:])
	}

}

func TestMixedArchiveRequiresBothTracks(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	a := app{ffmpeg: "ffmpeg", ffprobe: "ffprobe"}
	fixture := func(audio bool) []byte {
		t.Helper()
		args := []string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25"}
		if audio {
			args = append(args, "-f", "lavfi", "-i", "sine=frequency=440", "-c:a", "aac")
		}
		args = append(args, "-t", "10", "-c:v", "mpeg2video", "-b:v", "1M", "-mpegts_start_pid", "256", "-f", "mpegts", "pipe:1")
		data, err := exec.CommandContext(ctx, "ffmpeg", args...).Output()
		if err != nil || len(data) <= 2*sampleBytes || !transportStream(data, int64(len(data))) {
			t.Fatalf("fixture: %d %v", len(data), err)
		}
		return data
	}
	mixed := fixture(true)
	for _, tc := range []struct {
		name      string
		data      []byte
		pid       int
		wantAudio bool
	}{
		{"both", mixed, 0, true}, {"video only", fixture(false), 0, false}, {"broken audio", mixed, 257, true}, {"broken video", mixed, 256, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Clone(tc.data)
			if tc.pid != 0 {
				damageTrack(data, tc.pid)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.ServeContent(w, r, "recording.ts", time.Time{}, bytes.NewReader(data))
			}))
			defer server.Close()
			d := testArchive(server.URL)
			entry := archiveEntry{Name: "recording.ts", Size: int64(len(data)), Hashes: map[string]string{"MD5": fmt.Sprintf("%x", md5.Sum(data))}}
			d.files = map[string]archiveEntry{entry.Name: entry}
			a.archive = d
			testArchiveProxy(t, &a)
			info, err := a.checkPlayback(ctx, entry)
			if tc.pid != 0 {
				if err == nil {
					t.Fatalf("damaged track %d accepted: %+v", tc.pid, info)
				}
				return
			}
			if err != nil || info.Kind != "video" || info.hasAudio != tc.wantAudio {
				t.Fatalf("good recording rejected: %+v %v", info, err)
			}
		})
	}
}

func TestSeekReservesTimeForSecondAttempt(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Range", "bytes 0-2/3")
		w.Header().Set("Content-Length", "3")
		w.WriteHeader(http.StatusPartialContent)
		io.WriteString(w, "abc")
	}))
	defer server.Close()
	a := app{archive: testArchive(server.URL)}
	a.archive.files = map[string]archiveEntry{"audio.ts": {Size: 3}}
	info := mediaInfo{Duration: 10, audio: &fragmentAudio{scale: 48000}}
	input, _, err := a.openAudio(context.Background(), "audio.ts", 3, info, 0, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if data, err := io.ReadAll(input); err != nil || string(data) != "abc" || calls.Load() != 2 {
		t.Fatalf("retry: %q %d %v", data, calls.Load(), err)
	}
}

func requireFormatsSaved(t *testing.T, d *driveArchive) {
	t.Helper()
	if !d.waitFormats(5 * time.Second) {
		d.stopFormats(time.Second)
		t.Fatal("timed out waiting for the format cache write")
	}
}

func TestDriveOnlyProbeLearnsFormatAfterTailFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var calls atomic.Int32
	both := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		if call == 4 {
			close(both)
		}
		if call >= 3 {
			select {
			case <-both:
			case <-r.Context().Done():
				return
			}
		}
		if call != 1 {
			http.NotFound(w, r)
			return
		}
		data := make([]byte, sampleBytes)
		data[0], data[tsPacket], data[2*tsPacket] = 0x47, 0x47, 0x47
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", sampleBytes-1, tsPacket*4000))
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(data)
	}))
	defer server.Close()
	d := testArchive(server.URL)
	entry := archiveEntry{Name: "remote.ts", Size: tsPacket * 4000, Hashes: map[string]string{"MD5": "a"}}
	d.files = map[string]archiveEntry{entry.Name: entry}
	cache := filepath.Join(t.TempDir(), "archive-formats.json")
	a := app{archive: d}
	for i := 0; i < 2; i++ {
		// A new listener must learn the format from disk alone.
		a.archive = testArchive(server.URL)
		a.archive.loadFormats(cache)
		a.archive.files = d.files
		a.archive.pruneFormats(d.files)
		if supported, known := a.sampleHint(entry); known != (i == 1) || supported != known {
			t.Fatalf("probe %d: unexpected persisted hint supported=%t known=%t", i, supported, known)
		}
		if _, err := a.checkPlayback(ctx, entry); err == nil {
			t.Fatal("failed range accepted")
		}
		requireFormatsSaved(t, a.archive)
	}
	if calls.Load() != 4 || ctx.Err() != nil {
		t.Fatalf("second probe did not fetch both ends in parallel: %d %v", calls.Load(), ctx.Err())
	}
	original := entry
	entry.Hashes = map[string]string{"MD5": "b"}
	a.archive.files = map[string]archiveEntry{entry.Name: entry}
	if _, known := a.sampleHint(entry); known {
		t.Fatal("reused format hint for a different revision")
	}
	a.archive.pruneFormats(a.archive.files)
	requireFormatsSaved(t, a.archive)
	reloaded := testArchive(server.URL)
	reloaded.loadFormats(cache)
	if _, exists := reloaded.sampleFormats[original.formatKey()]; exists {
		t.Fatal("obsolete hint survived cache pruning")
	}
}

func TestFormatPruningOnCatalogChanges(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone required")
	}
	dir := t.TempDir()
	t.Setenv("RCLONE_CONFIG", filepath.Join(t.TempDir(), "rclone.conf"))
	t.Setenv("RCLONE_CONFIG_FIXTURE_TYPE", "alias")
	t.Setenv("RCLONE_CONFIG_FIXTURE_REMOTE", dir)
	remote := filepath.Join(dir, "archive")
	if err := os.Mkdir(remote, 0700); err != nil {
		t.Fatal(err)
	}
	d, err := newDriveArchive("fixture:archive")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	refresh := func() {
		t.Helper()
		if _, err := d.refresh(ctx); err != nil {
			t.Fatal(err)
		}
	}
	d.sampleFormats = map[string]bool{"obsolete": true}
	refresh()
	if len(d.sampleFormats) != 0 || d.unavailable() {
		t.Fatal("empty initial catalog did not prune hints")
	}
	// A sentinel reveals whether the identical listing triggered a scan.
	d.sampleFormats["sentinel"] = true
	refresh()
	if !d.sampleFormats["sentinel"] {
		t.Fatal("unchanged catalog rebuilt hints")
	}
	if err := os.WriteFile(filepath.Join(remote, "new.ts"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	refresh()
	if len(d.sampleFormats) != 0 {
		t.Fatal("changed catalog did not prune obsolete hints")
	}
}

func TestFormatCacheRetriesAfterFilesystemRecovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	path := filepath.Join(dir, "formats.json")
	entry := archiveEntry{Name: "audio.ts", Size: 900000, Hashes: map[string]string{"MD5": "original"}}
	d := &driveArchive{files: map[string]archiveEntry{entry.Name: entry}}
	defer d.stopFormats(time.Second)
	failed := make(chan error, 1)
	var writes atomic.Int32
	d.writeFormats = func(snapshot map[string]bool) error {
		err := saveJSON(path, snapshot)
		if writes.Add(1) == 1 {
			failed <- err
		}
		return err
	}
	start := time.Now()
	d.rememberFormat(entry, true)
	select {
	case err := <-failed:
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("first write: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cache writer did not run")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// No new hint is needed to trigger recovery.
	if !d.waitFormats(5*time.Second) || writes.Load() != 2 || time.Since(start) < 900*time.Millisecond {
		t.Fatalf("expected a delayed retry, writes=%d", writes.Load())
	}
	reloaded := &driveArchive{}
	reloaded.loadFormats(path)
	if !reloaded.sampleFormats[entry.formatKey()] {
		t.Fatal("lost hint after filesystem recovery")
	}
}

func TestFormatCacheBoundedShutdown(t *testing.T) {
	for _, blocked := range []bool{true, false} {
		t.Run(fmt.Sprintf("blocked=%t", blocked), func(t *testing.T) {
			entry := archiveEntry{Name: "audio.ts", Size: 900000, Hashes: map[string]string{"MD5": "original"}}
			d := &driveArchive{files: map[string]archiveEntry{entry.Name: entry}}
			started, release := make(chan struct{}), make(chan struct{})
			var writes atomic.Int32
			d.writeFormats = func(map[string]bool) error {
				if writes.Add(1) == 1 {
					close(started)
				}
				if blocked {
					<-release
				}
				return errors.New("disk unavailable")
			}
			defer func() { close(release); d.stopFormats(time.Second) }()
			d.rememberFormat(entry, true)
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("writer did not start")
			}
			stopped := make(chan struct{})
			go func() { d.stopFormats(100 * time.Millisecond); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(time.Second):
				t.Fatal("shutdown hung on optional cache")
			}
			if !blocked && !d.waitFormats(200*time.Millisecond) {
				t.Fatal("retry sleep survived shutdown")
			}
			d.rememberFormat(entry, false)
			if writes.Load() != 1 {
				t.Fatal("writer retried during shutdown")
			}
		})
	}
}

func TestFormatCacheSlowWriter(t *testing.T) {
	first := archiveEntry{Name: "first.ts", Size: 900000, Hashes: map[string]string{"MD5": "first"}}
	second := archiveEntry{Name: "second.ts", Size: 900000, Hashes: map[string]string{"MD5": "second"}}
	d := &driveArchive{files: map[string]archiveEntry{first.Name: first, second.Name: second}}
	a := app{archive: d}
	started, release := make(chan struct{}), make(chan struct{})
	var writes atomic.Int32
	path := filepath.Join(t.TempDir(), "formats.json")
	d.writeFormats = func(snapshot map[string]bool) error {
		if writes.Add(1) == 1 {
			close(started)
			<-release
		}
		return saveJSON(path, snapshot)
	}
	defer func() { close(release); d.stopFormats(time.Second) }()
	go d.rememberFormat(first, true)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not start")
	}
	ready := make(chan bool, 1)
	go func() {
		supported, known := a.sampleHint(first)
		d.rememberFormat(second, false)
		d.pruneFormats(map[string]archiveEntry{second.Name: second})
		ready <- supported && known
	}()
	select {
	case ok := <-ready:
		if !ok || writes.Load() != 1 {
			t.Fatal("lookup failed or overlapping cache writes")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cache I/O blocked lookup or update")
	}
	release <- struct{}{}
	requireFormatsSaved(t, d)
	reloaded := &driveArchive{}
	reloaded.loadFormats(path)
	if writes.Load() != 2 || !reflect.DeepEqual(reloaded.sampleFormats, map[string]bool{second.formatKey(): false}) {
		t.Fatalf("expected only the latest hints, writes=%d, hints=%v", writes.Load(), reloaded.sampleFormats)
	}
}

func TestFormatCacheRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "formats.json")
	if err := os.WriteFile(path, []byte(`{"partial":true,broken`), 0600); err != nil {
		t.Fatal(err)
	}
	entry := archiveEntry{Name: "test.ts", Size: 900000, Hashes: map[string]string{"MD5": "original"}}
	files := map[string]archiveEntry{entry.Name: entry}
	d := &driveArchive{files: files}
	d.loadFormats(path)
	if len(d.sampleFormats) != 0 {
		t.Fatal("partially loaded a corrupt cache")
	}
	d.rememberFormat(entry, false)
	requireFormatsSaved(t, d)
	reloaded := &driveArchive{files: files}
	reloaded.loadFormats(path)
	a := app{archive: reloaded}
	if supported, known := a.sampleHint(entry); !known || supported {
		t.Fatal("lost unsupported format hint")
	}
	entry.Size++
	reloaded.files = map[string]archiveEntry{entry.Name: entry}
	if _, known := a.sampleHint(entry); known {
		t.Fatal("reused hint after size changed")
	}
}

func TestArchiveRejectsInvalidRangeWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name           string
		status         int
		interval, body string
	}{
		{"ignored", 200, "", "abc"},
		{"short", 206, "bytes 10-12/20", "ab"},
		{"missing header", 206, "", "abc"},
		{"wrong offset", 206, "bytes 11-13/20", "abc"},
		{"changed size", 206, "bytes 10-12/21", "abc"},
		{"missing file", 404, "", "ab"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Range", tc.interval)
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer server.Close()
			data, err := testArchive(server.URL).readRange(context.Background(), archiveEntry{Name: "audio.ts", Size: 20}, 10, 3)
			if !errors.Is(err, errInvalidRange) || data != nil || calls.Load() != 1 {
				t.Fatalf("read %q after %d attempts: %v", data, calls.Load(), err)
			}
		})
	}
}

func TestSeekRejectsWrongOffset(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-2/4")
		w.WriteHeader(http.StatusPartialContent)
		io.WriteString(w, "abc")
	}))
	defer server.Close()
	a := app{archive: testArchive(server.URL)}
	a.archive.files = map[string]archiveEntry{"audio.ts": {Size: 4}}
	info := mediaInfo{Duration: 10, audio: &fragmentAudio{init: []byte{1}, scale: 48000}}
	input, _, err := a.audioInput(context.Background(), "audio.ts", 4, info, 0)
	if err == nil {
		input.Close()
		t.Fatal("accepted bytes 0-2 instead of 1-3")
	}
}

func TestArchiveSequentialSlowSamples(t *testing.T) {
	// Leave 300ms of scheduling margin. An equal split of the
	// remaining time would still cancel the second read early.
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-time.After(1100 * time.Millisecond):
			http.ServeContent(w, r, "audio.ts", time.Time{}, bytes.NewReader([]byte("abcdef")))
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	d := testArchive(server.URL)
	d.probeTimeout = 4800 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), d.probeBudget())
	defer cancel()
	entry := archiveEntry{Name: "audio.ts", Size: 6}
	for _, offset := range []int64{0, 3} {
		data, err := d.readRange(ctx, entry, offset, 3)
		if err != nil || string(data) != "abcdef"[offset:offset+3] {
			t.Fatalf("offset %d: %q %v", offset, data, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("retried a healthy read: %d requests", calls.Load())
	}
}

func TestArchiveSampleExhaustsSharedDeadline(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-r.Context().Done()
	}))
	defer server.Close()
	d := testArchive(server.URL)
	d.probeTimeout = 1500 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), d.probeBudget())
	defer cancel()
	start := time.Now()
	data, err := d.readRange(ctx, archiveEntry{Name: "audio.ts", Size: 6}, 1, 3)
	if !errors.Is(err, context.DeadlineExceeded) || data != nil || calls.Load() != 3 || time.Since(start) > d.probeBudget()+500*time.Millisecond {
		t.Fatalf("shared deadline: %v, %d calls in %v", err, calls.Load(), time.Since(start))
	}
}

func TestArchiveSampleRecoversAfterTwoStalls(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			<-r.Context().Done()
			return
		}
		http.ServeContent(w, r, "audio.ts", time.Time{}, bytes.NewReader([]byte("abcdef")))
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	d := testArchive(server.URL)
	d.probeTimeout = 2 * time.Second
	data, err := d.readRange(ctx, archiveEntry{Name: "audio.ts", Size: 6}, 1, 3)
	if err != nil || string(data) != "bcd" || calls.Load() != 3 || ctx.Err() != nil {
		t.Fatalf("read %q after %d attempts: %v", data, calls.Load(), err)
	}
}

func TestArchiveRetriesTruncatedSample(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "bytes=10-12" {
			t.Errorf("unexpected range %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 10-12/20")
		w.Header().Set("Content-Length", "3")
		w.WriteHeader(http.StatusPartialContent)
		if calls.Add(1) == 1 {
			io.WriteString(w, "x")
			return
		}
		io.WriteString(w, "abc")
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	data, err := testArchive(server.URL).readRange(ctx, archiveEntry{Name: "audio.ts", Size: 20}, 10, 3)
	if err != nil || string(data) != "abc" || calls.Load() != 2 {
		t.Fatalf("read %q after %d attempts: %v", data, calls.Load(), err)
	}
}

func testArchiveProxy(t *testing.T, a *app) *atomic.Bool {
	t.Helper()
	var used atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/archive/media/{name}", func(w http.ResponseWriter, r *http.Request) {
		used.Store(true)
		a.archiveMediaHandler(w, r)
	})
	proxy := httptest.NewServer(mux)
	t.Cleanup(proxy.Close)
	a.archive.base = proxy.URL
	return &used
}

func TestArchiveProbeRetriesBeforeCommandDeadline(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin)
		}
	}
	data, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "2", "-c:a", "aac", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"metadata", "decoder", "small recording"} {
		t.Run(stage, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 && stage != "small recording" {
					<-r.Context().Done()
					return
				}
				http.ServeContent(w, r, "audio.ts", time.Time{}, bytes.NewReader(data))
			}))
			defer server.Close()
			d := testArchive(server.URL)
			entry := archiveEntry{Name: "audio.ts", Size: int64(len(data))}
			d.files = map[string]archiveEntry{entry.Name: entry}
			a := app{archive: d, ffprobe: "ffprobe", ffmpeg: "ffmpeg"}
			testArchiveProxy(t, &a)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			path := d.mediaURL(entry.Name)
			switch stage {
			case "metadata":
				info, err := a.probeSource(ctx, path)
				if err != nil || info.Kind != "audio" {
					t.Fatalf("probe: %+v %v", info, err)
				}
			case "decoder":
				if err := a.decodeTracks(ctx, path, a.archiveInputOptions(path), mediaInfo{Kind: "audio", hasAudio: true}); err != nil {
					t.Fatal(err)
				}
			case "small recording":
				info, err := a.checkPlayback(ctx, entry)
				if err != nil || info.Kind != "audio" || calls.Load() != 1 {
					t.Fatalf("small recording after %d requests: %+v %v", calls.Load(), info, err)
				}
				return
			}
			if calls.Load() < 2 {
				t.Fatal("stalled request was not retried")
			}
		})
	}
}

func TestArchiveFallsBackOnDamagedSyncByte(t *testing.T) {
	data := archiveAudioFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	data[len(data)-sampleBytes/tsPacket*tsPacket] = 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "audio.ts", time.Time{}, bytes.NewReader(data))
	}))
	defer server.Close()
	d := testArchive(server.URL)
	entry := archiveEntry{Name: "audio.ts", Size: int64(len(data))}
	d.files = map[string]archiveEntry{entry.Name: entry}
	a := app{archive: d, ffmpeg: "ffmpeg", ffprobe: "ffprobe"}
	fallback := testArchiveProxy(t, &a)
	info, err := a.checkPlayback(ctx, entry)
	if err != nil || info.Kind != "audio" || info.Duration < 44 || !fallback.Load() {
		t.Fatalf("fallback=%v info=%+v error=%v", fallback.Load(), info, err)
	}
}

func TestArchiveFallsBackBetweenKeyframes(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin)
		}
	}
	if encoders, _ := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output(); !bytes.Contains(encoders, []byte(" libx264 ")) {
		t.Skip("fixture requires libx264")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=30", "-f", "lavfi", "-i", "sine=frequency=440", "-t", "7.2", "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "4500k", "-g", "60", "-c:a", "aac", "-f", "mpegts", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	// Start mid-GOP and leave the next keyframe outside both samples.
	data = data[len(data)/10/tsPacket*tsPacket:]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "video.ts", time.Time{}, bytes.NewReader(data))
	}))
	defer server.Close()
	d := testArchive(server.URL)
	entry := archiveEntry{Name: "video.ts", Size: int64(len(data))}
	d.files = map[string]archiveEntry{entry.Name: entry}
	a := app{archive: d, ffmpeg: "ffmpeg", ffprobe: "ffprobe"}
	fallback := testArchiveProxy(t, &a)
	info, err := a.checkPlayback(ctx, entry)
	if err != nil || info.Kind != "video" || !info.hasAudio || !fallback.Load() {
		t.Fatalf("fallback=%v info=%+v error=%v", fallback.Load(), info, err)
	}
}

func TestCanceledFallbackPreservesFormatHint(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cancel only after FFprobe has opened the fallback request.
		cancel()
		<-r.Context().Done()
	}))
	defer server.Close()
	d := testArchive(server.URL)
	entry := archiveEntry{Name: "audio.ts", Size: 3 * sampleBytes, Hashes: map[string]string{"MD5": "original"}}
	d.files = map[string]archiveEntry{entry.Name: entry}
	d.rememberFormat(entry, false)
	a := app{archive: d, ffprobe: "ffprobe"}
	testArchiveProxy(t, &a)
	if _, err := a.checkPlayback(ctx, entry); err == nil || ctx.Err() != context.Canceled {
		t.Fatalf("expected cancellation during fallback, got %v (context %v)", err, ctx.Err())
	}
	if supported, known := a.sampleHint(entry); !known || supported {
		t.Fatal("canceling fallback discarded the cached format hint")
	}
}

func TestFallbackRejectsPlayableReplacementAndRelearnsFormat(t *testing.T) {
	data := archiveAudioFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var replaced atomic.Bool
	replaced.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := data
		if replaced.Load() {
			body = data[:len(data)/2/tsPacket*tsPacket]
		}
		http.ServeContent(w, r, "audio.ts", time.Time{}, bytes.NewReader(body))
	}))
	defer server.Close()
	d := testArchive(server.URL)
	entry := archiveEntry{Name: "audio.ts", Size: int64(len(data)), Hashes: map[string]string{"MD5": fmt.Sprintf("%x", md5.Sum(data))}}
	d.files = map[string]archiveEntry{entry.Name: entry}
	cache := filepath.Join(t.TempDir(), "formats.json")
	d.loadFormats(cache)
	d.rememberFormat(entry, false)
	a := app{archive: d, ffmpeg: "ffmpeg", ffprobe: "ffprobe"}
	used := testArchiveProxy(t, &a)
	if _, err := a.inspectSample(ctx, data[:len(data)/2/tsPacket*tsPacket], "mpegts"); err != nil {
		t.Fatalf("replacement must be playable: %v", err)
	}
	if err := a.verifyPlayback(ctx, entry); err == nil || !used.Load() || len(a.meta) != 0 {
		t.Fatalf("fallback replacement: err=%v used=%v cached=%d", err, used.Load(), len(a.meta))
	}
	requireFormatsSaved(t, d)
	reloaded := testArchive(server.URL)
	reloaded.loadFormats(cache)
	reloaded.files = d.files
	a.archive = reloaded
	reloaded.base = d.base
	if _, known := a.sampleHint(entry); known {
		t.Fatal("failed fallback hint survived restart")
	}
	replaced.Store(false)
	used.Store(false)
	if err := a.verifyPlayback(ctx, entry); err != nil || used.Load() {
		t.Fatalf("did not recover with samples: %v", err)
	}
	requireFormatsSaved(t, reloaded)
	if supported, known := a.sampleHint(entry); !supported || !known {
		t.Fatal("did not relearn format")
	}
}

func TestArchiveProxyValidatesCatalogSizeAndRange(t *testing.T) {
	for _, tc := range []struct {
		request  string
		status   int
		length   int64
		interval string
		want     bool
	}{
		{"", 200, 10, "", true},
		{"", 200, 11, "", false},
		{"bytes=2-", 206, 8, "bytes 2-9/10", true},
		{"bytes=2-4", 206, 3, "bytes 3-5/10", false},
		{"bytes=2-4", 206, 3, "bytes 2-4/11", false},
		{"bytes=2-40", 206, 8, "bytes 2-9/10", true},
		{"bytes=-3", 206, 3, "bytes 7-9/10", true},
		{"bytes=2-", 200, 10, "", false},
		{"bytes=10-", 206, 0, "bytes 10-9/10", false},
	} {
		resp := &http.Response{StatusCode: tc.status, ContentLength: tc.length, Header: make(http.Header)}
		resp.Header.Set("Content-Range", tc.interval)
		if got := validArchiveResponse(resp, tc.request, 10); got != tc.want {
			t.Errorf("%+v got %v", tc, got)
		}
	}
}

func TestArchiveShutdownWaitsForAllBackends(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone required")
	}
	dir := t.TempDir()
	t.Setenv("RCLONE_CONFIG", filepath.Join(dir, "rclone.conf"))
	t.Setenv("RCLONE_CONFIG_FIXTURE_TYPE", "alias")
	t.Setenv("RCLONE_CONFIG_FIXTURE_REMOTE", dir)
	if err := os.Mkdir(filepath.Join(dir, "archive"), 0700); err != nil {
		t.Fatal(err)
	}
	d, err := newDriveArchive("fixture:archive")
	if err != nil {
		t.Fatal(err)
	}
	defer d.server.stop()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	first, err := d.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.server.release(first)
	d.server.invalidate()
	second, err := d.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.server.release(second)
	d.server.stop()
	for _, b := range []*archiveBackend{first, second} {
		select {
		case <-b.exited:
		default:
			t.Fatal("shutdown returned before rclone exited")
		}
	}
	if _, err := d.acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("server restarted: %v", err)
	}
}

func TestPruneRetriesKeepsLocalRecordings(t *testing.T) {
	until := time.Now().Add(time.Hour)
	d := driveArchive{retryAfter: map[string]time.Time{"gone.ts": until, "kept.ts": until}}
	d.pruneRetries([]recording{{Name: "kept.ts", Favorite: true}})
	if len(d.retryAfter) != 1 || d.retryAfter["kept.ts"] != until {
		t.Fatalf("remaining retries: %v", d.retryAfter)
	}
}

func TestSeekRejectsSameSizeReplacement(t *testing.T) {
	for _, tc := range []struct {
		hash      string
		replaceAt int32
	}{{"original", 1}, {"original", 2}, {"", 1}, {"", 2}} {
		t.Run(fmt.Sprintf("hash=%s/request=%d", tc.hash, tc.replaceAt), func(t *testing.T) {
			data := make([]byte, 1024)
			entry := archiveEntry{Name: "audio.ts", Size: int64(len(data)), ModTime: time.Unix(100, 0)}
			if tc.hash != "" {
				entry.Hashes = map[string]string{"MD5": tc.hash}
			}
			d := testArchive("")
			d.files = map[string]archiveEntry{entry.Name: entry}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == tc.replaceAt {
					replacement := entry
					if tc.hash == "" {
						replacement.ModTime = entry.ModTime.Add(time.Second)
					} else {
						replacement.Hashes = map[string]string{"MD5": "replacement"}
					}
					d.mu.Lock()
					d.files = map[string]archiveEntry{entry.Name: replacement}
					d.mu.Unlock()
				}
				http.ServeContent(w, r, entry.Name, time.Time{}, bytes.NewReader(data))
			}))
			defer server.Close()
			d.server.current.url = server.URL
			a := app{archive: d}
			info := mediaInfo{Duration: 60, audio: &fragmentAudio{hash: tc.hash, modified: entry.ModTime, scale: 48000}}
			input, _, err := a.audioInput(context.Background(), entry.Name, entry.Size, info, 30)
			if input != nil {
				input.Close()
			}
			if !errors.Is(err, errSeekChanged) || calls.Load() != tc.replaceAt {
				t.Fatalf("seek after replacement: %v, requests=%d", err, calls.Load())
			}
		})
	}
}

func TestPermanentDeleteRequiresCurrentArchiveListing(t *testing.T) {
	dir := t.TempDir()
	store, err := loadWatched(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	const name = "local.ts"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.set([]string{name}, true); err != nil {
		t.Fatal(err)
	}
	a := app{dir: dir, store: store, archive: &driveArchive{}}
	remove := func() int {
		req := httptest.NewRequest(http.MethodDelete, "/", nil)
		req.SetPathValue("name", name)
		w := httptest.NewRecorder()
		a.deleteHandler(w, req)
		return w.Code
	}
	for _, stale := range []bool{false, true} {
		if stale {
			a.archive.files = map[string]archiveEntry{}
			a.archive.stale = true
		}
		if remove() != http.StatusConflict || !store.isWatched(name) {
			t.Fatal("unavailable archive allowed deletion or state loss")
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	a.archive.stale = false
	if remove() != http.StatusOK {
		t.Fatal("current empty catalog blocked deletion")
	}
}

func TestEvictionRecalculatesFloorAfterBackup(t *testing.T) {
	dir := t.TempDir()
	store, err := loadWatched(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-archiveKeepAge - time.Hour)
	path := filepath.Join(dir, "old.ts")
	if err := os.WriteFile(path, []byte("media"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}

	// The initial scan counted a recent 10 GB recording that disappeared during upload.
	before := []recording{{Name: "gone.ts", Size: archiveKeepBytes, Modified: now}, {Name: "old.ts", Size: 5, Modified: old}}
	if batch := archiveCandidates(before, now); len(batch) != 1 || batch[0].Name != "old.ts" {
		t.Fatal("expected old.ts to be eligible before upload")
	}
	d := &driveArchive{retryAfter: map[string]time.Time{"gone.ts": now}}
	a := app{dir: dir, store: store, archive: d}
	if err := a.evictAfterBackup(context.Background(), now, map[string]archiveEntry{}); err != nil {
		t.Fatalf("eviction attempted below retention floor: %v", err)
	}
	if _, err := os.Stat(path); err != nil || len(d.retryAfter) != 0 {
		t.Fatalf("expected old recording retained and obsolete retry removed: %v, %v", err, d.retryAfter)
	}
}

func TestRetentionRecheckedAfterManualRemoval(t *testing.T) {
	dir := t.TempDir()
	store, err := loadWatched(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := app{dir: dir, store: store}
	data := []byte("media")
	entry := archiveEntry{Name: "candidate.ts", Size: int64(len(data)), Hashes: map[string]string{"MD5": fmt.Sprintf("%x", md5.Sum(data))}}
	path := filepath.Join(dir, entry.Name)
	other := filepath.Join(dir, "other.ts")
	for _, file := range []string{path, other} {
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// Use a small floor so the other recording alone satisfies it at selection.
	req := httptest.NewRequest(http.MethodDelete, "/", nil)
	req.SetPathValue("name", "other.ts")
	w := httptest.NewRecorder()
	a.deleteHandler(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("manual removal: %d", w.Code)
	}
	if moved, err := a.removeVerifiedLocalCopy(path, info, entry, nil, entry.Size); err != nil || moved != 0 || !unchanged(path, info) {
		t.Fatalf("retention floor violated: moved %d, err %v", moved, err)
	}
	if err := os.WriteFile(other, data, 0600); err != nil {
		t.Fatal(err)
	}
	if moved, err := a.removeVerifiedLocalCopy(path, info, entry, nil, entry.Size); err != nil || moved != entry.Size {
		t.Fatalf("removal at exact floor: moved %d, err %v", moved, err)
	}
}

func TestRetentionAcrossDirectoryBatches(t *testing.T) {
	a := app{dir: t.TempDir()}
	for i := 0; i < 70; i++ {
		if err := os.WriteFile(filepath.Join(a.dir, fmt.Sprintf("%d.ts", i)), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, floor := range []int64{69, 70} {
		if enough, err := a.hasRetainedBytes("0.ts", floor); err != nil || enough != (floor == 69) {
			t.Fatalf("floor %d: enough=%v err=%v", floor, enough, err)
		}
	}
}
