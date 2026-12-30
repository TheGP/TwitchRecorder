package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Share Drive connections and directory lookups across FFmpeg's range requests.
// Only the listener knows the random password. Never pass it on the command line.
type archiveServer struct {
	mu      sync.Mutex
	current *archiveBackend
	running map[*archiveBackend]bool
	stopped bool
}

type archiveBackend struct {
	ready         chan struct{}
	exited        chan struct{}
	url, password string
	err           error
	cancel        context.CancelFunc
	users         int
}

var serveAddress = regexp.MustCompile(`http://127\.0\.0\.1:[0-9]+`)

// Limit each socket read, not the lifetime of a recording. A paused player
// can resume later without consuming its timeout while it isn't reading.
type archiveConn struct {
	net.Conn
	idle time.Duration
}

func (c archiveConn) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(c.idle)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

var archiveClient = &http.Client{
	Transport: &http.Transport{
		ResponseHeaderTimeout: 30 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return archiveConn{conn, 45 * time.Second}, nil
		},
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (s *archiveServer) stop() {
	s.mu.Lock()
	s.stopped = true
	var pending []chan struct{}
	for b := range s.running {
		b.cancel()
		pending = append(pending, b.exited)
	}
	s.mu.Unlock()

	// runBackend needs the mutex to retire each process after cmd.Wait.
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for _, exited := range pending {
		select {
		case <-exited:
		case <-timer.C:
			log.Print("Timed out waiting for archive server shutdown")
			return
		}
	}
}

// rclone keeps its own directory cache. Rotate it on catalog changes without
// killing a stream already reading from the previous process.
func (s *archiveServer) invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.current; b != nil {
		s.current = nil
		if b.users == 0 {
			b.cancel()
		}
	}
}

func (s *archiveServer) release(b *archiveBackend) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b.users--
	if b.users == 0 && s.current != b {
		b.cancel()
	}
}

func (d *driveArchive) acquire(ctx context.Context) (*archiveBackend, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := &d.server
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil, context.Canceled
	}
	b := s.current
	if b == nil {
		lifetime, cancel := context.WithCancel(context.Background())
		b = &archiveBackend{ready: make(chan struct{}), exited: make(chan struct{}), cancel: cancel}
		s.current = b
		if s.running == nil {
			s.running = make(map[*archiveBackend]bool)
		}
		s.running[b] = true
		go d.runBackend(lifetime, b)
	}
	b.users++
	s.mu.Unlock()
	select {
	case <-b.ready:
		if b.err == nil {
			return b, nil
		}
		s.release(b)
		return nil, b.err
	case <-ctx.Done():
		s.release(b)
		return nil, ctx.Err()
	}
}

var driveHTTPStatus = regexp.MustCompile(`\b(?:429|403|404)\b`)

// Never log raw rclone stderr. It can contain OAuth responses, private
// remote names, and signed URLs.
func driveDiagnostic(line string) string {
	line = strings.ToLower(line)
	status := driveHTTPStatus.FindString(line)
	switch {
	case strings.Contains(line, "using defaults") && strings.Contains(line, "config file"):
		return ""
	case strings.Contains(line, "invalid_grant"), strings.Contains(line, "oauth"), strings.Contains(line, "401 unauthorized"):
		return "Drive authorization failed"
	case strings.Contains(line, "quota"), strings.Contains(line, "ratelimit"), strings.Contains(line, "rate limit"), status == "429":
		return "Drive quota or rate limit reached"
	case status == "403", strings.Contains(line, "permission denied"):
		return "Drive access denied"
	case strings.Contains(line, "not found"), status == "404":
		return "Drive path or configuration missing"
	case strings.Contains(line, "timeout"), strings.Contains(line, "timed out"), strings.Contains(line, "deadline exceeded"):
		return "Drive connection timed out"
	case strings.Contains(line, "unknown flag"), strings.Contains(line, "unknown command"):
		return "unsupported rclone command or option"
	default:
		return ""
	}
}

func (d *driveArchive) runBackend(ctx context.Context, b *archiveBackend) {
	defer func() {
		b.cancel()
		s := &d.server
		s.mu.Lock()
		delete(s.running, b)
		close(b.exited)
		if s.current == b {
			s.current = nil
		}
		s.mu.Unlock()
		if b.url == "" {
			close(b.ready)
		}
	}()
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		b.err = err
		return
	}
	b.password = hex.EncodeToString(token[:])
	cmd := d.command(ctx, "serve", "http", d.folder, "--addr", "127.0.0.1:0", "--read-only", "--user", "listener", "--poll-interval", "0", "--dir-cache-time", "5m", "--buffer-size", "1M", "--log-level", "NOTICE")
	cmd.Env = append(os.Environ(), "RCLONE_PASS="+b.password)
	stderr, err := cmd.StderrPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		b.err = err
		return
	}
	timer := time.AfterFunc(30*time.Second, b.cancel)
	defer timer.Stop()
	var last string
	var logged time.Time
	scanner := bufio.NewScanner(stderr)
	for scanner.Scan() {
		if addr := serveAddress.FindString(scanner.Text()); b.url == "" && addr != "" && timer.Stop() {
			b.url = addr
			close(b.ready)
			continue
		}
		if reason := driveDiagnostic(scanner.Text()); reason != "" && (reason != last || time.Since(logged) > time.Minute) {
			last, logged = reason, time.Now()
			log.Printf("Archive server: %s", reason)
		}
	}
	if scanner.Err() != nil {
		b.cancel()
		last = "diagnostic stream failed"
	}
	_ = cmd.Wait()
	if b.url == "" {
		if last == "" && ctx.Err() != nil {
			last = "startup canceled or timed out"
		}
		if last == "" {
			last = "exited before reporting its address"
		}
		b.err = fmt.Errorf("rclone HTTP startup: %s (exit %d)", last, cmd.ProcessState.ExitCode())
	} else if ctx.Err() == nil || scanner.Err() != nil {
		log.Printf("Archive server exited unexpectedly (exit %d, reason %q)", cmd.ProcessState.ExitCode(), last)
	}

}

type archiveBody struct {
	io.ReadCloser
	release func()
}

func (b *archiveBody) Close() error {
	defer b.release()
	return b.ReadCloser.Close()
}

// The setup deadline applies only until the final headers arrive. A normal
// context deadline would also cut off the streaming response body.
type seekDeadlineKey struct{}

func (d *driveArchive) request(ctx context.Context, method, name, byteRange string) (*http.Response, error) {
	return d.requestWithRetry(ctx, method, name, byteRange, nil)
}

type archiveSample struct {
	data         []byte
	contentRange string
}

func validArchiveRange(resp *http.Response, length int64, contentRange string) bool {
	return resp.StatusCode == http.StatusPartialContent && resp.ContentLength == length &&
		resp.Header.Get("Content-Range") == contentRange
}

const (
	defaultProbeTimeout = 75 * time.Second
	firstSampleTimeout  = 22 * time.Second
	secondSampleTimeout = 24 * time.Second
	archiveRetryDelay   = 2 * time.Second
	slowHeaderDelay     = 2 * time.Second
)

// Keep the same proportions when running with a shorter probe budget.
func (d *driveArchive) probeInterval(interval time.Duration) time.Duration {
	return interval * (d.probeBudget() / time.Millisecond) / (defaultProbeTimeout / time.Millisecond)
}

// A bounded sample can be retried through the last byte. For streams we
// retry only before returning headers, then the player owns reconnects.
func (d *driveArchive) requestWithRetry(ctx context.Context, method, name, byteRange string, sample *archiveSample) (*http.Response, error) {
	end, bounded := ctx.Deadline()
	seekEnd, seeking := ctx.Value(seekDeadlineKey{}).(time.Time)
	if seeking && (!bounded || seekEnd.Before(end)) {
		end, bounded = seekEnd, true
	}
	retries := 1
	probeSample := sample != nil && bounded && !seeking
	if probeSample {
		// Three attempts share the probe deadline. Leave streaming requests
		// and the shorter seek setup budget on their single retry.
		retries = 2
	}
	for ; retries > 0; retries-- {
		delay := archiveRetryDelay
		attempt := ctx
		var timer *time.Timer
		var cancel context.CancelFunc
		if bounded {
			remaining := time.Until(end)
			if remaining <= 0 {
				return nil, context.DeadlineExceeded
			}
			delay = min(delay, remaining/10)
			limit := (remaining - delay) / 2
			if probeSample {
				// Both ranges use the original budget, capped by the shared deadline.
				delay = min(delay, d.probeInterval(archiveRetryDelay))
				limit = d.probeInterval(firstSampleTimeout)
				if retries == 1 {
					limit = d.probeInterval(secondSampleTimeout)
				}
				limit = min(remaining, limit)
			}
			attempt, cancel = context.WithCancel(ctx)
			timer = time.AfterFunc(limit, cancel)
		}
		resp, err := d.requestOnce(attempt, method, name, byteRange, sample)
		inTime := timer == nil || timer.Stop()
		if inTime && err == nil {
			if cancel != nil {
				resp.Body = &archiveBody{resp.Body, cancel}
			}
			return resp, nil
		}
		if cancel != nil {
			cancel()
		}
		if resp != nil {
			resp.Body.Close()
		}
		if errors.Is(err, errInvalidRange) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
	return d.requestOnce(ctx, method, name, byteRange, sample)
}

var errInvalidRange = errors.New("unexpected Drive range response")

func (d *driveArchive) requestOnce(ctx context.Context, method, name, byteRange string, sample *archiveSample) (*http.Response, error) {
	b, err := d.acquire(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, b.url+"/"+name, nil)
	if err != nil {
		d.server.release(b)
		return nil, err
	}
	req.SetBasicAuth("listener", b.password)
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	resp, err := archiveClient.Do(req)
	if err != nil {
		d.server.release(b)
		return nil, err
	}
	resp.Body = &archiveBody{resp.Body, sync.OnceFunc(func() { d.server.release(b) })}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		resp.Body.Close()
		return nil, fmt.Errorf("Drive request failed: HTTP %d", resp.StatusCode)
	}
	if sample != nil {
		if !validArchiveRange(resp, int64(len(sample.data)), sample.contentRange) {
			resp.Body.Close()
			return nil, fmt.Errorf("%w: HTTP %d, length %d", errInvalidRange, resp.StatusCode, resp.ContentLength)
		}
		if _, err := io.ReadFull(resp.Body, sample.data); err != nil {
			resp.Body.Close()
			return nil, err
		}
	}
	return resp, nil
}

// FFmpeg seeks with single byte ranges. Verify the returned interval and
// catalog size before handing any bytes to the demuxer.
func validArchiveResponse(resp *http.Response, requested string, size int64) bool {
	if requested == "" {
		return resp.StatusCode == http.StatusOK && resp.ContentLength == size
	}
	value, ok := strings.CutPrefix(requested, "bytes=")
	left, right, split := strings.Cut(value, "-")
	if !ok || !split || size <= 0 {
		return false
	}
	start, end := int64(0), size-1
	if left == "" {
		length, err := strconv.ParseInt(right, 10, 64)
		if err != nil || length <= 0 {
			return false
		}
		start = max(0, size-length)
	} else {
		var err error
		start, err = strconv.ParseInt(left, 10, 64)
		if err != nil || start < 0 {
			return false
		}
		if right != "" {
			last, err := strconv.ParseInt(right, 10, 64)
			if err != nil {
				return false
			}
			end = min(end, last)
		}
	}
	return start <= end && validArchiveRange(resp, end-start+1, fmt.Sprintf("bytes %d-%d/%d", start, end, size))
}

func (a *app) serveArchive(w http.ResponseWriter, r *http.Request, name, contentType string) {
	entry, ok := a.archive.entries()[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	if ms, err := strconv.ParseInt(r.URL.Query().Get("probeUntil"), 10, 64); err == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, time.UnixMilli(ms))
		defer cancel()
	}
	resp, err := a.archive.request(ctx, r.Method, name, r.Header.Get("Range"))
	if err != nil {
		http.Error(w, "Drive read failed", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	if !validArchiveResponse(resp, r.Header.Get("Range"), entry.Size) {
		if resp.StatusCode == 416 {
			w.Header().Set("Content-Range", resp.Header.Get("Content-Range"))
			http.Error(w, "invalid range", 416)
			return
		}
		http.Error(w, "Drive read failed", http.StatusBadGateway)
		return
	}
	for _, key := range []string{"Accept-Ranges", "Content-Range", "Content-Length", "Last-Modified"} {
		if v := resp.Header.Get(key); v != "" {
			w.Header().Set(key, v)
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func (d *driveArchive) readRange(ctx context.Context, entry archiveEntry, offset, length int64) ([]byte, error) {
	interval := fmt.Sprintf("%d-%d", offset, offset+length-1)
	sample := archiveSample{data: make([]byte, length), contentRange: fmt.Sprintf("bytes %s/%d", interval, entry.Size)}
	resp, err := d.requestWithRetry(ctx, "GET", entry.Name, "bytes="+interval, &sample)
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	return sample.data, nil
}
