package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestListenAddresses(t *testing.T) {
	for _, test := range []struct {
		name string
		cfg  config
		want int
	}{
		{"local default", config{ListenAddr: "127.0.0.1:8787"}, 1},
		{"optional LAN", config{ListenAddr: "127.0.0.1:8787", LANListenAddr: "192.168.1.103:8787"}, 2},
		{"public primary", config{ListenAddr: "8.8.8.8:8787"}, 0},
		{"wildcard primary", config{ListenAddr: "0.0.0.0:8787"}, 0},
		{"public LAN", config{ListenAddr: "127.0.0.1:8787", LANListenAddr: "8.8.8.8:8787"}, 0},
		{"wildcard LAN", config{ListenAddr: "127.0.0.1:8787", LANListenAddr: "0.0.0.0:8787"}, 0},
		{"hostname LAN", config{ListenAddr: "127.0.0.1:8787", LANListenAddr: "example.com:8787"}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			addresses, err := listenAddresses(test.cfg)
			if test.want == 0 {
				if err == nil {
					t.Fatal("expected invalid network address to be rejected")
				}
				return
			}
			if err != nil || len(addresses) != test.want || addresses[0] != test.cfg.ListenAddr {
				t.Fatalf("listenAddresses = %v, %v", addresses, err)
			}
			if test.want == 2 && addresses[1] != test.cfg.LANListenAddr {
				t.Fatalf("LAN address = %q", addresses[1])
			}
		})
	}
}

func TestLocalHostOnlyRejectsUntrustedRequests(t *testing.T) {
	const addr = "192.168.1.103:8787"
	handler := localHostOnly(addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, test := range []struct {
		host, peer string
		want       int
	}{
		{addr, "192.168.1.25:50000", http.StatusNoContent},
		{addr, "127.0.0.1:50000", http.StatusNoContent},
		{"attacker.example:8787", "192.168.1.25:50000", http.StatusForbidden},
		{addr, "203.0.113.25:50000", http.StatusForbidden},
	} {
		request := httptest.NewRequest(http.MethodGet, "http://"+test.host+"/", nil)
		request.RemoteAddr = test.peer
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != test.want {
			t.Fatalf("host %q, peer %q: status %d, want %d", test.host, test.peer, response.Code, test.want)
		}
	}
}

func TestWatchedStatusPersistsAndBulkUpdate(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"alpha-2026-09-21.ts", "beta-2026-09-21.ts"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("sample"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "unfinished.ts.part"), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(t.TempDir(), "state.json")
	store, err := loadWatched(storePath)
	if err != nil {
		t.Fatal(err)
	}
	serverApp := &app{dir: dir, store: store}
	mux, err := serverApp.routes()
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPatch, "/api/watched", strings.NewReader(`{"names":["alpha-2026-09-21.ts"],"watched":true}`))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("mark one watched: %d %s", response.Code, response.Body.String())
	}
	reloaded, err := loadWatched(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.isWatched("alpha-2026-09-21.ts") || reloaded.isWatched("beta-2026-09-21.ts") {
		t.Fatal("selected watched state did not persist")
	}
	serverApp.store = reloaded
	request = httptest.NewRequest(http.MethodPatch, "/api/watched", strings.NewReader(`{"all":true,"watched":true}`))
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("mark all watched: %d %s", response.Code, response.Body.String())
	}
	files, err := serverApp.files()
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || !files[0].Watched || !files[1].Watched {
		t.Fatalf("completed files or bulk watched state incorrect: %+v", files)
	}
	request = httptest.NewRequest(http.MethodPatch, "/api/watched", strings.NewReader(`{"names":["../state.json"],"watched":true}`))
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("traversal name should be rejected, got %d", response.Code)
	}
	request = httptest.NewRequest(http.MethodGet, "/api/recordings", nil)
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	var result struct {
		Recordings []recording `json:"recordings"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Recordings) != 2 {
		t.Fatalf("expected only completed .ts files, got %d", len(result.Recordings))
	}
	if result.Recordings[0].HasChat || result.Recordings[1].HasChat {
		t.Fatal("recording without a chat sidecar reported chat")
	}
}

func TestProgressPersistsIncludingWatchedRecordings(t *testing.T) {
	dir := t.TempDir()
	name := "alpha-2026-09-21.ts"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(t.TempDir(), "state.json")
	store, err := loadWatched(storePath)
	if err != nil {
		t.Fatal(err)
	}
	serverApp := &app{dir: dir, store: store}
	mux, err := serverApp.routes()
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPatch, "/api/progress", strings.NewReader(`{"name":"alpha-2026-09-21.ts","seconds":65.5,"stamp":{"revision":0,"client":"test","sequence":1}}`))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("save progress: %d %s", response.Code, response.Body.String())
	}
	reloaded, err := loadWatched(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, progress, _ := reloaded.status(name); progress != 65.5 {
		t.Fatalf("progress after reload = %v, want 65.5", progress)
	}
	serverApp.store = reloaded
	request = httptest.NewRequest(http.MethodGet, "/api/recordings", nil)
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	var listed struct {
		Recordings []recording `json:"recordings"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Recordings) != 1 || listed.Recordings[0].Progress != 65.5 {
		t.Fatalf("listing omitted progress: %+v", listed.Recordings)
	}
	request = httptest.NewRequest(http.MethodPatch, "/api/watched", strings.NewReader(`{"names":["alpha-2026-09-21.ts"],"watched":true}`))
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("mark watched: %d %s", response.Code, response.Body.String())
	}
	reloaded, err = loadWatched(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if watched, progress, _ := reloaded.status(name); !watched || progress != 65.5 {
		t.Fatalf("marking watched lost progress: watched=%v progress=%v", watched, progress)
	}
	if _, err := reloaded.setProgress(name, 80, progressStamp{Revision: 1, Client: "test", Sequence: 2}); err != nil {
		t.Fatal(err)
	}
	reloaded, err = loadWatched(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if watched, progress, _ := reloaded.status(name); !watched || progress != 80 {
		t.Fatalf("watched recording cannot resume: watched=%v progress=%v", watched, progress)
	}
}

func TestFavoritesPersistAndProtectRecordingAndChat(t *testing.T) {
	dir := t.TempDir()
	name := "alpha-2026-09-21.ts"
	path := filepath.Join(dir, name)
	for _, file := range []string{path, chatPath(path)} {
		if err := os.WriteFile(file, []byte("sample"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	storePath := filepath.Join(t.TempDir(), "state.json")
	// Existing state files must keep watched status and progress when upgraded.
	if err := os.WriteFile(storePath, []byte(`{"watched":{"beta-2026-09-21.ts":true},"progress":{"alpha-2026-09-21.ts":65.5}}`), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := loadWatched(storePath)
	if err != nil {
		t.Fatal(err)
	}
	serverApp := &app{dir: dir, store: store}
	mux, err := serverApp.routes()
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPatch, "/api/favorites", strings.NewReader(`{"name":"alpha-2026-09-21.ts","favorite":true}`))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("favorite: %d %s", response.Code, response.Body.String())
	}
	if !store.isWatched("beta-2026-09-21.ts") {
		t.Fatal("favorite update lost existing watched status")
	}
	if _, progress, _ := store.status(name); progress != 65.5 {
		t.Fatalf("favorite update lost progress: %v", progress)
	}
	if _, err := store.setProgress(name, 70, progressStamp{Client: "test", Sequence: 1}); err != nil {
		t.Fatal(err)
	}
	if err := store.set([]string{name}, true); err != nil {
		t.Fatal(err)
	}
	reloaded, err := loadWatched(storePath)
	if err != nil {
		t.Fatal(err)
	}
	serverApp.store = reloaded
	files, err := serverApp.files()
	if err != nil || len(files) != 1 || !files[0].Favorite || !files[0].Watched {
		t.Fatalf("favorite did not survive progress, watched update, and reload: %+v (%v)", files, err)
	}
	request = httptest.NewRequest(http.MethodDelete, "/api/recordings/"+name, nil)
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("favorite delete should be blocked: %d %s", response.Code, response.Body.String())
	}
	for _, file := range []string{path, chatPath(path)} {
		if data, err := os.ReadFile(file); err != nil || string(data) != "sample" {
			t.Fatalf("protected file changed: %s (%v)", file, err)
		}
	}
	if !reloaded.isFavorite(name) || !reloaded.isWatched(name) {
		t.Fatal("blocked deletion changed saved status")
	}
	request = httptest.NewRequest(http.MethodPatch, "/api/favorites", strings.NewReader(`{"name":"alpha-2026-09-21.ts","favorite":false}`))
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("remove favorite: %d %s", response.Code, response.Body.String())
	}
	reloaded, err = loadWatched(storePath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.isFavorite(name) || !reloaded.isWatched(name) {
		t.Fatal("unfavorite did not persist or lost watched status")
	}
	request = httptest.NewRequest(http.MethodDelete, "/api/recordings/"+name, nil)
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("unstarred recording should allow deletion: %d %s", response.Code, response.Body.String())
	}
}

func TestFavoriteValidationAndSaveFailure(t *testing.T) {
	dir := t.TempDir()
	name := "alpha.ts"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := loadWatched(filepath.Join(t.TempDir(), "missing", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	serverApp := &app{dir: dir, store: store}
	mux, err := serverApp.routes()
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"name":"../alpha.ts","favorite":true}`,
		`{"name":"missing.ts","favorite":true}`,
		`{"name":"alpha.ts"}`,
		`{"name":"alpha.ts","favorite":null}`,
		`{"name":"alpha.ts","favorite":"true"}`,
		`{"name":"alpha.ts","favorite":true,"other":1}`,
	} {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/favorites", strings.NewReader(body)))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("invalid request %s: got %d", body, response.Code)
		}
	}
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodPatch, "/api/favorites", strings.NewReader(`{"name":"alpha.ts","favorite":true}`)))
	if response.Code != http.StatusInternalServerError || store.isFavorite(name) {
		t.Fatalf("failed save must not claim protection: %d", response.Code)
	}
}

func TestDeleteRecordingAlsoDeletesChatSidecar(t *testing.T) {
	dir := t.TempDir()
	name := "alpha-2026-09-21.ts"
	chatName := "alpha-2026-09-21.chat.jsonl"
	for _, path := range []string{filepath.Join(dir, name), filepath.Join(dir, chatName)} {
		if err := os.WriteFile(path, []byte("sample"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := loadWatched(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	serverApp := &app{dir: dir, store: store}
	mux, err := serverApp.routes()
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodDelete, "/api/recordings/"+name, nil)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("delete recording: %d %s", response.Code, response.Body.String())
	}
	for _, path := range []string{filepath.Join(dir, name), filepath.Join(dir, chatName)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("deleted file still exists: %s (%v)", path, err)
		}
	}
}

func TestChatSidecarIsListedAndServed(t *testing.T) {
	dir := t.TempDir()
	name := "alpha-2026-09-21.ts"
	chatName := "alpha-2026-09-21.chat.jsonl"
	chat := `{"offset_seconds":12.5,"username":"viewer","message":"hello"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, chatName), []byte(chat), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := loadWatched(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	serverApp := &app{dir: dir, store: store}
	mux, err := serverApp.routes()
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/recordings", nil)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	var listed struct {
		Recordings []recording `json:"recordings"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Recordings) != 1 || !listed.Recordings[0].HasChat {
		t.Fatalf("chat sidecar not listed: %+v", listed.Recordings)
	}
	request = httptest.NewRequest(http.MethodGet, "/api/recordings/"+name+"/chat", nil)
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.String() != chat {
		t.Fatalf("chat response: %d %q", response.Code, response.Body.String())
	}
}

func TestProfileImageURL(t *testing.T) {
	const want = "https://static-cdn.jtvnw.net/jtv_user_pictures/example-profile_image-300x300.png"
	for _, test := range []struct {
		name string
		page string
		want string
	}{
		{name: "Twitch profile", page: `<meta property="og:image" content="` + want + `"/>`, want: want},
		{name: "Twitter image", page: `<meta name="twitter:image" content="` + want + `"/>`, want: want},
		{name: "attribute order", page: `<meta content="` + want + `" property="og:image">`, want: want},
		{name: "skip unrelated image", page: `<meta property="og:image" content="https://example.com/image.png"><meta name="twitter:image" content="` + want + `">`, want: want},
		{name: "unrelated image", page: `<meta property="og:image" content="https://example.com/image.png">`},
		{name: "missing image", page: `<title>Unavailable</title>`},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := profileImageURL([]byte(test.page)); got != test.want {
				t.Fatalf("profileImageURL() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestServeAvatarImage(t *testing.T) {
	const image = "\x89PNG\r\n\x1a\nimage"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(image))
	}))
	defer server.Close()

	request := httptest.NewRequest(http.MethodGet, "/api/avatars/roice?image=1", nil)
	response := httptest.NewRecorder()
	serveAvatar(response, request, server.URL)
	if response.Code != http.StatusOK || response.Body.String() != image || response.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("image response: status=%d type=%q body=%q", response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}
}

func TestServeAvatarRejectsNonImage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html>not an image</html>"))
	}))
	defer server.Close()

	request := httptest.NewRequest(http.MethodGet, "/api/avatars/roice?image=1", nil)
	response := httptest.NewRecorder()
	serveAvatar(response, request, server.URL)
	if response.Code != http.StatusBadGateway {
		t.Fatalf("non-image response: status=%d, want %d", response.Code, http.StatusBadGateway)
	}
}

func TestServeAvatarMissingImageIsNotCached(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/api/avatars/roice?image=1", nil)
	response := httptest.NewRecorder()
	serveAvatar(response, request, "")
	if response.Code != http.StatusNotFound || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("missing image response: status=%d cache=%q", response.Code, response.Header().Get("Cache-Control"))
	}
}

func TestDownloadStatus(t *testing.T) {
	a := &app{dir: t.TempDir()}
	for _, name := range []string{"clip.ts.download", "clip.chat.jsonl.download", "other.download", "done.ts", "stale.ts.download"} {
		if err := os.WriteFile(filepath.Join(a.dir, name), []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(a.dir, "stale.ts.download"), old, old); err != nil {
		t.Fatal(err)
	}
	status := func() (string, map[string]int64) {
		rec := httptest.NewRecorder()
		a.downloadsHandler(rec, httptest.NewRequest("GET", "/api/downloads", nil))
		var result struct {
			Revision string
			Active   map[string]int64
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Revision, result.Active
	}
	revision, active := status()
	if revision == "" || len(active) != 2 || active["clip.ts"] != 4 || active["clip.chat.jsonl"] != 4 {
		t.Fatalf("unexpected status %q %v", revision, active)
	}
	if err := os.WriteFile(filepath.Join(a.dir, "stale.ts.download"), []byte("resumed"), 0600); err != nil {
		t.Fatal(err)
	}
	if next, resumed := status(); next != revision || resumed["stale.ts"] != 7 {
		t.Fatalf("resumed transfer missing at unchanged revision: %q %v", next, resumed)
	}
}

func TestDownloadsAcrossBatches(t *testing.T) {
	a := &app{dir: t.TempDir()}
	for i := 0; i < 70; i++ {
		if err := os.WriteFile(filepath.Join(a.dir, fmt.Sprintf("clip-%d.ts.download", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, names, err := a.downloads(); err != nil || len(names) != 70 {
		t.Fatalf("got %d downloads, error %v", len(names), err)
	}
}
