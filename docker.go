package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Action names are fixed: no action, path or shell string comes from a browser.
// The default mode deploys ONE container with `docker run`; Compose projects
// remain available as an explicit advanced mode.
var containerArgs = map[string][]string{
	"deploy":  {"run"},
	"remove":  {"rm", "-f"},
	"start":   {"start"},
	"stop":    {"stop"},
	"restart": {"restart"},
	"status":  {"ps", "--filter"},
	"logs":    {"logs", "--tail"},
}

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
	nameRE    = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	projectRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	imageRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/@:+-]{0,199}$`)
	portRE    = regexp.MustCompile(`^(\d{1,5}):(\d{1,5})(?:/(tcp|udp))?$`)
	envKeyRE  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	volumeRE  = regexp.MustCompile(`^(/[^\s:]+):(/[^\s:]+)(?::(ro|rw))?$`)
	fileRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
)

const (
	maxFileBytes    = 200000
	maxPayloadSize  = 4000000
	maxOutputBytes  = 20000
	maxProjectFiles = 32
)

type deployRequest struct {
	Mode    string            `json:"mode"`
	Action  string            `json:"action"`
	Name    string            `json:"name"`
	Image   string            `json:"image"`
	Ports   []string          `json:"ports"`
	EnvVars map[string]string `json:"env_vars"`
	Volumes []string          `json:"volumes"`
	Network string            `json:"network"`
	Restart string            `json:"restart"`
	// Compose mode only.
	Project string            `json:"project"`
	Compose string            `json:"compose"`
	Env     string            `json:"env"`
	Files   map[string]string `json:"files"`
	Lines   int               `json:"lines"`
}

func (r *deployRequest) normalize() error {
	r.Mode = strings.ToLower(strings.TrimSpace(r.Mode))
	if r.Mode == "" {
		r.Mode = "container"
	}
	if r.Mode != "container" && r.Mode != "compose" {
		return fmt.Errorf("mode must be container or compose")
	}
	r.Action = strings.ToLower(strings.TrimSpace(r.Action))
	if r.Lines < 1 || r.Lines > 500 {
		r.Lines = 100
	}
	if r.Mode == "compose" {
		r.Project = strings.ToLower(strings.TrimSpace(r.Project))
		if _, ok := composeArgs[r.Action]; !ok {
			return fmt.Errorf("unsupported Compose action %q", r.Action)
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
		return nil
	}

	if _, ok := containerArgs[r.Action]; !ok {
		return fmt.Errorf("unsupported container action %q", r.Action)
	}
	r.Name = strings.ToLower(strings.TrimSpace(r.Name))
	if !nameRE.MatchString(r.Name) {
		return fmt.Errorf("container name must be 1-64 lowercase letters, digits, dash or underscore")
	}
	if r.Action == "deploy" {
		if !imageRE.MatchString(r.Image) {
			return fmt.Errorf("invalid container image reference")
		}
		for _, mapping := range r.Ports {
			parts := portRE.FindStringSubmatch(mapping)
			if parts == nil {
				return fmt.Errorf("invalid port mapping %q", mapping)
			}
			host, err := strconv.Atoi(parts[1])
			if err != nil || host < 1 || host > 65535 {
				return fmt.Errorf("invalid host port %q", parts[1])
			}
		}
		for key, value := range r.EnvVars {
			if !envKeyRE.MatchString(key) || strings.ContainsAny(value, "\r\n") {
				return fmt.Errorf("invalid environment variable %q", key)
			}
		}
		for _, volume := range r.Volumes {
			if !volumeRE.MatchString(volume) || strings.Contains(volume, "..") {
				return fmt.Errorf("invalid volume mapping %q", volume)
			}
		}
		if r.Restart != "" && r.Restart != "no" && r.Restart != "on-failure" &&
			r.Restart != "always" && r.Restart != "unless-stopped" {
			return fmt.Errorf("invalid restart policy")
		}
		if r.Network != "" && !projectRE.MatchString(r.Network) {
			return fmt.Errorf("invalid network name")
		}
	}
	return nil
}

func runCommand(ctx context.Context, cfg config, arguments []string) (bool, string, string) {
	command := exec.CommandContext(ctx, cfg.DockerBin, arguments...) // #nosec G204 - fixed argv and validated inputs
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
		return false, "docker action timed out", output
	}
	if err != nil {
		return false, fmt.Sprintf("docker %s failed: %v", arguments[0], err), output
	}
	return true, "", output
}

func dockerCompose(cfg config, req deployRequest) (bool, string, string) {
	if err := req.normalize(); err != nil {
		return false, err.Error(), ""
	}
	if req.Mode == "compose" {
		return composeDeployment(cfg, req)
	}
	return containerDeployment(cfg, req)
}

func containerDeployment(cfg config, req deployRequest) (bool, string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
	defer cancel()

	if req.Action == "deploy" {
		// Replace an existing container with the same name so redeploys are idempotent.
		_, _, _ = runCommand(ctx, cfg, []string{"rm", "-f", req.Name})
		arguments := []string{
			"run", "-d", "--name", req.Name,
			"--restart", map[string]string{"": "unless-stopped"}[req.Restart],
		}
		for _, mapping := range req.Ports {
			arguments = append(arguments, "-p", mapping)
		}
		keys := make([]string, 0, len(req.EnvVars))
		for key := range req.EnvVars {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			arguments = append(arguments, "-e", key+"="+req.EnvVars[key])
		}
		for _, volume := range req.Volumes {
			arguments = append(arguments, "-v", volume)
		}
		if req.Network != "" {
			arguments = append(arguments, "--network", req.Network)
		}
		arguments = append(arguments, req.Image)
		ok, message, output := runCommand(ctx, cfg, arguments)
		if !ok {
			return false, message, output
		}
		return true, fmt.Sprintf("Deployed container %s from %s", req.Name, req.Image), output
	}

	var arguments []string
	switch req.Action {
	case "remove":
		arguments = []string{"rm", "-f", req.Name}
	case "start", "stop", "restart":
		arguments = []string{req.Action, req.Name}
	case "status":
		arguments = []string{"ps", "--filter", "name=^/" + req.Name + "$",
			"--format", "table {{.Names}}\t{{.Status}}\t{{.Ports}}"}
	case "logs":
		arguments = []string{"logs", "--tail", strconv.Itoa(req.Lines), req.Name}
	}
	ok, message, output := runCommand(ctx, cfg, arguments)
	if !ok {
		return false, message, output
	}
	label := req.Action
	if req.Action == "status" {
		label = "Loaded status"
	} else if req.Action == "logs" {
		label = "Loaded logs"
	}
	return true, fmt.Sprintf("%s for %s", label, req.Name), output
}

func composeDeployment(cfg config, req deployRequest) (bool, string, string) {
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
	ok, message, output := runCommand(ctx, cfg, arguments)
	if !ok {
		return false, message, output
	}
	label := fmt.Sprintf("docker compose %s completed for %s", req.Action, req.Project)
	if req.Action == "status" || req.Action == "logs" {
		label = "Loaded " + map[string]string{"status": "status", "logs": "logs"}[req.Action] + "."
	}
	return true, label, output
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
