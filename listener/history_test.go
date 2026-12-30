package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func historyTestStore(t *testing.T) *watchedStore {
	t.Helper()
	store, err := loadWatched(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestHistoryMergeAndPersist(t *testing.T) {
	s := historyTestStore(t)
	a := app{store: s}
	const name = "dj.ts"
	const id = "0123456789abcdef0123456789abcdef"
	s.data.Progress[name] = 9
	s.data.Watched[name] = true
	if _, err := s.enableHistory(); err != nil {
		t.Fatal(err)
	}
	if err := s.setFavorite(name, true); err != nil {
		t.Fatal(err)
	}
	apply := func(data string) {
		t.Helper()
		fields, err := parseHistory([]byte(data))
		if err != nil {
			t.Fatal(err)
		}
		if err := a.mergeHistory(fields); err != nil {
			t.Fatal(err)
		}
	}
	apply(`{"dj.ts|p":{"t":1,"v":"10000"},"dj.ts|w":{"t":2,"v":"0"},"dj.ts|f":{"t":2,"v":"0"},"dj.ts|b` + id + `":{"t":3,"v":"3500:Song: two"}}`)
	watched, position, stamp := s.status(name)
	if watched || position != 10 || stamp.Revision != 1 || !s.isFavorite(name) {
		t.Fatal("field clocks not independent")
	}
	if got := s.bookmarks(name); len(got) != 1 || got[0].Seconds != 3.5 || got[0].Label != "Song: two" {
		t.Fatalf("bookmarks: %+v", got)
	}
	if _, err := s.setProgress(name, 12, progressStamp{Client: "old", Sequence: 1}); !errors.Is(err, errStaleProgress) {
		t.Fatalf("stale save: %v", err)
	}
	apply(`{"dj.ts|p":{"t":3,"v":"2000"},"dj.ts|b` + id + `":{"t":4,"v":""}}`)
	apply(`{"dj.ts|p":{"t":2,"v":"25000"},"dj.ts|b` + id + `":{"t":3,"v":"3500:Song: two"}}`)
	reloaded, err := loadWatched(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if _, pos, st := reloaded.status(name); pos != 2 || st.Revision != 2 || len(reloaded.bookmarks(name)) != 0 || reloaded.data.History[name+"|b"+id].Time != 4 {
		t.Fatal("newer seek or deleted bookmark lost")
	}
	if err := reloaded.remove(name); err != nil {
		t.Fatal(err)
	}
	if v := reloaded.data.History[name+"|p"]; v.Time <= 3 || v.Value != "0" {
		t.Fatal("missing clear")
	}
}

func TestHistoryValidation(t *testing.T) {
	fields, err := parseHistory([]byte(`{
        "dj.ts|p":{"t":2,"v":"-99"},
        "dj.ts|w":{"t":0,"v":"1"},
        "dj.ts|f":{"t":2,"v":"true"},
        "dj.ts|b0123456789abcdef0123456789abcdef":{"t":3},
        "dj.ts|bfoo":{"t":3,"v":"35:xyz"},
        "../name.ts|p":{"t":2,"v":"10"},
        "ok.ts|p":{"t":1,"v":"0"}
    }`))
	if err != nil || len(fields) != 1 || fields["ok.ts|p"].Time != 1 {
		t.Fatalf("%v %v", fields, err)
	}
	if _, err := parseHistory([]byte(strings.Repeat(" ", historyLimit) + "{}")); err == nil {
		t.Fatal("accepted oversized history")
	}
}

func TestHistoryLocalRclone(t *testing.T) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone required")
	}
	root := t.TempDir()
	t.Setenv("RCLONE_CONFIG", filepath.Join(t.TempDir(), "rclone.conf"))
	t.Setenv("RCLONE_CONFIG_HISTORYTEST_TYPE", "alias")
	t.Setenv("RCLONE_CONFIG_HISTORYTEST_REMOTE", root)
	drive, err := newDriveArchive("historytest:TwitchRecorder")
	if err != nil {
		t.Fatal(err)
	}
	desktop := &app{archive: drive, store: historyTestStore(t)}
	second := &app{archive: drive, store: historyTestStore(t)}
	caches := map[*app]map[string]string{desktop: {}, second: {}}
	sync := func(a *app) {
		t.Helper()
		if err := a.syncHistory(context.Background(), "historytest:", caches[a]); err != nil {
			t.Fatal(err)
		}
	}
	const name = "test.ts"
	mark := bookmark{ID: strings.Repeat("a", 32), Seconds: 8.75, Label: "A:B"}
	if err := desktop.store.changeBookmark(name, mark, false); err != nil {
		t.Fatal(err)
	}
	sync(desktop)
	sync(second)
	if got := second.store.bookmarks(name); len(got) != 1 || got[0] != mark {
		t.Fatal("missing bookmark")
	}
	if err := second.store.changeBookmark(name, mark, true); err != nil {
		t.Fatal(err)
	}
	if err := desktop.store.setFavorite(name, true); err != nil {
		t.Fatal(err)
	}
	sync(second)
	sync(desktop)
	sync(second)
	if !second.store.isFavorite(name) || len(desktop.store.bookmarks(name)) != 0 {
		t.Fatal("concurrent changes did not converge")
	}
	files, err := os.ReadDir(root)
	if err != nil || len(files) != 2 {
		t.Fatalf("snapshots: %v %v", files, err)
	}
	for _, file := range files {
		raw, err := os.ReadFile(filepath.Join(root, file.Name()))
		var fields map[string]historyEntry
		if err != nil || !historyName.MatchString(file.Name()) || json.Unmarshal(raw, &fields) != nil || len(fields) != 2 || fields[name+"|f"].Value != "1" || fields[name+"|b"+mark.ID].Value != "" {
			t.Fatalf("invalid snapshot %s: %v", raw, err)
		}
	}
}
