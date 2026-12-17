package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLiveRecordingListAndGrowingStream(t *testing.T) {
	dir := t.TempDir()
	final := filepath.Join(dir, "testdj-2026-12-17.ts")
	part := final + ".part"
	if err := os.WriteFile(part, []byte(strings.Repeat("x", liveStartBuffer)+"start"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "orphan.ts.part"), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	live := &liveRecordings{captures: make(map[string]liveCapture)}
	finish := live.add(recordingFile{final: final, part: part}, time.Now())
	server := httptest.NewServer(live.routes())
	defer server.Close()
	server.Client().Timeout = 5 * time.Second
	get := func(path string) *http.Response {
		t.Helper()
		response, err := server.Client().Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		return response
	}
	list := get("/live")
	data, err := io.ReadAll(list.Body)
	if err != nil || !strings.Contains(string(data), filepath.Base(final)) || strings.Contains(string(data), "orphan") {
		t.Fatalf("unexpected live list %s: %v", data, err)
	}
	if response := get("/live/orphan.ts"); response.StatusCode != http.StatusNotFound {
		t.Fatalf("orphan stream status = %d", response.StatusCode)
	}
	stream := get("/live/" + filepath.Base(final))
	prefix := make([]byte, liveStartBuffer)
	if _, err := io.ReadFull(stream.Body, prefix); err != nil || !strings.HasSuffix(string(prefix), "start") {
		t.Fatalf("could not read near the live edge: %v", err)
	}

	file, err := os.OpenFile(part, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("later"); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	appended := make([]byte, len("later"))
	if _, err := io.ReadFull(stream.Body, appended); err != nil || string(appended) != "later" {
		t.Fatalf("appended stream bytes = %q, error = %v", appended, err)
	}
	finish()
	if err := os.Rename(part, final); err != nil {
		t.Fatalf("could not finalize while streaming: %v", err)
	}
	if _, err := io.ReadAll(stream.Body); err != nil {
		t.Fatalf("stream did not end cleanly: %v", err)
	}
	list = get("/live")
	if data, err := io.ReadAll(list.Body); err != nil || strings.TrimSpace(string(data)) != "[]" {
		t.Fatalf("finished stream remained listed: %s, error = %v", data, err)
	}
}
