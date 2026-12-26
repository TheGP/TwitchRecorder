package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var validLogin = regexp.MustCompile(`^[A-Za-z0-9_]{1,25}$`)
var validQuality = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]*$`)

type channelConfig struct {
	login   string
	quality string
}

type config struct {
	botLogin      string
	token         string
	telegramBot   string
	telegramChat  string
	telegramProxy string
	chatToken     string
	channels      []channelConfig
	outputDir     string
	pollInterval  time.Duration
	streamlink    string
	livePort      string
	live          *liveRecordings
}

func main() {
	chatTest := flag.String("chat-test", "", "record one Twitch channel's chat for a bounded local test")
	chatTestDuration := flag.Duration("chat-test-duration", time.Minute, "duration for -chat-test")
	chatTestOutput := flag.String("chat-test-output", "", "output .chat.jsonl path for -chat-test")
	flag.Parse()
	var err error
	if *chatTest != "" {
		err = runChatTest(*chatTest, *chatTestDuration, *chatTestOutput)
	} else {
		err = run()
	}
	if err != nil {
		log.Fatal(err)
	}
}

func run() error {
	envHash, err := hashEnvFile(".env")
	if err != nil {
		return fmt.Errorf("read .env: %w", err)
	}
	if err := loadEnv(".env"); err != nil {
		return err
	}
	config, err := readConfig()
	if err != nil {
		return err
	}
	config.outputDir, err = filepath.Abs(config.outputDir)
	if err != nil {
		return fmt.Errorf("resolve output directory: %w", err)
	}
	if err := os.MkdirAll(config.outputDir, 0755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	if _, err := diskFreeBytes(config.outputDir); err != nil {
		return fmt.Errorf("check output directory disk space: %w", err)
	}
	for _, channel := range config.channels {
		if err := primeRecordingSequence(config.outputDir, channel.login, time.Now()); err != nil {
			return fmt.Errorf("initialize recording sequence for %s: %w", channel.login, err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := &http.Client{Timeout: 15 * time.Second}
	telegramClient, err := newTelegramClient(config.telegramProxy)
	if err != nil {
		return err
	}
	if config.telegramProxy != "" {
		log.Print("Telegram alerts use a configured proxy")
	}
	clientID, login, err := validateToken(ctx, client, config.token)
	if err != nil {
		return fmt.Errorf("validate BOT_OAUTH: %w", err)
	}
	if !strings.EqualFold(login, config.botLogin) {
		return fmt.Errorf("BOT_OAUTH belongs to %q, not BOT_LOGIN %q", login, config.botLogin)
	}
	chatIdentity, err := validateChatToken(ctx, client, config.chatToken)
	if err != nil {
		return fmt.Errorf("validate CHAT_OAUTH: %w", err)
	}
	log.Printf("Monitoring %d channels every %s; recordings go to %s", len(config.channels), config.pollInterval, config.outputDir)
	recordings := newRecordingState()
	if config.livePort != "" {
		live, stopLive := serveLiveRecordings(config.livePort)
		defer stopLive()
		config.live = live
	}
	var monitors sync.WaitGroup
	monitors.Add(1)
	go func() {
		defer monitors.Done()
		monitorDisk(ctx, telegramClient, config)
	}()
	for _, channel := range config.channels {
		monitors.Add(1)
		go func(channel channelConfig) {
			defer monitors.Done()
			monitorChannel(ctx, client, clientID, chatIdentity, config, channel, recordings)
		}(channel)
	}
	envTicker := time.NewTicker(5 * time.Second)
	defer envTicker.Stop()
	validationTicker := time.NewTicker(time.Hour)
	defer validationTicker.Stop()
	var candidateHash [32]byte
	hasCandidate := false
	for {
		select {
		case <-ctx.Done():
			monitors.Wait()
			return nil
		case <-recordings.restartReady:
			log.Print(".env changed and no recordings are active; restarting through PM2")
			stop()
			monitors.Wait()
			return errors.New("restart requested after .env change")
		case <-envTicker.C:
			currentHash, err := hashEnvFile(".env")
			if err != nil {
				log.Printf("Cannot check .env for changes: %v", err)
				continue
			}
			if currentHash == envHash {
				hasCandidate = false
				continue
			}
			if !hasCandidate || currentHash != candidateHash {
				candidateHash = currentHash
				hasCandidate = true
				continue
			}
			active := recordings.requestRestart()
			log.Printf(".env changed; waiting for %d active recording(s) before restarting", active)
		case <-validationTicker.C:
			_, validatedLogin, err := validateToken(ctx, client, config.token)
			if err != nil {
				log.Printf("Token validation failed: %v", err)
			} else if !strings.EqualFold(validatedLogin, config.botLogin) {
				log.Printf("Token login changed to %q; update BOT_OAUTH", validatedLogin)
			}
			if _, err := validateChatToken(ctx, client, config.chatToken); err != nil {
				log.Printf("Chat token validation failed: %v", err)
			}
		}
	}
}

func monitorChannel(ctx context.Context, client *http.Client, clientID string, chatIdentity chatIdentity, config config, channel channelConfig, recordings *recordingState) {
	log.Printf("Monitoring %s at %s", channel.login, channel.quality)
	for ctx.Err() == nil {
		streamID, isLive, err := getStream(ctx, client, config.token, clientID, channel.login)
		if err == nil && isLive {
			err = recordingSpaceError(diskFreeBytes(config.outputDir))
		}
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("Recording check failed for %s: %v", channel.login, err)
			}
		} else if isLive && recordings.begin() {
			recording, err := reserveRecordingPath(config.outputDir, channel.login, time.Now())
			if err != nil {
				log.Printf("Cannot choose recording filename for %s: %v", channel.login, err)
			} else {
				log.Printf("%s stream %s is live; recording %s to %s", channel.login, streamID, channel.quality, recording.part)
				chat := chatRecordingFor(recording)
				chatCtx, stopChat := context.WithCancel(ctx)
				chatResult := make(chan chatCaptureResult, 1)
				recordingStarted := time.Now().UTC()
				go func() {
					count, err := recordChat(chatCtx, chatIdentity, channel.login, chat.part, recordingStarted)
					chatResult <- chatCaptureResult{count: count, err: err}
				}()
				args := []string{"--output", recording.part, "https://www.twitch.tv/" + channel.login, channel.quality}
				stopLive := func() {}
				if config.live != nil {
					stopLive = config.live.add(recording, recordingStarted)
				}
				err := runRecordingCommand(ctx, config.streamlink, args, func() (uint64, error) {
					return diskFreeBytes(config.outputDir)
				}, recordingDiskCheckInterval)
				stopLive()
				if err != nil && ctx.Err() == nil {
					log.Printf("Streamlink exited for %s: %v", channel.login, err)
				}
				stopChat()
				chatCapture := <-chatResult
				if chatCapture.err != nil {
					log.Printf("Chat capture for %s was partial: %v", channel.login, chatCapture.err)
				}
				if completed, err := completeRecording(recording); err != nil {
					log.Printf("Cannot finalize recording for %s: %v", channel.login, err)
				} else if completed {
					if err := completeChatRecording(chat); err != nil {
						log.Printf("Cannot finalize chat recording for %s: %v", channel.login, err)
					} else {
						log.Printf("Chat recording ready: %s (%d messages)", chat.final, chatCapture.count)
					}
					log.Printf("Recording ready: %s", recording.final)
				} else if err := discardChatRecordingWithoutMedia(chat); err != nil {
					log.Printf("Cannot discard chat recording without media for %s: %v", channel.login, err)
				}
				log.Printf("Recording stopped for %s stream %s", channel.login, streamID)
			}
			recordings.end()
		}

		select {
		case <-ctx.Done():
		case <-time.After(config.pollInterval):
		}
	}
}

func readConfig() (config, error) {
	config := config{
		botLogin:      strings.TrimSpace(os.Getenv("BOT_LOGIN")),
		token:         strings.TrimPrefix(strings.TrimSpace(os.Getenv("BOT_OAUTH")), "oauth:"),
		telegramBot:   strings.TrimPrefix(strings.TrimSpace(os.Getenv("DEVELOPER_TELEGRAM_BOT_TOKEN")), "bot"),
		telegramChat:  strings.TrimSpace(os.Getenv("DEVELOPER_TELEGRAM_CHAT_ID")),
		telegramProxy: strings.TrimSpace(os.Getenv("TELEGRAM_PROXY_URL")),
		chatToken:     strings.TrimPrefix(strings.TrimSpace(os.Getenv("CHAT_OAUTH")), "oauth:"),
		outputDir:     strings.TrimSpace(os.Getenv("OUTPUT_DIR")),
		pollInterval:  30 * time.Second,
	}
	if config.botLogin == "" || config.token == "" {
		return config, errors.New("BOT_LOGIN and BOT_OAUTH are required in .env")
	}
	if config.telegramBot == "" || config.telegramChat == "" {
		return config, errors.New("DEVELOPER_TELEGRAM_BOT_TOKEN and DEVELOPER_TELEGRAM_CHAT_ID are required for disk alerts")
	}
	if config.chatToken == "" {
		return config, errors.New("CHAT_OAUTH is required in .env for chat recording")
	}
	if !validTelegramToken.MatchString(config.telegramBot) {
		return config, errors.New("DEVELOPER_TELEGRAM_BOT_TOKEN has an invalid format")
	}
	channelList := strings.TrimSpace(os.Getenv("CHANNEL_LOGINS"))
	if channelList == "" {
		channelList = strings.TrimSpace(os.Getenv("CHANNEL_LOGIN"))
	}
	if channelList == "" {
		channelList = "n_y_x_official"
	}
	channels, err := parseChannels(channelList)
	if err != nil {
		return config, err
	}
	config.channels = channels
	if config.outputDir == "" {
		config.outputDir = "recordings"
	}
	if value := os.Getenv("POLL_SECONDS"); value != "" {
		seconds, err := strconv.Atoi(value)
		if err != nil || seconds < 10 {
			return config, errors.New("POLL_SECONDS must be an integer of at least 10")
		}
		config.pollInterval = time.Duration(seconds) * time.Second
	}
	if value := strings.TrimSpace(os.Getenv("LIVE_LISTEN_PORT")); value != "" {
		port, err := strconv.Atoi(value)
		if err != nil || port < 1 || port > 65535 {
			return config, errors.New("LIVE_LISTEN_PORT must be a port number from 1 to 65535")
		}
		config.livePort = strconv.Itoa(port)
	}
	streamlink, err := exec.LookPath("streamlink")
	if err != nil {
		return config, errors.New("Streamlink is not installed or not on PATH; install it before starting this app")
	}
	config.streamlink = streamlink
	return config, nil
}

func parseChannels(value string) ([]channelConfig, error) {
	var channels []channelConfig
	seen := make(map[string]string)
	for _, part := range strings.Split(value, ",") {
		login, quality, hasQuality := strings.Cut(strings.TrimSpace(part), ":")
		login = strings.ToLower(strings.TrimSpace(login))
		if !validLogin.MatchString(login) {
			return nil, fmt.Errorf("invalid Twitch login %q in CHANNEL_LOGINS", part)
		}
		if !hasQuality {
			quality = "audio_only"
		}
		quality = strings.TrimSpace(quality)
		if !validQuality.MatchString(quality) {
			return nil, fmt.Errorf("invalid Streamlink quality %q for %s", quality, login)
		}
		if previous, exists := seen[login]; exists {
			if previous != quality {
				return nil, fmt.Errorf("conflicting qualities for %s: %s and %s", login, previous, quality)
			}
			continue
		}
		seen[login] = quality
		channels = append(channels, channelConfig{login: login, quality: quality})
	}
	return channels, nil
}

func loadEnv(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("invalid .env line: expected KEY=VALUE")
		}
		key = strings.TrimSpace(key)
		if _, exists := os.LookupEnv(key); !exists {
			if err := os.Setenv(key, strings.Trim(strings.TrimSpace(value), `"'`)); err != nil {
				return fmt.Errorf("invalid .env key %q: %w", key, err)
			}
		}
	}
	return scanner.Err()
}

func validateToken(ctx context.Context, client *http.Client, token string) (string, string, error) {
	var result struct {
		ClientID string `json:"client_id"`
		Login    string `json:"login"`
	}
	if err := getJSON(ctx, client, "https://id.twitch.tv/oauth2/validate", map[string]string{"Authorization": "Bearer " + token}, &result); err != nil {
		return "", "", err
	}
	if result.ClientID == "" || result.Login == "" {
		return "", "", errors.New("token response lacks client ID or login")
	}
	return result.ClientID, result.Login, nil
}

func getStream(ctx context.Context, client *http.Client, token, clientID, channel string) (string, bool, error) {
	var result struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	endpoint := "https://api.twitch.tv/helix/streams?user_login=" + url.QueryEscape(channel)
	if err := getJSON(ctx, client, endpoint, map[string]string{
		"Authorization": "Bearer " + token,
		"Client-Id":     clientID,
	}, &result); err != nil {
		return "", false, err
	}
	if len(result.Data) == 0 {
		return "", false, nil
	}
	return result.Data[0].ID, true, nil
}

func getJSON(ctx context.Context, client *http.Client, endpoint string, headers map[string]string, target any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("Twitch returned HTTP %d", response.StatusCode)
	}
	return json.NewDecoder(response.Body).Decode(target)
}
