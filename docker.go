package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Docker actions are fixed: no action name, path or shell string is taken from
// a browser request. Request data only selects one of these argv templates.
var composeArgs = map[string][]string{
	"up":      {"up", "-d", "--remove-orphans"},
	"down":    {"down"},
	"restart": {"restart"},
	"stop":    {"stop"},
	"start":   {"start"},
	"status":  {"ps"},
	"logs":    {"logs", "--tail", "100"},
}

var (
	projectRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	fileRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

const (
	maxFileBytes    = 200000
	maxPayloadSize  = 4000000
	maxOutputBytes  = 20000
	maxProjectFiles = 32
)

type deployRequest struct {
	Action  string            `json:"action"`
	Project string            `json:"project"`
	Compose string            `json:"compose"`
	Env     string            `json:"env"`
	Files   map[string]string `json:"files"`
	Lines   int               `json:"lines"`
}

// normalize validates every field before a path is built or a process started.
func (r *deployRequest) normalize() error {
	r.Action = strings.ToLower(strings.TrimSpace(r.Action))
	r.Project = strings.ToLower(strings.TrimSpace(r.Project))
	if _, ok := composeArgs[r.Action]; !ok {
		return fmt.Errorf("unsupported Docker action %q", r.Action)
	}
	if !projectRE.MatchString(r.Project) {
		return fmt.Errorf("project must be 1-64 lowercase letters, digits, dash or underscore")
	}
	if len(r.Compose) > maxFileBytes || len(r.Env) > maxFileBytes {
		return fmt.Errorf("Compose or .env file is too large (200 KB limit)")
	}
	if len(r.Files) > maxProjectFiles {
		return fmt.Errorf("too many project files (limit %d)", maxProjectFiles)
	}
	clean := make(map[string]string, len(r.Files))
	for name, content := range r.Files {
		relative := strings.TrimPrefix(strings.ReplaceAll(name, `\`, "/"), "/")
		if !fileRE.MatchString(relative) || strings.Contains(relative, "..") {
			return fmt.Errorf("invalid project file name %q", name)
		}
		if len(content) > maxFileBytes {
			return fmt.Errorf("project file %q is too large", name)
		}
		clean[relative] = content
	}
	r.Files = clean
	if r.Lines < 1 || r.Lines > 500 {
		r.Lines = 100
	}
	return nil
}

// dockerCompose writes the supplied project files under the worker's data root
// and runs a fixed `docker compose` argv. It never uses a shell.
func dockerCompose(cfg config, req deployRequest) (bool, string, string) {
	if err := req.normalize(); err != nil {
		return false, err.Error(), ""
	}
	directory := filepath.Join(cfg.DataDir, "projects", req.Project)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return false, "Cannot create project directory: " + err.Error(), ""
	}
	if req.Compose != "" {
		if err := os.WriteFile(filepath.Join(directory, "compose.yaml"), []byte(req.Compose), 0o644); err != nil {
			return false, "Cannot write Compose file: " + err.Error(), ""
		}
	}
	if req.Env != "" {
		if err := os.WriteFile(filepath.Join(directory, ".env"), []byte(req.Env), 0o644); err != nil {
			return false, "Cannot write .env file: " + err.Error(), ""
		}
	}
	for name, content := range req.Files {
		target := filepath.Join(directory, filepath.FromSlash(name))
		relative, err := filepath.Rel(directory, target)
		if err != nil || strings.HasPrefix(relative, "..") {
			return false, "Project file escapes the project directory.", ""
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return false, "Cannot create project file directory: " + err.Error(), ""
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			return false, "Cannot write project file: " + err.Error(), ""
		}
	}

	composeFile := filepath.Join(directory, "compose.yaml")
	if _, err := os.Stat(composeFile); err != nil {
		return false, "No Compose file is available on this node for that project. Send compose content with the deployment.", ""
	}

	arguments := []string{"compose", "-f", composeFile, "-p", req.Project}
	if req.Action == "logs" {
		arguments = append(arguments, "logs", "--tail", strconv.Itoa(req.Lines))
	} else {
		arguments = append(arguments, composeArgs[req.Action]...)
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
	defer cancel()
	command := exec.CommandContext(ctx, cfg.DockerBin, arguments...) // #nosec G204 - fixed argv and validated project
	command.Env = os.Environ()
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	output := stdout.String() + stderr.String()
	if len(output) > maxOutputBytes {
		output = output[:maxOutputBytes]
	}
	if ctx.Err() == context.DeadlineExceeded {
		return false, fmt.Sprintf("docker compose %s timed out", req.Action), output
	}
	if err != nil {
		return false, fmt.Sprintf("docker compose %s failed: %v", req.Action, err), output
	}
	message := fmt.Sprintf("docker compose %s completed for %s", req.Action, req.Project)
	if req.Action == "status" {
		message = "Loaded status."
	} else if req.Action == "logs" {
		message = "Loaded logs."
	}
	return true, message, output
}

// dockerVersion reports the reachable daemon version, or an empty string.
func dockerVersion(cfg config) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, cfg.DockerBin, "version", "--format", "{{.Server.Version}}")
	output, err := command.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}
