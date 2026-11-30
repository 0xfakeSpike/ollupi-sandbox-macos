package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/0xfakeSpike/ollupi-sandbox-macos/sandbox"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestWorkspaceBridgeAuthenticatesAndProtectsTheStore(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("managed workspaces use macOS Seatbelt")
	}
	home := t.TempDir()
	private := filepath.Join(home, "data", "private.txt")
	if err := os.Mkdir(filepath.Dir(private), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(private, []byte("private test data"), 0600); err != nil {
		t.Fatal(err)
	}
	imported := filepath.Join(t.TempDir(), "imported.txt")
	if err := os.WriteFile(imported, []byte("existing checkout"), 0600); err != nil {
		t.Fatal(err)
	}
	bridge, err := newWorkspaceBridge(config{Workspace: home, AllowHostAccess: true, DenyRead: []string{filepath.Dir(private)}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bridge.close)
	call := func(token, action string, args workspaceRequest) *httptest.ResponseRecorder {
		t.Helper()
		args.workspaceEnvironment = workspaceEnvironment{User: "admin", ID: "kept"}
		body, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, workspaceRoute+action, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		res := httptest.NewRecorder()
		bridge.ServeHTTP(res, req)
		return res
	}
	if r := call("wrong", "open", workspaceRequest{}); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", r.Code)
	}
	res := call("test", "open", workspaceRequest{})
	var opened struct {
		Roots       []string
		CanEscalate bool
	}
	if err := json.Unmarshal(res.Body.Bytes(), &opened); err != nil || res.Code != 200 || len(opened.Roots) != 1 ||
		opened.Roots[0] != filepath.Join(bridge.workspaceRoot, "admin", "kept") || !opened.CanEscalate {
		t.Fatalf("workspace open status = %d, roots = %v, error = %v", res.Code, opened.Roots, err)
	}
	res = call("test", "run", workspaceRequest{Command: sandbox.Command{Program: "/bin/pwd", Cwd: opened.Roots[0], Timeout: 5 * time.Second}})
	var result sandbox.Result
	if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil || res.Code != 200 || result.ExitCode != 0 ||
		strings.TrimSpace(result.Stdout) != opened.Roots[0] {
		t.Fatalf("sandboxed command did not run in its environment: status %d, reply %s, error %v", res.Code, res.Body, err)
	}
	if r := call("test", "openFile", workspaceRequest{Path: private}); r.Code == 200 || strings.Contains(r.Body.String(), "private test data") {
		t.Fatalf("the workspace bridge exposed a protected file: status %d", r.Code)
	}
	if r := call("test", "openFile", workspaceRequest{Path: imported}); r.Code != 200 || r.Body.String() != "existing checkout" {
		t.Fatalf("the workspace bridge could not open an allowed host file: status %d, reply %s", r.Code, r.Body)
	}
}

func TestManagedRunnerTerminal(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("managed workspaces use macOS Seatbelt")
	}
	t.Setenv("SHELL", "/bin/sh")
	for _, test := range []struct {
		name  string
		allow bool
	}{
		{name: "disabled by default"},
		{name: "enabled", allow: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			bridge, err := newWorkspaceBridge(config{Workspace: t.TempDir(), AllowTerminal: test.allow}, "test")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(bridge.close)
			key := workspaceEnvironment{User: "admin", ID: "shell"}
			box, err := bridge.open(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(bridge)
			t.Cleanup(server.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			conn, res, err := websocket.Dial(ctx, server.URL+workspaceRoute+"terminal", &websocket.DialOptions{
				HTTPHeader: http.Header{"Authorization": []string{"Bearer test"}},
			})
			if !test.allow {
				if err == nil || res == nil || res.StatusCode != http.StatusNotFound {
					t.Fatalf("disabled terminal returned %v, %v", res, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			root := box.Roots()[0]
			write := func(v any) {
				t.Helper()
				if err := wsjson.Write(ctx, conn, v); err != nil {
					t.Fatal(err)
				}
			}
			read := func() workspaceFrame {
				t.Helper()
				var frame workspaceFrame
				if err := wsjson.Read(ctx, conn, &frame); err != nil {
					t.Fatal(err)
				}
				return frame
			}
			write(workspaceRequest{workspaceEnvironment: key, Terminal: sandbox.TerminalSpec{Cwd: root, Cols: 80, Rows: 24}})
			if f := read(); f.Kind != "ready" || f.Failure != nil {
				t.Fatalf("terminal did not start: %+v", f)
			}
			write(workspaceFrame{Kind: "resize", Cols: 93, Rows: 32})
			write(workspaceFrame{Kind: "stdin", Data: []byte("pwd; stty size; printf 'shell-ok-%s\\n' 42; exit 7\n")})
			var output strings.Builder
			for {
				f := read()
				if f.Kind == "exit" {
					if f.Exit != 7 || f.Failure != nil {
						t.Fatalf("terminal did not return the shell's exit status: %+v", f)
					}
					break
				}
				output.Write(f.Data)
			}
			for _, want := range []string{root, "32 93", "shell-ok-42"} {
				if !strings.Contains(output.String(), want) {
					t.Errorf("terminal output %q does not contain %q", output.String(), want)
				}
			}
		})
	}
}

func TestManagedRunnerConfinesWorkspaceRequests(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("managed workspaces use macOS Seatbelt")
	}
	bridge, err := newWorkspaceBridge(config{Workspace: t.TempDir()}, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(bridge.close)
	first := workspaceEnvironment{User: "admin", ID: "first"}
	second := workspaceEnvironment{User: "admin", ID: "second"}
	box, err := bridge.open(t.Context(), second)
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(box.Roots()[0], "other.txt")
	if err := os.WriteFile(other, []byte("other environment"), 0600); err != nil {
		t.Fatal(err)
	}
	if file, err := bridge.file(t.Context(), workspaceRequest{workspaceEnvironment: first, Path: other}); err == nil {
		file.Close()
		t.Fatal("managed workspace opened a file in another environment")
	}
	command := sandbox.Command{Program: "/bin/pwd", Cwd: box.Roots()[0], Timeout: time.Second}
	if _, err := bridge.call(t.Context(), "run", workspaceRequest{workspaceEnvironment: first, Command: command}); err == nil {
		t.Fatal("managed command used another environment's directory")
	}
	command.FullAccess = true
	if _, err := bridge.call(t.Context(), "run", workspaceRequest{workspaceEnvironment: second, Command: command}); err == nil {
		t.Fatal("managed runner allowed a command with full access")
	}
	command.FullAccess = false
	result, err := bridge.call(t.Context(), "run", workspaceRequest{workspaceEnvironment: second, Command: command})
	if err != nil || result.(sandbox.Result).ExitCode != 0 || strings.TrimSpace(result.(sandbox.Result).Stdout) != command.Cwd {
		t.Fatalf("managed command returned %+v, %v", result, err)
	}
}
