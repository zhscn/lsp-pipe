package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

func fatal(msg string, args ...any) {
	slog.Error(msg, args...)
	os.Exit(1)
}

/// ==================================================================
///                               Config
/// ==================================================================

type Config struct {
	Container string `yaml:"container"`
	Fallback  string `yaml:"fallback,omitempty"` // "local" (default) or "exit"
}

func (c *Config) ShouldFallbackToLocal() bool {
	return c.Fallback != "exit"
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

/// ==================================================================
///                              URI/Path
/// ==================================================================

func findRealBinary(name string) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}

	selfReal, err := filepath.EvalSymlinks(self)
	if err != nil {
		selfReal = self
	}

	pathEnv := os.Getenv("PATH")
	for _, pathDir := range filepath.SplitList(pathEnv) {
		candidate := filepath.Join(pathDir, name)
		info, err := os.Stat(candidate)
		if err != nil || info.Mode()&0111 == 0 {
			continue
		}

		candidateReal, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			candidateReal = candidate
		}
		if candidateReal != selfReal {
			return candidate, nil
		}
	}

	return "", fmt.Errorf("binary %q not found in PATH (excluding lsp-pipe)", name)
}

func URIToPath(uri string) (string, error) {
	if !strings.HasPrefix(uri, "file://") {
		return uri, nil
	}
	u, err := url.Parse(uri)
	if err != nil {
		return "", err
	}
	return u.Path, nil
}

func PathToURI(p string) string {
	u := url.URL{
		Scheme: "file",
		Path:   p,
	}
	return u.String()
}

func ExtractRootPath(params json.RawMessage) (string, error) {
	var p struct {
		RootURI          string `json:"rootUri"`
		RootPath         string `json:"rootPath"`
		WorkspaceFolders []struct {
			URI  string `json:"uri"`
			Name string `json:"name"`
		} `json:"workspaceFolders"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return "", err
	}
	if len(p.WorkspaceFolders) > 0 && p.WorkspaceFolders[0].URI != "" {
		return URIToPath(p.WorkspaceFolders[0].URI)
	}
	if p.RootURI != "" {
		return URIToPath(p.RootURI)
	}
	if p.RootPath != "" {
		return p.RootPath, nil
	}
	return "", fmt.Errorf("no root path found")
}

func ExtractProcessID(params json.RawMessage) (int, bool) {
	var p struct {
		ProcessID *int `json:"processId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return 0, false
	}
	if p.ProcessID == nil {
		return 0, false
	}
	return *p.ProcessID, true
}

func ReplaceProcessID(body []byte, newPID int) ([]byte, error) {
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}

	if params, ok := data["params"].(map[string]any); ok {
		params["processId"] = newPID
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(data); err != nil {
		return nil, err
	}
	result := buf.Bytes()
	if len(result) > 0 && result[len(result)-1] == '\n' {
		result = result[:len(result)-1]
	}
	return result, nil
}

/// ==================================================================
///                               Docker
/// ==================================================================

type Mount struct {
	Type        string `json:"Type"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
}

func IsContainerRunning(container string) bool {
	cmd := exec.Command("docker", "inspect", "--format", "{{.State.Running}}", container)
	output, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(output)) == "true"
}

func GetMounts(container string) ([]Mount, error) {
	cmd := exec.Command("docker", "inspect", "--format", "{{json .Mounts}}", container)
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("docker inspect failed: %w", err)
	}
	var mounts []Mount
	if err := json.Unmarshal(output, &mounts); err != nil {
		return nil, fmt.Errorf("failed to parse mounts: %w", err)
	}
	return mounts, nil
}

func FindMatchingMount(mounts []Mount, localPath string) (*Mount, error) {
	for _, mount := range mounts {
		if mount.Type != "bind" {
			continue
		}
		if strings.HasPrefix(localPath, mount.Source) {
			return &mount, nil
		}
	}
	return nil, fmt.Errorf("no matching mount found")
}

type DockerExec struct {
	cmd    *exec.Cmd
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Stderr io.ReadCloser
}

func StartDockerExec(container, command string, args []string) (*DockerExec, error) {
	dockerArgs := append([]string{"exec", "-i", container, "lsp-pipe", command}, args...)
	cmd := exec.Command("docker", dockerArgs...)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		stdin.Close()
		stdout.Close()
		return nil, fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		stderr.Close()
		return nil, fmt.Errorf("failed to start docker exec: %w", err)
	}
	return &DockerExec{cmd: cmd, Stdin: stdin, Stdout: stdout, Stderr: stderr}, nil
}

func gracefulShutdown(cmd *exec.Cmd) {
	cmd.Process.Signal(syscall.SIGTERM)

	done := make(chan struct{})
	go func() {
		cmd.Wait()
		<-done
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		<-done
	}
}

func (d *DockerExec) Close() {
	d.Stdin.Close()
	d.Stdout.Close()
	d.Stderr.Close()
	if d.cmd.Process != nil {
		gracefulShutdown(d.cmd)
	}
}

/// ==================================================================
///                        LSP Message Handling
/// ==================================================================

type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

func ReadMessage(r *bufio.Reader) ([]byte, map[string]string, error) {
	var contentLength int
	headers := make(map[string]string)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, nil, err
		}

		line = strings.TrimSpace(line)
		if line == "" {
			break
		}

		if key, value, ok := strings.Cut(line, ":"); ok {
			key = strings.TrimSpace(key)
			value = strings.TrimSpace(value)
			if strings.EqualFold(key, "Content-Length") {
				contentLength, err = strconv.Atoi(value)
				if err != nil {
					return nil, nil, fmt.Errorf("invalid Content-Length: %w", err)
				}
			} else {
				headers[key] = value
			}
		}
	}

	if contentLength == 0 {
		return nil, nil, fmt.Errorf("missing Content-Length header")
	}

	body := make([]byte, contentLength)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, nil, err
	}

	return body, headers, nil
}

func WriteMessage(w io.Writer, body []byte, headers map[string]string) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "Content-Length: %d\r\n", len(body))
	for key, value := range headers {
		fmt.Fprintf(&buf, "%s: %s\r\n", key, value)
	}
	buf.WriteString("\r\n")
	if _, err := buf.WriteTo(w); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}

func ParseMessage(body []byte) (*Message, error) {
	var msg Message
	if err := json.Unmarshal(body, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

func TransformMessage(body []byte, transform func(string) string) ([]byte, error) {
	var data any
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}
	transformed := transformValue(data, transform)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(transformed); err != nil {
		return nil, err
	}
	result := buf.Bytes()
	if len(result) > 0 && result[len(result)-1] == '\n' {
		result = result[:len(result)-1]
	}
	return result, nil
}

func transformValue(v any, transform func(string) string) any {
	switch val := v.(type) {
	case string:
		if strings.HasPrefix(val, "file://") {
			return transform(val)
		}
		return val
	case map[string]any:
		result := make(map[string]any, len(val))
		for k, v := range val {
			result[k] = transformValue(v, transform)
		}
		return result
	case []any:
		result := make([]any, len(val))
		for i, v := range val {
			result[i] = transformValue(v, transform)
		}
		return result
	default:
		return val
	}
}

/// ==================================================================
///                            Path Mapping
/// ==================================================================

type PathMapper struct {
	mounts []Mount
}

func NewPathMapper(mounts []Mount) *PathMapper {
	return &PathMapper{mounts: mounts}
}

func (pm *PathMapper) LocalToContainer(uri string) string {
	if !strings.HasPrefix(uri, "file://") {
		return uri
	}
	path, err := URIToPath(uri)
	if err != nil {
		slog.Error("failed to parse URI", "uri", uri, "err", err)
		return uri
	}

	mount, err := FindMatchingMount(pm.mounts, path)
	if err != nil {
		slog.Error("failed to find matching mount", "path", path, "err", err)
		return uri
	}

	containerPath := mount.Destination + strings.TrimPrefix(path, mount.Source)
	return PathToURI(containerPath)
}

func (pm *PathMapper) ContainerToLocal(uri string) string {
	if !strings.HasPrefix(uri, "file://") {
		return uri
	}
	path, err := URIToPath(uri)
	if err != nil {
		slog.Error("failed to parse URI", "uri", uri, "err", err)
		return uri
	}

	// Find mount that matches container path
	var bestMatch *Mount
	var bestLen int
	for i := range pm.mounts {
		m := &pm.mounts[i]
		if m.Type != "bind" {
			continue
		}
		if strings.HasPrefix(path, m.Destination) && len(m.Destination) > bestLen {
			bestMatch = m
			bestLen = len(m.Destination)
		}
	}

	if bestMatch == nil {
		return uri
	}

	localPath := bestMatch.Source + strings.TrimPrefix(path, bestMatch.Destination)
	result := PathToURI(localPath)
	slog.Info("container->local", "from", uri, "to", result)
	return result
}

/// ==================================================================
///                               Proxy
/// ==================================================================

func forwardMessages(in *bufio.Reader, out *bufio.Writer, transform func(string) string) error {
	for {
		body, headers, err := ReadMessage(in)
		if err != nil {
			return err
		}
		transformed, err := TransformMessage(body, transform)
		if err != nil {
			slog.Warn("failed to transform message", "err", err)
			transformed = body
		}
		if err := WriteMessage(out, transformed, headers); err != nil {
			return err
		}
	}
}

func runProxy(
	clientIn *bufio.Reader, clientOut *bufio.Writer, serverIn *bufio.Writer,
	serverOut *bufio.Reader, mapper *PathMapper) error {
	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	wg.Go(func() {
		err := forwardMessages(clientIn, serverIn, mapper.LocalToContainer)
		if err != nil {
			errCh <- err
		}
	})

	wg.Go(func() {
		defer wg.Done()
		err := forwardMessages(serverOut, clientOut, mapper.ContainerToLocal)
		if err != nil {
			errCh <- err
		}
	})

	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil && err != io.EOF {
			return err
		}
	}

	return nil
}

/// ==================================================================
///                              Entrance
/// ==================================================================

func isProcessAlive(pid int) bool {
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return process.Signal(syscall.Signal(0)) == nil
}

func watchParentProcess(ctx context.Context, cancel context.CancelFunc, pid int) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !isProcessAlive(pid) {
				slog.Info("parent process exited, shutting down", "pid", pid)
				cancel()
				return
			}
		}
	}
}

func pipeIO(stdin io.WriteCloser, stdout io.Reader, stdinSrc io.Reader, stdoutDst io.Writer) <-chan struct{} {
	done := make(chan struct{}, 2)
	go func() {
		io.Copy(stdin, stdinSrc)
		stdin.Close()
		done <- struct{}{}
	}()
	go func() {
		io.Copy(stdoutDst, stdout)
		done <- struct{}{}
	}()
	return done
}

func runOnRemote(ctx context.Context, lspCommand string, lspArgs []string) {
	clientIn := bufio.NewReader(os.Stdin)

	// read init request
	initMsgBody, initMsgHeaders, err := ReadMessage(clientIn)
	if err != nil {
		fatal("failed to read first message", "err", err)
	}

	// replace processId with current process's PID
	initBody, err := ReplaceProcessID(initMsgBody, os.Getpid())
	if err != nil {
		slog.Warn("failed to replace processId", "err", err)
		initBody = initMsgBody
	}

	cmd := exec.Command(lspCommand, lspArgs...)
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		fatal("failed to create stdin pipe", "err", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		fatal("failed to create stdout pipe", "err", err)
	}

	if err := cmd.Start(); err != nil {
		fatal("failed to start LSP server", "err", err)
	}

	// forward the transformed init request
	if err := WriteMessage(stdin, initBody, initMsgHeaders); err != nil {
		fatal("failed to forward first message", "err", err)
	}

	done := pipeIO(stdin, stdout, clientIn, os.Stdout)

	select {
	case <-done:
	case <-ctx.Done():
	}

	if cmd.Process != nil {
		gracefulShutdown(cmd)
	}
}

func runLocalLSP(
	ctx context.Context, lspServer string, args []string, firstMsgBody []byte,
	firstMsgHeaders map[string]string, clientIn *bufio.Reader) {
	// Find the real binary to avoid infinite loop when symlinked
	realBinary, err := findRealBinary(lspServer)
	if err != nil {
		fatal("failed to find LSP server", "err", err)
	}

	cmd := exec.Command(realBinary, args...)
	cmd.Stderr = os.Stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		fatal("failed to create stdin pipe", "err", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		fatal("failed to create stdout pipe", "err", err)
	}
	if err := cmd.Start(); err != nil {
		fatal("failed to start LSP server", "err", err)
	}

	if err := WriteMessage(stdin, firstMsgBody, firstMsgHeaders); err != nil {
		fatal("failed to forward first message", "err", err)
	}

	done := pipeIO(stdin, stdout, clientIn, os.Stdout)

	select {
	case <-done:
	case <-ctx.Done():
	}

	if cmd.Process != nil {
		gracefulShutdown(cmd)
	}
}

func runOnLocal(ctx context.Context, cancel context.CancelFunc, lspServer string, args []string) {
	clientIn := bufio.NewReader(os.Stdin)

	// handle init request

	initMsgBody, initMsgHeaders, err := ReadMessage(clientIn)
	if err != nil {
		fatal("failed to read first message", "err", err)
	}

	msg, err := ParseMessage(initMsgBody)
	if err != nil {
		fatal("failed to parse first message", "err", err)
	} else if msg.Method != "initialize" {
		fatal("expected initialize request", "got", msg.Method)
	}

	if pid, ok := ExtractProcessID(msg.Params); ok && pid > 0 {
		go watchParentProcess(ctx, cancel, pid)
	}

	rootPath, err := ExtractRootPath(msg.Params)
	if err != nil {
		fatal("failed to extract root path", "err", err)
	}

	// if lsp-pipe config is not avaliable or container is not alive,
	// run lsp server on local environment directly

	cfg, err := LoadConfig(filepath.Join(rootPath, ".lsp-pipe.yaml"))
	if err != nil {
		slog.Info("no config found, running LSP locally", "err", err)
		runLocalLSP(ctx, lspServer, args, initMsgBody, initMsgHeaders, clientIn)
		return
	}

	if cfg.Container == "" {
		runLocalLSP(ctx, lspServer, args, initMsgBody, initMsgHeaders, clientIn)
		return
	}

	if !IsContainerRunning(cfg.Container) {
		if cfg.ShouldFallbackToLocal() {
			slog.Info("container not running, falling back to local LSP", "container", cfg.Container)
			runLocalLSP(ctx, lspServer, args, initMsgBody, initMsgHeaders, clientIn)
			return
		}
		fatal("container is not running (fallback disabled)", "container", cfg.Container)
	}

	// detect container environment
	// TODO: support podman

	mounts, err := GetMounts(cfg.Container)
	if err != nil {
		fatal("failed to get Docker mounts", "err", err)
	}

	// start remote lsp-pipe
	dockerExec, err := StartDockerExec(cfg.Container, lspServer, args)
	if err != nil {
		fatal("failed to start docker exec", "err", err)
	}
	defer dockerExec.Close()

	go func() {
		<-ctx.Done()
		dockerExec.Close()
	}()

	go io.Copy(os.Stderr, dockerExec.Stderr)

	mapper := NewPathMapper(mounts)

	// forward transformed init request
	initMsg, err := TransformMessage(initMsgBody, mapper.LocalToContainer)
	if err != nil {
		fatal("failed to transform first message", "err", err)
	}
	if err := WriteMessage(dockerExec.Stdin, initMsg, initMsgHeaders); err != nil {
		fatal("failed to forward first message", "err", err)
	}

	clientOut := bufio.NewWriter(os.Stdout)
	serverIn := bufio.NewWriter(dockerExec.Stdin)
	serverOut := bufio.NewReader(dockerExec.Stdout)
	if err := runProxy(clientIn, clientOut, serverIn, serverOut, mapper); err != nil {
		if ctx.Err() == nil {
			fatal("proxy error", "err", err)
		}
	}
}

/// ==================================================================
///                                Main
/// ==================================================================

func main() {
	execPath, err := os.Executable()
	if err != nil {
		fatal("failed to get executable path", "err", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	name := path.Base(execPath)
	if strings.Contains(name, "lsp-pipe") {
		if len(os.Args) < 2 {
			fatal("usage: lsp-pipe <lsp-server> <lsp-server-args>...")
		}
		runOnRemote(ctx, os.Args[1], os.Args[2:])
	} else {
		runOnLocal(ctx, cancel, name, os.Args[1:])
	}
}
