package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/0xfakeSpike/ollupi-sandbox-macos/sandbox"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const workspaceRoute = "/v1/workspaces/"

// This bridge serves managed workspaces over both loopback and remote connections.
type workspaceBridge struct {
	workspaceRoot   string
	allowTerminal   bool
	allowHostAccess bool
	denied          []string
	token           [32]byte
	mu              sync.Mutex
	boxes           map[workspaceEnvironment]sandbox.Box
}

type workspaceEnvironment struct {
	User, ID string
}

type workspaceRequest struct {
	workspaceEnvironment
	Path, Other, Repository string
	Roots                   []string
	Data                    []byte
	Mode                    fs.FileMode
	Command                 sandbox.Command
	Terminal                sandbox.TerminalSpec
}

type workspaceFile struct {
	Base        string
	Bytes       int64
	Permissions fs.FileMode
	Modified    time.Time
}

func workspaceInfo(i fs.FileInfo) workspaceFile {
	return workspaceFile{i.Name(), i.Size(), i.Mode(), i.ModTime()}
}

type workspaceFailure struct {
	Message string
	Code    string
}

func workspaceError(err error) workspaceFailure {
	f := workspaceFailure{Message: err.Error()}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		f.Code = "not-exist"
	case errors.Is(err, fs.ErrPermission):
		f.Code = "permission"
	case errors.Is(err, fs.ErrExist):
		f.Code = "exists"
	}
	return f
}

func newWorkspaceBridge(c config, token string) (*workspaceBridge, error) {
	root, err := sandbox.CanonicalDirectory(c.Workspace)
	if err != nil {
		return nil, err
	}
	return &workspaceBridge{workspaceRoot: root, allowTerminal: c.AllowTerminal, allowHostAccess: c.AllowHostAccess, denied: c.DenyRead,
		token: sha256.Sum256([]byte("Bearer " + token)), boxes: make(map[workspaceEnvironment]sandbox.Box)}, nil
}

func (b *workspaceBridge) environmentFolder(v workspaceEnvironment) (string, error) {
	root := b.workspaceRoot
	for _, part := range []string{v.User, v.ID} {
		if part == "" || part == "." || part == ".." || filepath.Base(part) != part {
			return "", fs.ErrPermission
		}
		root = filepath.Join(root, part)
		if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		info, err := os.Lstat(root)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", fs.ErrPermission
		}
	}
	return root, nil
}

func confinedPath(ctx context.Context, box sandbox.Box, name string) error {
	if !filepath.IsAbs(name) {
		return fs.ErrPermission
	}
	value, err := box.Canonical(ctx, name)
	if err != nil {
		return err
	}
	if !sandbox.Within(box.Roots()[0], value) {
		return fs.ErrPermission
	}
	return nil
}

func confinedCommand(ctx context.Context, box sandbox.Box, c sandbox.Command) error {
	if c.FullAccess {
		return fs.ErrPermission
	}
	if err := confinedPath(ctx, box, c.Cwd); err != nil {
		return err
	}
	for _, dir := range c.Roots {
		if err := confinedPath(ctx, box, dir); err != nil {
			return err
		}
	}
	return nil
}

func confinedRequest(ctx context.Context, box sandbox.Box, action string, req workspaceRequest) error {
	switch action {
	case "run":
		return confinedCommand(ctx, box, req.Command)
	case "move", "same":
		if err := confinedPath(ctx, box, req.Other); err != nil {
			return err
		}
	case "executable":
		if err := confinedPath(ctx, box, req.Other); err != nil {
			return err
		}
		if !strings.ContainsRune(req.Path, '/') {
			return nil
		}
		if !filepath.IsAbs(req.Path) {
			req.Path = filepath.Join(req.Other, req.Path)
		}
		return confinedPath(ctx, box, req.Path)
	case "checkWrite":
		for _, dir := range req.Roots {
			if err := confinedPath(ctx, box, dir); err != nil {
				return err
			}
		}
	case "folder", "trash":
		return errors.ErrUnsupported
	case "open", "cloneRepository":
		return nil
	}
	return confinedPath(ctx, box, req.Path)
}

func (b *workspaceBridge) open(ctx context.Context, v workspaceEnvironment) (sandbox.Box, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if kept := b.boxes[v]; kept != nil {
		return kept, nil
	}
	root, err := b.environmentFolder(v)
	if err != nil {
		return nil, err
	}
	local := sandbox.Local{Folder: func(context.Context, sandbox.Env) (string, error) { return root, nil }, Config: sandbox.Config{
		DenyRead: b.denied, EnvMarker: "OLLUPI_SANDBOX", HideEnv: []string{"OLLUPI_", "SANDBOX_API_"},
	}}
	box, err := local.Open(ctx, sandbox.Env{User: v.User, ID: v.ID})
	if err != nil {
		return nil, err
	}
	b.boxes[v] = box
	return box, nil
}

func (b *workspaceBridge) closeBox(v workspaceEnvironment) error {
	b.mu.Lock()
	box := b.boxes[v]
	delete(b.boxes, v)
	b.mu.Unlock()
	if box == nil {
		return nil
	}
	return box.Close()
}

func (b *workspaceBridge) close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, box := range b.boxes {
		_ = box.Close()
	}
	clear(b.boxes)
}

func (b *workspaceBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	actual := sha256.Sum256([]byte(r.Header.Get("Authorization")))
	if subtle.ConstantTimeCompare(actual[:], b.token[:]) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	action, ok := strings.CutPrefix(r.URL.Path, workspaceRoute)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodGet && (action == "start" || (action == "terminal" && b.allowTerminal)) {
		b.stream(w, r, action)
		return
	}
	if r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}

	var req workspaceRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	if action == "openFile" {
		file, err := b.file(r.Context(), req)
		if err != nil {
			writeWorkspaceReply(w, nil, err)
			return
		}
		defer file.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.Copy(w, file)
		return
	}
	value, err := b.call(r.Context(), action, req)
	writeWorkspaceReply(w, value, err)
}

func writeWorkspaceReply(w http.ResponseWriter, value any, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		w.WriteHeader(http.StatusUnprocessableEntity)
		value = workspaceError(err)
	}
	_ = json.NewEncoder(w).Encode(value)
}

func (b *workspaceBridge) file(ctx context.Context, req workspaceRequest) (io.ReadCloser, error) {
	box, err := b.open(ctx, req.workspaceEnvironment)
	if err != nil {
		return nil, err
	}
	if !b.allowHostAccess {
		if err := confinedPath(ctx, box, req.Path); err != nil {
			return nil, err
		}
	}
	return box.Open(ctx, req.Path)
}

func (b *workspaceBridge) call(ctx context.Context, action string, req workspaceRequest) (any, error) {
	if action == "close" {
		return nil, b.closeBox(req.workspaceEnvironment)
	}
	box, err := b.open(ctx, req.workspaceEnvironment)
	if err != nil {
		return nil, err
	}
	if !b.allowHostAccess {
		if err := confinedRequest(ctx, box, action, req); err != nil {
			return nil, err
		}
	}
	switch action {
	case "open":
		return struct {
			Roots       []string
			Summary     string
			Terminal    bool
			CanEscalate bool
		}{box.Roots(), box.Summary(), b.allowTerminal, b.allowHostAccess && box.CanEscalate()}, nil
	case "cloneRepository":
		return nil, b.cloneRepository(ctx, box, req)
	case "run":
		return box.Run(ctx, req.Command)
	case "stat":
		info, err := box.Stat(ctx, req.Path)
		if err != nil {
			return nil, err
		}
		return workspaceInfo(info), nil
	case "readDir":
		entries, err := box.ReadDir(ctx, req.Path)
		if err != nil {
			return nil, err
		}
		files := make([]workspaceFile, 0, len(entries))
		for _, entry := range entries {
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			files = append(files, workspaceInfo(info))
		}
		return files, nil
	case "writeFile":
		return nil, box.WriteFile(ctx, req.Path, req.Data, req.Mode)
	case "move":
		return nil, box.Move(ctx, req.Path, req.Other)
	case "folder":
		return box.Folder(ctx, req.Path)
	case "makeDir":
		return nil, box.MakeDir(ctx, req.Path)
	case "trash":
		return nil, box.Trash(ctx, req.Path)
	case "canonical":
		return box.Canonical(ctx, req.Path)
	case "directory":
		return box.Directory(ctx, req.Path)
	case "executable":
		return box.Executable(ctx, req.Path, req.Other)
	case "same":
		return box.Same(ctx, req.Path, req.Other), nil
	case "check":
		return nil, box.Check(req.Path)
	case "checkRead":
		return nil, box.CheckRead(req.Path)
	case "checkWrite":
		return nil, box.CheckWrite(req.Roots, req.Path)
	default:
		return nil, errors.New("unknown workspace operation")
	}
}

var githubRepository = regexp.MustCompile(`^(https://github\.com/|git@github\.com:)([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9_.-]+)$`)

func (b *workspaceBridge) cloneRepository(ctx context.Context, box sandbox.Box, req workspaceRequest) (err error) {
	match := githubRepository.FindStringSubmatch(req.Repository)
	if match == nil {
		return errors.New("the checkout needs a GitHub HTTPS or SSH repository URL")
	}
	repo := strings.ToLower(match[3])
	repo = strings.TrimSuffix(repo, ".git")
	if repo == "" || repo == "." || repo == ".." {
		return errors.New("invalid GitHub repository name")
	}
	roots := box.Roots()
	if len(roots) == 0 || roots[0] != req.Path {
		return fs.ErrPermission
	}
	owner := strings.ToLower(match[2])
	parent := filepath.Join(roots[0], "repositories", owner)
	dst := req.Other
	if filepath.Dir(dst) != parent || !strings.HasPrefix(filepath.Base(dst), ".ollupi-clone-") {
		return fs.ErrPermission
	}
	if real, err := box.Directory(ctx, parent); err != nil || real != parent {
		return fs.ErrPermission
	}
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return err
		}
		return fs.ErrExist
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dst)
		}
	}()
	// Fixed service operation so Git can use the runner's configured
	// credentials. Project files are checked out with host Git filters and
	// hooks disabled, and ordinary sandbox commands keep their own policy.
	git, err := sandbox.New(sandbox.Config{Mode: "full-access", Roots: []string{parent}, DenyRead: b.denied,
		HideEnv: []string{"OLLUPI_", "SANDBOX_API_", "GIT_"}})
	if err != nil {
		return err
	}
	defer git.Close()
	env := map[string]string{"GIT_TERMINAL_PROMPT": "0", "GIT_SSH_COMMAND": "ssh -o BatchMode=yes"}
	result, err := git.Run(ctx, sandbox.Command{Program: "/usr/bin/git", Cwd: "/", Timeout: 30 * time.Minute, Env: env,
		Args: []string{"-c", "protocol.ext.allow=never", "-c", "protocol.file.allow=never", "clone", "--no-checkout", "--template=", "--", req.Repository, dst}})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		return fmt.Errorf("GitHub clone exited with status %d; check this runner's network and GitHub credentials", result.ExitCode)
	}
	env = map[string]string{"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_ATTR_NOSYSTEM": "1"}
	result, err = git.Run(ctx, sandbox.Command{Program: "/usr/bin/git", Cwd: dst, Timeout: 30 * time.Second, Env: env,
		Args: []string{"-c", "core.hooksPath=/dev/null", "reset", "--hard", "HEAD"}})
	if err != nil {
		return err
	}
	if result.ExitCode != 0 {
		// Cloning an empty GitHub repository leaves an unborn HEAD.
		if _, err := os.Stat(filepath.Join(dst, ".git", "HEAD")); err == nil {
			head, err := git.Run(ctx, sandbox.Command{Program: "/usr/bin/git", Cwd: dst, Timeout: 10 * time.Second, Env: env,
				Args: []string{"show-ref", "--head"}})
			if err == nil && head.ExitCode == 1 && head.Stdout == "" {
				return nil
			}
		}
		return fmt.Errorf("Git checkout exited with status %d", result.ExitCode)
	}
	return nil
}

type workspaceFrame struct {
	Kind       string
	Data       []byte
	Cols, Rows int
	Exit       int
	Failure    *workspaceFailure
}

type workspaceStreamWriter struct {
	ctx   context.Context
	conn  *websocket.Conn
	kind  string
	ready <-chan struct{}
}

func (w workspaceStreamWriter) Write(p []byte) (int, error) {
	select {
	case <-w.ready:
	case <-w.ctx.Done():
		return 0, w.ctx.Err()
	}
	for written := 0; written < len(p); {
		n := min(32<<10, len(p)-written)
		if err := wsjson.Write(w.ctx, w.conn, workspaceFrame{Kind: w.kind, Data: p[written : written+n]}); err != nil {
			return written, err
		}
		written += n
	}
	return len(p), nil
}

func (b *workspaceBridge) stream(w http.ResponseWriter, r *http.Request, action string) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	setup, cancel := context.WithTimeout(ctx, 10*time.Second)
	var req workspaceRequest
	err = wsjson.Read(setup, conn, &req)
	cancel()
	if err != nil {
		return
	}
	ready := make(chan struct{})
	box, err := b.open(ctx, req.workspaceEnvironment)
	if err == nil && !b.allowHostAccess {
		if action == "terminal" {
			err = confinedPath(ctx, box, req.Terminal.Cwd)
		} else {
			err = confinedCommand(ctx, box, req.Command)
		}
	}
	var child io.ReadWriteCloser
	var terminal sandbox.Terminal
	if err == nil {
		if action == "terminal" {
			terminal, err = box.Terminal(ctx, req.Terminal)
			child = terminal
		} else {
			child, err = box.Start(ctx, req.Command, workspaceStreamWriter{ctx, conn, "stderr", ready})
		}
	}
	if err != nil {
		failure := workspaceError(err)
		_ = wsjson.Write(ctx, conn, workspaceFrame{Kind: "ready", Failure: &failure})
		return
	}
	defer func() {
		stop()
		_ = child.Close()
	}()
	if err := wsjson.Write(ctx, conn, workspaceFrame{Kind: "ready"}); err != nil {
		return
	}
	close(ready)
	go readWorkspaceInput(ctx, stop, conn, child, terminal)
	_, _ = io.Copy(workspaceStreamWriter{ctx, conn, "stdout", ready}, child)
	frame := workspaceFrame{Kind: "exit"}
	if terminal != nil && ctx.Err() == nil {
		code, err := terminal.Wait()
		frame.Exit = code
		if err != nil {
			failure := workspaceError(err)
			frame.Failure = &failure
		}
	}
	if wsjson.Write(ctx, conn, frame) == nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}
}

func readWorkspaceInput(ctx context.Context, stop context.CancelFunc, conn *websocket.Conn, child io.ReadWriteCloser, terminal sandbox.Terminal) {
	defer stop()
	defer child.Close()
	for {
		var frame workspaceFrame
		if err := wsjson.Read(ctx, conn, &frame); err != nil {
			return
		}
		switch frame.Kind {
		case "stdin":
			if _, err := child.Write(frame.Data); err != nil {
				return
			}
		case "resize":
			if terminal != nil {
				_ = terminal.Resize(frame.Cols, frame.Rows)
			}
		}
	}
}
