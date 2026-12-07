// ZerrKit Go worker: a stateless Redis Streams consumer for ZerrKit jobs.
//
// It deliberately does NOT execute Python plugin handlers (Go cannot load the
// panel's trusted pages.py modules). It runs a small allowlist of stateless
// actions and reports results back to a ZerrKit panel through a fixed,
// token-authenticated endpoint. Use control_panel/worker.py for plugin jobs.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

type config struct {
	RedisURL   string
	Stream     string
	Group      string
	Consumer   string
	NodeKey    string
	PanelURL   string
	Token      string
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
	return config{
		RedisURL:   env("ZKIT_WORKER_REDIS_URL", "redis://127.0.0.1:6379/0"),
		Stream:     env("ZKIT_WORKER_STREAM", "zerrkit:jobs"),
		Group:      env("ZKIT_WORKER_GROUP", "zerrkit-workers-"+node),
		Consumer:   fmt.Sprintf("zbc-go-%d", os.Getpid()),
		NodeKey:    node,
		PanelURL:   strings.TrimRight(env("ZKIT_WORKER_PANEL_URL", "http://127.0.0.1:8765"), "/"),
		Token:      env("ZKIT_WORKER_TOKEN", ""),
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

// action is a fixed job action selected by the panel, never by a browser.
func action(name string, raw string) (bool, string, string) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return false, "Invalid job config", err.Error()
	}
	switch name {
	case "http_check", "noop":
		if name == "noop" {
			return true, "noop ok", ""
		}
		target, _ := payload["url"].(string)
		if !strings.HasPrefix(target, "https://") && !strings.HasPrefix(target, "http://") {
			return false, "Job config needs an http(s) url", target
		}
		response, err := http.Get(target) // #nosec G107 - trusted job config, fixed scheme
		if err != nil {
			return false, "HTTP check failed", err.Error()
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		ok := response.StatusCode >= 200 && response.StatusCode < 400
		return ok, fmt.Sprintf("HTTP %d", response.StatusCode), string(body)
	default:
		return false, "Unsupported Go job action", name
	}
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

func main() {
	cfg := loadConfig()
	options, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		log.Fatalf("invalid ZKIT_WORKER_REDIS_URL: %v", err)
	}
	client := redis.NewClient(options)
	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		log.Fatalf("Redis/Valkey unavailable: %v", err)
	}
	if err := client.XGroupCreateMkStream(ctx, cfg.Stream, cfg.Group, "0").Err(); err != nil {
		if !strings.Contains(err.Error(), "BUSYGROUP") {
			log.Fatalf("cannot create consumer group: %v", err)
		}
	}
	log.Printf("ZerrKit Go worker: node=%s stream=%s group=%s panel=%s", cfg.NodeKey, cfg.Stream, cfg.Group, cfg.PanelURL)
	for {
		entries, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group: cfg.Group, Consumer: cfg.Consumer,
			Streams: []string{cfg.Stream, ">"}, Count: 10, Block: time.Second,
		}).Result()
		if err != nil && err != redis.Nil {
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
				ok, text, output := action(name, raw)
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
