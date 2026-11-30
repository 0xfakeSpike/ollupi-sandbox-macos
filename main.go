package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/0xfakeSpike/ollupi-sandbox-macos/sandbox"
)

type config struct {
	Workspace        string
	DenyRead         []string
	Jobs             map[string][]string
	Host             string
	Port             *int
	TLS              *struct{ Cert, Key string }
	ManageWorkspaces bool
	AllowTerminal    bool
	AllowHostAccess  bool
}

var jobName = regexp.MustCompile("^[a-z0-9-]+$")
var tokenFormat = regexp.MustCompile("^[a-f0-9]{64}$")

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	if runtime.GOOS != "darwin" || os.Getuid() == 0 {
		return errors.New("run on macOS as a non-root account")
	}
	name := "runner.json"
	if len(os.Args) > 1 {
		name = os.Args[1]
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	var c config
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	token := os.Getenv("OLLUPI_SANDBOX_TOKEN")
	if !tokenFormat.MatchString(token) {
		return errors.New("OLLUPI_SANDBOX_TOKEN must be 32 random bytes in hex")
	}
	handler, err := newRunner(c, token)
	if err != nil {
		return err
	}
	if c.ManageWorkspaces {
		bridge, err := newWorkspaceBridge(c, token)
		if err != nil {
			return err
		}
		defer bridge.close()
		routes := http.NewServeMux()
		routes.Handle(workspaceRoute, bridge)
		routes.Handle("/", handler)
		handler = routes
	}
	host := c.Host
	if host == "" {
		host = "127.0.0.1"
	}
	if host != "127.0.0.1" && host != "::1" && c.TLS == nil {
		return errors.New("TLS is required outside loopback")
	}
	port := 59191
	if c.Port != nil {
		port = *c.Port
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	defer listener.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 20 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	fmt.Printf("Sandbox runner listening on %s\n", listener.Addr())
	served := make(chan error, 1)
	go func() {
		if c.TLS != nil {
			served <- server.ServeTLS(listener, c.TLS.Cert, c.TLS.Key)
		} else {
			served <- server.Serve(listener)
		}
	}()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

func newRunner(c config, token string) (http.Handler, error) {
	if !filepath.IsAbs(c.Workspace) {
		return nil, errors.New("workspace must be absolute")
	}
	root, err := filepath.EvalSymlinks(c.Workspace)
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if sandbox.Within(root, home) {
		return nil, errors.New("choose a dedicated workspace directory")
	}
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil, errors.New("workspace must be an existing directory")
	}
	for name, argv := range c.Jobs {
		if !jobName.MatchString(name) || len(argv) == 0 || !filepath.IsAbs(argv[0]) {
			return nil, fmt.Errorf("invalid job %q", name)
		}
	}
	build := func(mode sandbox.Mode) (*sandbox.Sandbox, error) {
		return sandbox.New(sandbox.Config{
			Mode: string(mode), Roots: []string{root}, DenyRead: c.DenyRead, MaxOutputBytes: 1 << 20,
		})
	}
	jobs, err := build(sandbox.ModeWorkspaceWrite)
	if err != nil {
		return nil, err
	}
	reader, err := build(sandbox.ModeReadOnly)
	if err != nil {
		jobs.Close()
		return nil, err
	}
	expected := sha256.Sum256([]byte("Bearer " + token))
	busy := make(chan struct{}, 1)
	write := func(w http.ResponseWriter, status int, value any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(value)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(actual[:], expected[:]) != 1 {
			write(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		if r.Method == "GET" && r.URL.Path == "/health" {
			write(w, 200, map[string]string{"status": "ok"})
			return
		}
		var argv []string
		box := jobs
		reading := r.Method == "GET" && r.URL.Path == "/v1/file"
		switch {
		case reading:
			name := r.URL.Query().Get("path")
			if name == "" || filepath.IsAbs(name) {
				write(w, 400, map[string]string{"error": "relative path required"})
				return
			}
			file, err := filepath.EvalSymlinks(filepath.Join(root, name))
			if err != nil || !sandbox.Within(root, file) || reader.CheckRead(file) != nil {
				write(w, 404, map[string]string{"error": "file not available"})
				return
			}
			info, err := os.Stat(file)
			if err != nil || !info.Mode().IsRegular() {
				write(w, 404, map[string]string{"error": "file not available"})
				return
			}
			argv, box = []string{"/bin/cat", file}, reader
		case r.Method == "POST":
			job, ok := strings.CutPrefix(r.URL.Path, "/v1/jobs/")
			if ok {
				argv = c.Jobs[job]
			}
		}
		if len(argv) == 0 {
			write(w, 404, map[string]string{"error": "unknown operation"})
			return
		}
		select {
		case busy <- struct{}{}:
			defer func() { <-busy }()
		default:
			write(w, 409, map[string]string{"error": "runner is busy"})
			return
		}
		result, err := box.Run(r.Context(), sandbox.Command{
			Program: argv[0], Args: argv[1:], Cwd: root, Timeout: 30 * time.Second,
		})
		if err != nil || (reading && (result.ExitCode != 0 || result.Truncated)) {
			write(w, 422, map[string]string{"error": "sandbox operation failed"})
			return
		}
		write(w, 200, map[string]any{
			"stdout": result.Stdout, "stderr": result.Stderr, "exitCode": result.ExitCode,
			"signal": result.Signal, "truncated": result.Truncated,
		})
	}), nil
}
