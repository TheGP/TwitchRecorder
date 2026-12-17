package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProgressRejectsLateRequestsAndStaleDevices(t *testing.T) {
	dir := t.TempDir()
	name := "dj-2026-12-17.ts"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")
	// Existing numeric progress remains readable without any migration or reset.
	if err := os.WriteFile(statePath, []byte(`{"progress":{"dj-2026-12-17.ts":55}}`), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := loadWatched(statePath)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{dir: dir, store: store}
	mux, err := a.routes()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		client             string
		revision, sequence uint64
		seconds            float64
		status             int
	}{
		{"laptop", 0, 1, 60, 200},
		{"laptop", 0, 3, 75, 200}, // Close save arrives before an older request.
		{"laptop", 1, 2, 65, 409},
		{"phone", 2, 1, 90, 200},
		{"laptop", 2, 4, 20, 409}, // Older tab must not overwrite the phone.
		{"phone", 3, 2, 0, 200},   // An intentional backwards seek is valid.
		{"phone", 3, 1, 90, 409},
	} {
		body, err := json.Marshal(map[string]any{"name": name, "seconds": tc.seconds,
			"stamp": progressStamp{Revision: tc.revision, Client: tc.client, Sequence: tc.sequence}})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/api/progress", strings.NewReader(string(body))))
		if w.Code != tc.status {
			t.Fatalf("%+v: status %d: %s", tc, w.Code, w.Body.String())
		}
		if w.Code == 200 {
			var result struct {
				Seconds float64       `json:"seconds"`
				Stamp   progressStamp `json:"stamp"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if result.Seconds != tc.seconds || result.Stamp.Client != tc.client || result.Stamp.Sequence != tc.sequence {
				t.Fatalf("incorrect acknowledgement: %+v", result)
			}
		}
		// Every response must correspond to durable state, including after conflicts.
		reloaded, err := loadWatched(statePath)
		if err != nil {
			t.Fatal(err)
		}
		_, before, beforeStamp := a.store.status(name)
		_, after, afterStamp := reloaded.status(name)
		if before != after || beforeStamp != afterStamp {
			t.Fatal("progress metadata did not persist atomically")
		}
		a.store = reloaded
	}
	_, position, stamp := a.store.status(name)
	if position != 0 || stamp.Revision != 4 || stamp.Client != "phone" || stamp.Sequence != 2 {
		t.Fatalf("late request lost the seek: %v %+v", position, stamp)
	}
	if err := a.store.set([]string{name}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.setProgress(name, 30, progressStamp{Revision: 4, Client: "phone", Sequence: 3}); err != nil {
		t.Fatal(err)
	}
	if err := a.store.remove(name); err != nil {
		t.Fatal(err)
	}
	_, position, stamp = a.store.status(name)
	if position != 0 || stamp != (progressStamp{}) {
		t.Fatal("delete retained progress metadata")
	}
}

func TestProgressRequiresValidVersionMetadata(t *testing.T) {
	dir := t.TempDir()
	name := "dj-2026-12-17.ts"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := loadWatched(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	a := &app{dir: dir, store: store}
	mux, err := a.routes()
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{
		``, `,"stamp":null`, `,"stamp":{"client":"a","sequence":0}`,
		`,"stamp":{"client":"invalid client","sequence":1}`,
		`,"stamp":{"client":"a","sequence":9007199254740992}`,
		`,"stamp":{"client":"a","sequence":1,"revision":9007199254740992}`,
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, "/api/progress", strings.NewReader(`{"name":"`+name+`","seconds":10`+suffix+`}`)))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid stamp %s: status %d", suffix, w.Code)
		}
	}
	_, position, stamp := store.status(name)
	if position != 0 || stamp != (progressStamp{}) {
		t.Fatal("invalid request changed progress")
	}
}
