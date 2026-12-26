package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"time"
)

var liveRecorderClient = &http.Client{
	Transport: &http.Transport{},
	Timeout:   2 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (a *app) liveRecorderURL() string {
	return "http://127.0.0.1:" + strconv.Itoa(a.liveRecorderPort) + "/live"
}

func (a *app) listLive(ctx context.Context) ([]recording, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.liveRecorderURL(), nil)
	if err != nil {
		return nil, err
	}
	response, err := liveRecorderClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("live recorder returned HTTP %d", response.StatusCode)
	}
	var captures []struct {
		Name    string    `json:"name"`
		Started time.Time `json:"started"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 128*1024)).Decode(&captures); err != nil {
		return nil, err
	}
	files := make([]recording, 0, len(captures))
	for _, capture := range captures {
		if validName(capture.Name) {
			files = append(files, recording{Name: capture.Name, Modified: capture.Started, Live: true, Bookmarks: a.store.bookmarks(capture.Name)})
		}
	}
	return files, nil
}

func (a *app) liveStreamHandler(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if a.liveRecorderPort == 0 || !validName(name) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		return
	}
	input := a.liveRecorderURL() + "/" + url.PathEscape(name)
	command := exec.CommandContext(r.Context(), a.ffmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-rw_timeout", "15000000", "-probesize", "65536", "-analyzeduration", "1000000",
		"-i", input, "-map", "0:a:0", "-c:a", "libmp3lame", "-b:a", "192k",
		"-write_xing", "0", "-flush_packets", "1", "-f", "mp3", "pipe:1")
	hideCommandWindow(command)
	output := &liveAudioWriter{flushWriter: flushWriter{w}}
	command.Stdout = output
	if err := command.Run(); err != nil && r.Context().Err() == nil {
		log.Printf("Live audio failed for %s: %v", name, err)
		if !output.started {
			http.Error(w, "live recording audio unavailable", http.StatusBadGateway)
		}
	}
}

type liveAudioWriter struct {
	flushWriter
	started bool
}

func (w *liveAudioWriter) Write(data []byte) (int, error) {
	w.started = true
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Now().Add(10 * time.Second))
	return w.flushWriter.Write(data)
}
