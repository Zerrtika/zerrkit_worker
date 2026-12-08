// ZerrKit Go worker: a signed Docker deployment agent for remote nodes.
//
// A node is a remote Docker host, not another panel. The worker deploys a
// single container by default, with Compose projects as an advanced mode. It
// exposes two token-authenticated endpoints for on-demand actions and optionally
// consumes fixed jobs from the panel's Redis/Valkey stream. It runs no Python
// plugin handlers and never turns request data into a command or a shell string.
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

const version = "0.1.1"

type config struct {
	RedisURL   string
	Stream     string
	Group      string
	Consumer   string
	NodeKey    string
	PanelURL   string
	Token      string
	Bind       string
	DataDir    string
	DockerBin  string
	Timeout    time.Duration
	HTTPClient *http.Client
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func loadConfig() config {
	node := env("ZKIT_WORKER_NODE_KEY", "local")
	seconds, err := strconv.Atoi(env("ZKIT_WORKER_TIMEOUT", "180"))
	if err != nil || seconds < 10 || seconds > 3600 {
		seconds = 180
	}
	return config{
		RedisURL:   strings.TrimSpace(os.Getenv("ZKIT_WORKER_REDIS_URL")),
		Stream:     env("ZKIT_WORKER_STREAM", "zerrkit:jobs"),
		Group:      env("ZKIT_WORKER_GROUP", "zerrkit-workers-"+node),
		Consumer:   fmt.Sprintf("zbc-go-%d", os.Getpid()),
		NodeKey:    node,
		PanelURL:   strings.TrimRight(env("ZKIT_WORKER_PANEL_URL", "http://127.0.0.1:8765"), "/"),
		Token:      env("ZKIT_WORKER_TOKEN", ""),
		Bind:       env("ZKIT_WORKER_BIND", "127.0.0.1:8787"),
		DataDir:    env("ZKIT_WORKER_DATA_DIR", "runtime"),
		DockerBin:  env("ZKIT_WORKER_DOCKER", "docker"),
		Timeout:    time.Duration(seconds) * time.Second,
		HTTPClient: &http.Client{Timeout: 15 * time.Second},
	}
}

// result mirrors zerrkit/control_panel/app.py's POST /api/nodes/result body.
type result struct {
	RunID   string `json:"run_id"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
	Output  string `json:"output"`
}

func report(cfg config, res result) error {
	if res.RunID == "" || cfg.PanelURL == "" {
		return nil
	}
	body, err := json.Marshal(res)
	if err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodPost, cfg.PanelURL+"/api/nodes/result", bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-ZKIT-NODE-KEY", cfg.NodeKey)
	if cfg.Token != "" {
		request.Header.Set("X-ZKIT-NODE-TOKEN", cfg.Token)
	}
	response, err := cfg.HTTPClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 {
		data, _ := io.ReadAll(io.LimitReader(response.Body, 512))
		return fmt.Errorf("panel returned %d: %s", response.StatusCode, strings.TrimSpace(string(data)))
	}
	return nil
}

// streamAction runs a fixed job published by the panel. The action name and
// config come from trusted panel code, never from a browser request.
func streamAction(cfg config, name, raw string) (bool, string, string) {
	switch name {
	case "noop":
		return true, "noop ok", ""
	case "http_check":
		var payload map[string]any
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			return false, "Invalid job config", err.Error()
		}
		target, _ := payload["url"].(string)
		if !strings.HasPrefix(target, "https://") && !strings.HasPrefix(target, "http://") {
			return false, "Job config needs an http(s) url", target
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return false, "HTTP check failed", err.Error()
		}
		response, err := cfg.HTTPClient.Do(request)
		if err != nil {
			return false, "HTTP check failed", err.Error()
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		ok := response.StatusCode >= 200 && response.StatusCode < 400
		return ok, fmt.Sprintf("HTTP %d", response.StatusCode), string(body)
	default:
		var request deployRequest
		if err := json.Unmarshal([]byte(raw), &request); err != nil {
			return false, "Invalid job config", err.Error()
		}
		if _, ok := composeArgs[name]; ok {
			request.Mode = "compose"
		} else {
			request.Mode = "container"
		}
		request.Action = name
		return dockerCompose(cfg, request)
	}
}

func consumeStream(cfg config, ctx context.Context) {
	options, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		log.Printf("Redis URL invalid; stream consumer disabled: %v", err)
		return
	}
	client := redis.NewClient(options)
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		log.Printf("Redis/Valkey unavailable; running HTTP endpoints only: %v", err)
		return
	}
	if err := client.XGroupCreateMkStream(ctx, cfg.Stream, cfg.Group, "0").Err(); err != nil {
		if !strings.Contains(err.Error(), "BUSYGROUP") {
			log.Printf("cannot create consumer group; stream consumer disabled: %v", err)
			return
		}
	}
	log.Printf("stream consumer ready: stream=%s group=%s", cfg.Stream, cfg.Group)
	for ctx.Err() == nil {
		entries, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: cfg.Group, Consumer: cfg.Consumer,
			Streams: []string{cfg.Stream, ">"}, Count: 10, Block: time.Second,
		}).Result()
		if err != nil && err != redis.Nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("stream read failed: %v", err)
			time.Sleep(time.Second)
			continue
		}
		for _, stream := range entries {
			for _, message := range stream.Messages {
				target, _ := message.Values["node_id"].(string)
				if target != "" && target != cfg.NodeKey {
					_ = client.XAck(ctx, cfg.Stream, cfg.Group, message.ID).Err()
					continue
				}
				jobID, _ := message.Values["job_id"].(string)
				runID, _ := message.Values["run_id"].(string)
				name, _ := message.Values["action"].(string)
				raw, _ := message.Values["config"].(string)
				ok, text, output := streamAction(cfg, name, raw)
				res := result{RunID: runID, OK: ok, Message: text, Output: output}
				if err := report(cfg, res); err != nil {
					log.Printf("job %s result not reported: %v", jobID, err)
					continue // leave the entry pending for a later retry
				}
				_ = client.XAck(ctx, cfg.Stream, cfg.Group, message.ID).Err()
				log.Printf("job %s (%s) finished: %v", jobID, name, ok)
			}
		}
	}
}

func authorized(cfg config, request *http.Request) bool {
	key := request.Header.Get("X-ZKIT-NODE-KEY")
	if key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(cfg.NodeKey)) != 1 {
		return false
	}
	if cfg.Token == "" {
		return true
	}
	token := request.Header.Get("X-ZKIT-NODE-TOKEN")
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(cfg.Token)) == 1
}

func writeJSON(writer http.ResponseWriter, status int, payload any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(payload)
}

func handler(cfg config) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(writer http.ResponseWriter, request *http.Request) {
		writeJSON(writer, http.StatusOK, map[string]any{
			"ok": true, "node": cfg.NodeKey, "version": version,
			"docker": dockerVersion(cfg),
		})
	})
	mux.HandleFunc("/api/node/ping", func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || !authorized(cfg, request) {
			writeJSON(writer, http.StatusUnauthorized, map[string]any{"ok": false, "message": "Unauthorized."})
			return
		}
		writeJSON(writer, http.StatusOK, map[string]any{
			"ok": true, "node": cfg.NodeKey, "version": version,
			"docker": map[string]any{"available": dockerVersion(cfg) != ""},
		})
	})
	mux.HandleFunc("/api/node/docker", func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || !authorized(cfg, request) {
			writeJSON(writer, http.StatusUnauthorized, map[string]any{"ok": false, "message": "Unauthorized."})
			return
		}
		body, err := io.ReadAll(io.LimitReader(request.Body, maxPayloadSize+1))
		if err != nil || len(body) > maxPayloadSize {
			writeJSON(writer, http.StatusBadRequest, map[string]any{"ok": false, "message": "Invalid or oversized request."})
			return
		}
		var deploy deployRequest
		if err := json.Unmarshal(body, &deploy); err != nil {
			writeJSON(writer, http.StatusBadRequest, map[string]any{"ok": false, "message": "Invalid JSON."})
			return
		}
		ok, message, output := dockerCompose(cfg, deploy)
		writeJSON(writer, http.StatusOK, map[string]any{
			"ok": ok, "message": message, "output": output, "node": cfg.NodeKey,
		})
	})
	return mux
}

func main() {
	showVersion := flag.Bool("version", false, "print the worker version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	cfg := loadConfig()
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		log.Fatalf("cannot create data directory: %v", err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if cfg.RedisURL != "" {
		go consumeStream(cfg, ctx)
	} else {
		log.Print("ZKIT_WORKER_REDIS_URL is empty; scheduled stream jobs are disabled")
	}
	server := &http.Server{Addr: cfg.Bind, Handler: handler(cfg), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("ZerrKit Docker worker v%s: node=%s bind=%s data=%s docker=%s", version, cfg.NodeKey, cfg.Bind, cfg.DataDir, cfg.DockerBin)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server failed: %v", err)
		}
	}()
	<-ctx.Done()
	shutdown, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	_ = server.Shutdown(shutdown)
	log.Print("ZerrKit Docker worker stopped")
}
