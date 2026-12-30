package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"time"
)

// Twitch's audio-only MP4 captures have no global seek index. On seekable
// input FFmpeg walks every fragment before returning the first audio packet.
const sampleBytes = 256 << 10
const maxSampleBytes = 4 << 20

type fragmentAudio struct {
	modified time.Time
	hash     string
	init     []byte
	scale    float64
	first    float64
}

// Find a complete movie fragment and its decode timestamp. Restrict the fast
// path to independently addressable fragments with a following media box.
func fragment(data []byte) (int, uint64) {
	for pos := 0; pos+16 <= len(data); {
		n := bytes.Index(data[pos+4:], []byte("moof"))
		if n < 0 {
			break
		}
		pos += n
		size := int(binary.BigEndian.Uint32(data[pos:]))
		if size >= 32 && size <= len(data)-pos-8 && string(data[pos+size+4:pos+size+8]) == "mdat" {
			box := data[pos : pos+size]
			tfhd := bytes.Index(box, []byte("tfhd"))
			tfdt := bytes.Index(box, []byte("tfdt"))
			if tfhd >= 4 && tfhd+8 <= len(box) && box[tfhd+5]&2 != 0 && tfdt >= 4 && tfdt+12 <= len(box) {
				switch box[tfdt+4] {
				case 0:
					return pos, uint64(binary.BigEndian.Uint32(box[tfdt+8:]))
				case 1:
					if tfdt+16 <= len(box) {
						return pos, binary.BigEndian.Uint64(box[tfdt+8:])
					}
				}
			}
		}
		pos += 8
	}
	return -1, 0
}

func audioHeader(head []byte) *fragmentAudio {
	if len(head) < 8 || string(head[4:8]) != "ftyp" {
		return nil
	}
	offset, stamp := fragment(head)
	if offset < 0 {
		return nil
	}
	init := head[:offset]
	mdhd := bytes.Index(init, []byte("mdhd"))
	if mdhd < 4 || mdhd+20 > len(init) || init[mdhd+4] != 0 || bytes.Count(init, []byte("trak")) != 1 || !bytes.Contains(init, []byte("soun")) {
		return nil
	}
	scale := float64(binary.BigEndian.Uint32(init[mdhd+16:]))
	if scale == 0 {
		return nil
	}
	return &fragmentAudio{init: bytes.Clone(init), scale: scale, first: float64(stamp) / scale}
}

const tsPacket = 188

func transportStream(head []byte, size int64) bool {
	return size%tsPacket == 0 && len(head) > 2*tsPacket && head[0] == 0x47 && head[tsPacket] == 0x47 && head[2*tsPacket] == 0x47
}

// Only use the local header as a scheduling hint. Playback checks always
// inspect bytes read from Drive, even if a matching local file exists.
func (a *app) sampleHint(entry archiveEntry) (supported, known bool) {
	d := a.archive
	d.formatMu.Lock()
	supported, known = d.sampleFormats[entry.formatKey()]
	d.formatMu.Unlock()
	if known && sameBackup(d.entries()[entry.Name], entry) {
		return supported, true
	}
	if a.dir == "" {
		return false, false
	}
	path, info, err := a.file(entry.Name)
	if err != nil || info.Size() != entry.Size {
		return false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	buf := make([]byte, sampleBytes)
	if _, err := io.ReadFull(f, buf); err != nil {
		return false, false
	}
	supported = transportStream(buf, entry.Size) || audioHeader(buf) != nil
	return supported, supported
}

func (entry archiveEntry) verifyComplete(data []byte) error {
	if int64(len(data)) != entry.Size {
		return errors.New("Drive recording size differs from catalog")
	}
	if hash := entry.Hashes["MD5"]; hash != "" && fmt.Sprintf("%x", md5.Sum(data)) != hash {
		return errors.New("Drive recording checksum differs from catalog")
	}
	return nil
}

func (d *driveArchive) probeBudget() time.Duration {
	if d.probeTimeout > 0 {
		return d.probeTimeout
	}
	return defaultProbeTimeout
}

func (a *app) checkPlayback(parent context.Context, entry archiveEntry) (mediaInfo, error) {
	started := time.Now()
	var reads time.Duration
	defer func() {
		if total := time.Since(started); total >= 10*time.Second {
			log.Printf("Slow Drive probe: total=%s initial range reads=%s", total.Round(time.Millisecond), reads.Round(time.Millisecond))
		}
	}()
	ctx, cancel := context.WithTimeout(parent, a.archive.probeBudget())
	defer cancel()
	if entry.Size <= 0 {
		return mediaInfo{}, errors.New("empty archive recording")
	}
	if entry.Size <= 2*sampleBytes {
		// Share the complete file between FFprobe and all mapped decoders.
		data, err := a.archive.readRange(ctx, entry, 0, entry.Size)
		reads = time.Since(started)
		if err != nil {
			return mediaInfo{}, err
		}
		if err := entry.verifyComplete(data); err != nil {
			return mediaInfo{}, err
		}
		return a.inspectSample(ctx, data, archiveFormats)
	}

	parallel, known := a.sampleHint(entry)
	if known && !parallel {
		info, err := a.probeAndDecode(ctx, entry.Name)
		// A canceled caller tells us nothing about the recording format.
		if err != nil && parent.Err() == nil {
			a.archive.forgetUnsupported(entry)
		}
		return info, err
	}
	readStart := time.Now()
	var tail []byte
	var tailErr error
	// Give unfamiliar formats a short head start. If Drive is slow,
	// overlap the ranges so head retries don't starve the tail.
	delay := a.archive.probeInterval(slowHeaderDelay)
	if parallel {
		delay = 0
	}
	tailCtx, cancelTail := context.WithCancel(ctx)
	defer cancelTail()
	done := make(chan struct{})
	readTail := func() {
		defer close(done)
		tail, tailErr = a.archive.readRange(tailCtx, entry, entry.Size-sampleBytes, sampleBytes)
	}
	timer := time.AfterFunc(delay, readTail)
	head, err := a.archive.readRange(ctx, entry, 0, sampleBytes)
	audio := audioHeader(head)
	ts := transportStream(head, entry.Size)
	// Cache the scheduling hint even if the subsequent tail read fails.
	// Each probe still verifies the actual Drive bytes.
	needTail := err == nil && (ts || audio != nil)
	if needTail {
		a.archive.rememberFormat(entry, true)
	}
	if timer.Stop() {
		if needTail {
			readTail()
		}
	} else {
		if !needTail {
			cancelTail()
		}
		<-done
	}
	reads = time.Since(readStart)
	if err != nil {
		return mediaInfo{}, err
	}
	if needTail && tailErr != nil {
		return mediaInfo{}, tailErr
	}
	if ts {
		n := len(head) / tsPacket * tsPacket
		if tail[len(tail)-n] != 0x47 {
			return a.probeAndDecode(ctx, entry.Name)
		}
		info, err := a.inspectSample(ctx, append(head[:n], tail[len(tail)-n:]...), "mpegts")
		if err != nil && ctx.Err() == nil {
			// Both samples can fall between keyframes. Let the demuxer
			// find the first decodable frame in the original recording.
			return a.probeAndDecode(ctx, entry.Name)
		}
		return info, err
	}
	if audio == nil {
		info, err := a.probeAndDecode(ctx, entry.Name)
		if err == nil {
			a.archive.rememberFormat(entry, false)
		}
		return info, err
	}
	// Large fragments can straddle both sample boundaries. Extend only
	// the missing ranges; use the regular demuxer for unsupported layouts.
	var sampleData []byte
	for {
		// Expansion can fill the gap and reveal both fragment boundaries
		// in the same read. Verify all bytes before discarding any of them.
		gap := entry.Size - int64(len(head)+len(tail))
		if gap == 0 {
			sampleData = append(head, tail...)
			if err := entry.verifyComplete(sampleData); err != nil {
				return mediaInfo{}, err
			}
			break
		}
		next, _ := fragment(head[len(audio.init)+8:])
		start, _ := fragment(tail)
		if next >= 0 && start >= 0 {
			sampleData = append(head[:len(audio.init)+8+next], tail[start:]...)
			break
		}
		if len(head) >= maxSampleBytes || len(tail) >= maxSampleBytes {
			return a.probeAndDecode(ctx, entry.Name)
		}
		if next < 0 {
			n := min(int64(len(head)), gap)
			extra, err := a.archive.readRange(ctx, entry, int64(len(head)), n)
			if err != nil {
				return mediaInfo{}, err
			}
			head = append(head, extra...)
			gap -= n
		}
		if start < 0 && gap > 0 {
			n := min(int64(len(tail)), gap)
			extra, err := a.archive.readRange(ctx, entry, entry.Size-int64(len(tail))-n, n)
			if err != nil {
				return mediaInfo{}, err
			}
			tail = append(extra, tail...)
		}
	}
	info, err := a.inspectSample(ctx, sampleData, "mov")
	if err != nil {
		return a.probeAndDecode(ctx, entry.Name)
	}
	if info.Kind != "audio" || info.Duration <= audio.first {
		return mediaInfo{}, errors.New("invalid fragmented audio duration")
	}
	info.Duration -= audio.first
	audio.hash = entry.Hashes["MD5"]
	audio.modified = entry.ModTime
	info.audio = audio
	return info, nil
}

func (a *app) inspectSample(ctx context.Context, sampleData []byte, format string) (mediaInfo, error) {
	// A seekable sample lets ffprobe calculate the last packet's end time.
	sample, err := os.CreateTemp("", "recorder-*.ts")
	if err != nil {
		return mediaInfo{}, err
	}
	defer os.Remove(sample.Name())
	_, err = sample.Write(sampleData)
	closeErr := sample.Close()
	if err != nil || closeErr != nil {
		return mediaInfo{}, errors.Join(err, closeErr)
	}
	return a.inspectAndDecode(ctx, sample.Name(), []string{"-protocol_whitelist", "file", "-format_whitelist", format})
}

func (a *app) probeAndDecode(ctx context.Context, name string) (mediaInfo, error) {
	path := a.archive.mediaURL(name)
	return a.inspectAndDecode(ctx, path, a.archiveInputOptions(path))
}

// Metadata can survive a damaged payload. Require actual decoded output
// for every archive format before publishing a successful probe.
func (a *app) inspectAndDecode(ctx context.Context, path string, options []string) (mediaInfo, error) {
	info, err := a.inspect(ctx, path, options)
	if err != nil {
		return mediaInfo{}, err
	}
	if err := a.decodeTracks(ctx, path, options, info); err != nil {
		return mediaInfo{}, err
	}
	return info, nil
}

func (a *app) decodeTracks(ctx context.Context, path string, options []string, info mediaInfo) error {
	// Check each mapped stream independently. FFmpeg can exit successfully
	// after emitting one video frame even when it decoded no audio.
	decode := func(kind string, output ...string) error {
		args := append([]string{"-nostdin", "-v", "error"}, options...)
		args = append(args, "-i", a.probeInput(ctx, path))
		args = append(args, output...)
		cmd := exec.CommandContext(ctx, a.ffmpeg, args...)
		hideCommandWindow(cmd)
		if data, err := cmd.Output(); err != nil || len(data) == 0 {
			return fmt.Errorf("cannot decode archived %s", kind)
		}
		return nil
	}
	if info.Kind == "video" {
		if err := decode("video", "-map", "0:v:0", "-frames:v", "1", "-vf", "scale=16:16", "-f", "rawvideo", "pipe:1"); err != nil {
			return err
		}
	}
	if info.hasAudio {
		if err := decode("audio", "-map", "0:a:0", "-frames:a", "1", "-f", "s16le", "pipe:1"); err != nil {
			return err
		}
	}
	return nil
}

// Interpolate between known byte/time positions. Only move the playback
// anchor forward when its timestamp is at or before the requested position.
func (a *app) audioInput(ctx context.Context, name string, size int64, info mediaInfo, start float64) (io.ReadCloser, float64, error) {
	return a.openAudio(ctx, name, size, info, start, 45*time.Second)
}

// Bound all range lookups and the final response headers together. Once
// open, the stream follows the caller's lifetime and the read idle timeout.
func (a *app) openAudio(ctx context.Context, name string, size int64, info mediaInfo, start float64, timeout time.Duration) (io.ReadCloser, float64, error) {
	setup, cancel := context.WithCancel(context.WithValue(ctx, seekDeadlineKey{}, time.Now().Add(timeout)))
	timer := time.AfterFunc(timeout, cancel)
	input, skip, err := a.seekAudio(setup, name, size, info, start)
	if !timer.Stop() {
		cancel()
		if input != nil {
			input.Close()
		}
		return nil, 0, context.DeadlineExceeded
	}
	if err != nil {
		cancel()
		return nil, 0, err
	}
	return &archiveBody{input, cancel}, skip, nil
}

var errSeekChanged = errors.New("Drive recording changed during seek")

func (a *app) seekAudio(ctx context.Context, name string, size int64, info mediaInfo, start float64) (io.ReadCloser, float64, error) {
	audio := info.audio
	// A refresh can rotate the backend between any two range requests.
	changed := func() bool {
		return !a.archive.matchesRevision(name, size, audio.modified, audio.hash)
	}
	if changed() {
		return nil, 0, errSeekChanged
	}
	lo, hi := int64(len(audio.init)), size
	low, high := 0.0, info.Duration
	window := int64(sampleBytes)
	var lastOffset, lastLength int64
	for attempt := 0; attempt < 10 && start-low > 4 && hi-lo > 8; attempt++ {
		window = min(window, hi-lo)
		offset := lo + int64(float64(hi-lo)*(start-low)/(high-low))
		offset = max(lo, min(offset-window/2, hi-window))
		if offset == lastOffset && window == lastLength {
			break
		}
		lastOffset, lastLength = offset, window
		buf, err := a.archive.readRange(ctx, archiveEntry{Name: name, Size: size}, offset, window)
		if err != nil {
			return nil, 0, err
		}
		if changed() {
			return nil, 0, errSeekChanged
		}
		previousLo, previousHi := lo, hi
		for cursor := 0; cursor < len(buf); {
			n, stamp := fragment(buf[cursor:])
			if n < 0 {
				break
			}
			cursor += n
			seconds := float64(stamp)/audio.scale - audio.first
			if seconds > start {
				hi, high = offset+int64(cursor), seconds
				break
			}
			if seconds >= low {
				lo, low = offset+int64(cursor), seconds
			}
			cursor += 8
		}
		if hi-lo <= 8 || window == previousHi-previousLo {
			break
		}
		if lo == previousLo && hi == previousHi {
			if window >= maxSampleBytes {
				break
			}
			window *= 2
		}
	}
	// Never silently read hours of audio from the start on a failed seek.
	if start-low > 120 && hi-lo > maxSampleBytes {
		return nil, 0, errors.New("could not locate a nearby audio fragment")
	}
	resp, err := a.archive.request(ctx, "GET", name, fmt.Sprintf("bytes=%d-", lo))
	if err != nil {
		return nil, 0, err
	}
	if changed() {
		resp.Body.Close()
		return nil, 0, errSeekChanged
	}
	if !validArchiveRange(resp, size-lo, fmt.Sprintf("bytes %d-%d/%d", lo, size-1, size)) {
		resp.Body.Close()
		return nil, 0, errors.New("invalid audio range")
	}
	return struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(audio.init), resp.Body), resp.Body}, start - low, nil
}
