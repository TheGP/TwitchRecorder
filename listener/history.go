package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Each installation writes its own snapshot. Devices merge fields independently,
// including a separate field per bookmark. Keep cleared values as tombstones.
type historyEntry struct {
	Time  int64  `json:"t"`
	Value string `json:"v"`
}

const historyLimit = 4 << 20

var historyName = regexp.MustCompile(`^TwitchListener-v1-[0-9a-f]{32}\.json$`)
var historyMarker = regexp.MustCompile(`^b[0-9a-f]{32}$`)

func historyFlag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func historyMillis(seconds float64) string {
	return strconv.FormatInt(int64(math.Round(seconds*1000)), 10)
}

func (s *watchedStore) enableHistory() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.HistoryID == "" {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return "", err
		}
		next := s.data
		next.HistoryID = hex.EncodeToString(id[:])
		// Legacy values have no wall clock. Keep them below any dated edit.
		next.History = make(map[string]historyEntry)
		for name, v := range next.Watched {
			next.History[name+"|w"] = historyEntry{1, historyFlag(v)}
		}
		for name, v := range next.Favorites {
			next.History[name+"|f"] = historyEntry{1, historyFlag(v)}
		}
		for name, v := range next.Progress {
			next.History[name+"|p"] = historyEntry{1, historyMillis(v)}
		}
		for name, items := range next.Bookmarks {
			for _, v := range items {
				next.History[name+"|b"+v.ID] = historyEntry{1, historyMillis(v.Seconds) + ":" + v.Label}
			}
		}
		if err := s.save(next); err != nil {
			return "", err
		}
	}
	name := "TwitchListener-v1-" + s.data.HistoryID + ".json"
	if !historyName.MatchString(name) {
		return "", errors.New("invalid local history ID")
	}
	return name, nil
}

// Called under the store lock. Publish timestamps and player state atomically.
func (s *watchedStore) saveChanges(next watchedFile, changes map[string]string) error {
	if next.HistoryID != "" {
		next.History = maps.Clone(next.History)
		if next.History == nil {
			next.History = make(map[string]historyEntry)
		}
		now := time.Now().UnixMilli()
		for key, value := range changes {
			prev, ok := next.History[key]
			if !ok || prev.Value != value {
				next.History[key] = historyEntry{max(now, prev.Time+1), value}
			}
		}
	}
	return s.save(next)
}

func (e historyEntry) newer(key string, other historyEntry) bool {
	if e.Time != other.Time {
		return e.Time > other.Time
	}
	if strings.HasSuffix(key, "|p") && len(e.Value) != len(other.Value) {
		return len(e.Value) > len(other.Value)
	}
	return e.Value > other.Value
}

func parseHistory(data []byte) (map[string]historyEntry, error) {
	var fields map[string]struct {
		Time  int64   `json:"t"`
		Value *string `json:"v"`
	}
	if len(data) > historyLimit || json.Unmarshal(data, &fields) != nil || fields == nil {
		return nil, errors.New("invalid history document")
	}
	values := make(map[string]historyEntry, len(fields))
	latest := time.Now().Add(24 * time.Hour).UnixMilli()
	for key, item := range fields {
		name, field, _ := strings.Cut(key, "|")
		if !validName(name) || len(name) > 255 || item.Value == nil || item.Time < 1 || item.Time > latest {
			continue
		}
		value := *item.Value
		switch {
		case field == "w" || field == "f":
			if value != "1" && value != "0" {
				continue
			}
		case field == "p" || historyMarker.MatchString(field):
			raw, label, hasLabel := strings.Cut(value, ":")
			if field == "p" || value != "" {
				ms, err := strconv.ParseUint(raw, 10, 32)
				if err != nil || ms > 604800000 || strconv.FormatUint(ms, 10) != raw || hasLabel != (field != "p") || utf8.RuneCountInString(label) > 120 {
					continue
				}
			}
		default:
			continue
		}
		values[key] = historyEntry{item.Time, value}
	}
	return values, nil
}

func (a *app) mergeHistory(incoming map[string]historyEntry) error {
	a.recordingMu.Lock()
	defer a.recordingMu.Unlock()
	s := a.store
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, v := range incoming {
		if !v.newer(key, s.data.History[key]) {
			delete(incoming, key)
		}
	}
	if len(incoming) == 0 {
		return nil
	}
	next := s.data
	next.History = maps.Clone(next.History)
	if next.History == nil {
		next.History = make(map[string]historyEntry)
	}
	next.Watched = maps.Clone(next.Watched)
	next.Favorites = maps.Clone(next.Favorites)
	next.Progress = maps.Clone(next.Progress)
	next.ProgressStamps = maps.Clone(next.ProgressStamps)
	next.Bookmarks = maps.Clone(next.Bookmarks)
	if next.Bookmarks == nil {
		next.Bookmarks = make(map[string][]bookmark)
	}
	changedBookmarks := map[string]bool{}
	for key, entry := range incoming {
		name, field, _ := strings.Cut(key, "|")
		next.History[key] = entry
		switch field {
		case "w", "f":
			flags := next.Watched
			if field == "f" {
				flags = next.Favorites
			}
			if entry.Value == "1" {
				flags[name] = true
			} else {
				delete(flags, name)
			}
		case "p":
			ms, _ := strconv.ParseInt(entry.Value, 10, 64)
			if ms == 0 {
				delete(next.Progress, name)
			} else {
				next.Progress[name] = float64(ms) / 1000
			}
			// Reject pending writes from a browser with an older position.
			next.ProgressStamps[name] = progressStamp{Revision: next.ProgressStamps[name].Revision + 1, Client: "drive", Sequence: 1}
		default:
			changedBookmarks[name] = true
		}
	}
	// Rebuild only modified lists, never modifying slices visible before save.
	for name := range changedBookmarks {
		delete(next.Bookmarks, name)
	}
	if len(changedBookmarks) > 0 {
		for key, entry := range next.History {
			name, field, _ := strings.Cut(key, "|")
			if !changedBookmarks[name] || !strings.HasPrefix(field, "b") || entry.Value == "" {
				continue
			}
			raw, label, _ := strings.Cut(entry.Value, ":")
			ms, _ := strconv.ParseInt(raw, 10, 64)
			next.Bookmarks[name] = append(next.Bookmarks[name], bookmark{ID: field[1:], Seconds: float64(ms) / 1000, Label: label})
		}
		for name := range changedBookmarks {
			items := next.Bookmarks[name]
			if len(items) > 500 {
				return errors.New("history bookmark limit exceeded")
			}
			sort.Slice(items, func(i, j int) bool { return items[i].Seconds < items[j].Seconds })
		}
	}
	return s.save(next)
}

func (a *app) historyLoop(ctx context.Context, root string) {
	// Owner and shortcut filters are Drive-specific. Do not publish history
	// to another backend that happens to use the same archive folder name.
	remotes, err := a.archive.command(ctx, "listremotes", "--long").Output()
	if err != nil {
		log.Printf("Drive history disabled: could not identify the archive backend: %v", err)
		return
	}
	drive := false
	for _, line := range strings.Split(string(remotes), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == root && fields[1] == "drive" {
			drive = true
			break
		}
	}
	if !drive {
		return
	}
	seen := map[string]string{}
	for ctx.Err() == nil {
		if err := a.syncHistory(ctx, root, seen); err != nil && ctx.Err() == nil {
			log.Printf("Drive history: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func (a *app) syncHistory(ctx context.Context, root string, seen map[string]string) error {
	own, err := a.store.enableHistory()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	command := func(args ...string) *exec.Cmd {
		return a.archive.command(ctx, append(args, "--drive-auth-owner-only", "--drive-skip-shortcuts", "--drive-skip-gdocs")...)
	}
	listing, err := command("lsjson", root, "--files-only", "--include", "TwitchListener-v1-*.json", "--hash-type", "MD5").Output()
	if err != nil {
		return fmt.Errorf("list: %w", err)
	}
	var files []archiveEntry
	if err := json.Unmarshal(listing, &files); err != nil {
		return err
	}
	hashes := map[string]string{}
	for _, file := range files {
		if !historyName.MatchString(file.Name) {
			continue
		}
		if _, ok := hashes[file.Name]; ok {
			return errors.New("duplicate history filenames")
		}
		if file.Size < 2 || file.Size > historyLimit || file.Hashes["MD5"] == "" {
			if file.Name != own {
				continue
			}
			return errors.New("invalid local device history file metadata")
		}
		hashes[file.Name] = file.Hashes["MD5"]
	}
	for name, hash := range hashes {
		if seen[name] == hash {
			continue
		}
		data, err := command("cat", root+name, "--count", strconv.Itoa(historyLimit+1)).Output()
		if err != nil {
			return fmt.Errorf("read: %w", err)
		}
		if fmt.Sprintf("%x", md5.Sum(data)) != hash {
			return errors.New("history changed during download")
		}
		incoming, err := parseHistory(data)
		if err != nil {
			return err
		}
		if err := a.mergeHistory(incoming); err != nil {
			return err
		}
		seen[name] = hash
	}
	// State uses copy-on-write throughout. No store lock during network I/O.
	a.store.mu.Lock()
	snapshot := a.store.data.History
	a.store.mu.Unlock()
	if len(snapshot) == 0 {
		return nil
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	if len(data) > historyLimit {
		return errors.New("history file size limit exceeded")
	}
	hash := fmt.Sprintf("%x", md5.Sum(data))
	if hash != hashes[own] {
		upload := command("rcat", root+own)
		upload.Stdin = bytes.NewReader(data)
		if err := upload.Run(); err != nil {
			return fmt.Errorf("upload: %w", err)
		}
		seen[own] = hash
	}
	return nil
}
