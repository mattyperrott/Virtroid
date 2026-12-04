package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"virtroid/backend/internal/config"
)

// viewerFixture is a fake runtime for the viewer reuse check: socket files,
// the server's pid file, and a /proc with the server and the kernel's table
// of Unix sockets.
type viewerFixture struct {
	t            *testing.T
	dir          string
	proc         string
	viewerSocket string
	serverSocket string
	pidFile      string
	pid          string
}

func newViewerFixture(t *testing.T) *viewerFixture {
	t.Helper()
	// Unix socket paths are short (104 bytes on macOS): t.TempDir is too long.
	dir, err := os.MkdirTemp("", "vr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := &viewerFixture{
		t:            t,
		dir:          dir,
		proc:         filepath.Join(dir, "proc"),
		viewerSocket: filepath.Join(dir, "viewer.sock"),
		serverSocket: filepath.Join(dir, "scrcpy.sock"),
		pidFile:      filepath.Join(dir, "server.pid"),
		pid:          "4242",
	}
	f.socketFile(f.viewerSocket)
	f.socketFile(f.serverSocket)
	f.write(f.pidFile, f.pid+"\n")
	f.write(filepath.Join(f.proc, f.pid, "status"), "Name:\tapp_process\nUmask:\t0077\nState:\tS (sleeping)\nTgid:\t4242\n")
	f.write(filepath.Join(f.proc, f.pid, "cmdline"), "app_process\x00/\x00org.server.scrcpy.Server\x00/127.0.0.1\x001600\x00")
	f.write(filepath.Join(f.proc, "net", "unix"), f.unixTable(f.listening(f.serverSocket, 81234), f.listening(f.viewerSocket, 81240)))
	return f
}

// socketFile leaves a socket file with no listener, as a dead server does.
func (f *viewerFixture) socketFile(path string) {
	f.t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		f.t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	_ = listener.Close()
}

func (f *viewerFixture) write(path, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// Lines as the kernel's unix_seq_show prints them: "%pK: %08X %08X %08X %04X %02X %5lu path".
func (f *viewerFixture) listening(path string, inode int) string {
	return fmt.Sprintf("0000000000000000: %08X %08X %08X %04X %02X %5d %s", 2, 0, 0x10000, 1, 1, inode, path)
}

func (f *viewerFixture) connected(path string, inode int) string {
	return fmt.Sprintf("0000000000000000: %08X %08X %08X %04X %02X %5d %s", 3, 0, 0, 1, 3, inode, path)
}

func (f *viewerFixture) unixTable(lines ...string) string {
	return "Num       RefCount Protocol Flags    Type St Inode Path\n" +
		"0000000000000000: 00000002 00000000 00010000 0001 01  4321 /dev/socket/property_service\n" +
		"0000000000000000: 00000003 00000000 00000000 0001 03 99999\n" +
		strings.Join(lines, "\n") + "\n"
}

func (f *viewerFixture) check() string {
	f.t.Helper()
	script := viewerReuseCheckAt(f.proc, f.viewerSocket, f.serverSocket, f.pidFile) + `; echo "$viewer_reuse"`
	out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput()
	if err != nil {
		f.t.Fatalf("reuse check failed: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestViewerReuseCheckKeepsALiveIdleServer(t *testing.T) {
	if got := newViewerFixture(t).check(); got != "ok" {
		t.Fatalf("live idle viewer: viewer_reuse = %q, want ok", got)
	}
	// Small inode numbers are padded: "%5lu".
	f := newViewerFixture(t)
	f.write(filepath.Join(f.proc, "net", "unix"), f.unixTable(f.listening(f.serverSocket, 12), f.listening(f.viewerSocket, 345)))
	if got := f.check(); got != "ok" {
		t.Fatalf("padded inodes: viewer_reuse = %q, want ok", got)
	}
	// Running and disk sleep can accept as well.
	for _, state := range []string{"R (running)", "D (disk sleep)"} {
		f := newViewerFixture(t)
		f.write(filepath.Join(f.proc, f.pid, "status"), "Name:\tapp_process\nState:\t"+state+"\n")
		if got := f.check(); got != "ok" {
			t.Fatalf("state %s: viewer_reuse = %q, want ok", state, got)
		}
	}
}

func TestViewerReuseCheckRefusesADeadOrUnreachableServer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(f *viewerFixture)
		want   string
	}{
		{"viewer socket gone", func(f *viewerFixture) { _ = os.Remove(f.viewerSocket) }, "viewer-socket-missing"},
		{"server served its session", func(f *viewerFixture) { _ = os.Remove(f.serverSocket) }, "server-socket-missing"},
		{"server socket is a plain file", func(f *viewerFixture) {
			_ = os.Remove(f.serverSocket)
			f.write(f.serverSocket, "")
		}, "server-socket-missing"},
		{"no pid file (older viewer script)", func(f *viewerFixture) { _ = os.Remove(f.pidFile) }, "server-pid-missing"},
		{"empty pid file", func(f *viewerFixture) { f.write(f.pidFile, "") }, "server-pid-missing"},
		{"pid file not a number", func(f *viewerFixture) { f.write(f.pidFile, "../1\n") }, "server-pid-missing"},
		{"process gone", func(f *viewerFixture) { _ = os.RemoveAll(filepath.Join(f.proc, f.pid)) }, "server-exited"},
		{"zombie", func(f *viewerFixture) {
			f.write(filepath.Join(f.proc, f.pid, "status"), "Name:\tapp_process\nState:\tZ (zombie)\n")
		}, "server-exited"},
		{"dead", func(f *viewerFixture) {
			f.write(filepath.Join(f.proc, f.pid, "status"), "Name:\tapp_process\nState:\tX (dead)\n")
		}, "server-exited"},
		{"stopped", func(f *viewerFixture) {
			f.write(filepath.Join(f.proc, f.pid, "status"), "Name:\tapp_process\nState:\tT (stopped)\n")
		}, "server-exited"},
		{"pid now someone else's", func(f *viewerFixture) {
			f.write(filepath.Join(f.proc, f.pid, "cmdline"), "/system/bin/sh\x00-c\x00sleep 5\x00")
		}, "server-exited"},
		{"server socket file left behind", func(f *viewerFixture) {
			f.write(filepath.Join(f.proc, "net", "unix"), f.unixTable(f.listening(f.viewerSocket, 81240)))
		}, "server-not-listening"},
		{"server socket only connected, not listening", func(f *viewerFixture) {
			f.write(filepath.Join(f.proc, "net", "unix"), f.unixTable(f.connected(f.serverSocket, 81234), f.listening(f.viewerSocket, 81240)))
		}, "server-not-listening"},
		{"listener on a longer path only", func(f *viewerFixture) {
			f.write(filepath.Join(f.proc, "net", "unix"), f.unixTable(f.listening(f.serverSocket+".old", 81234), f.listening(f.viewerSocket, 81240)))
		}, "server-not-listening"},
		{"listener on a look-alike path only", func(f *viewerFixture) {
			lookAlike := strings.TrimSuffix(f.serverSocket, ".sock") + "xsock"
			f.write(filepath.Join(f.proc, "net", "unix"), f.unixTable(f.listening(lookAlike, 81234), f.listening(f.viewerSocket, 81240)))
		}, "server-not-listening"},
		{"viewercrypt not listening", func(f *viewerFixture) {
			f.write(filepath.Join(f.proc, "net", "unix"), f.unixTable(f.listening(f.serverSocket, 81234)))
		}, "viewer-not-listening"},
		{"no socket table", func(f *viewerFixture) { _ = os.Remove(filepath.Join(f.proc, "net", "unix")) }, "server-not-listening"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newViewerFixture(t)
			tc.mutate(f)
			if got := f.check(); got != tc.want {
				t.Fatalf("viewer_reuse = %q, want %q", got, tc.want)
			}
		})
	}
}

// On Linux the check runs against the real /proc: a live listener and server
// pass, and the same files after the server dies don't.
func TestViewerReuseCheckAgainstTheKernel(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs Linux's /proc")
	}
	dir, err := os.MkdirTemp("", "vr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	viewerSocket := filepath.Join(dir, "viewer.sock")
	serverSocket := filepath.Join(dir, "scrcpy.sock")
	pidFile := filepath.Join(dir, "server.pid")

	viewerListener, err := net.ListenUnix("unix", &net.UnixAddr{Name: viewerSocket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer viewerListener.Close()
	serverListener, err := net.ListenUnix("unix", &net.UnixAddr{Name: serverSocket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	serverListener.SetUnlinkOnClose(false)
	defer serverListener.Close()

	// A stand-in server whose command line names the scrcpy class.
	server := exec.Command("/bin/sh", "-c", "sleep 60", viewerServerClass)
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Process.Kill() }()
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(server.Process.Pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	check := func() string {
		script := viewerReuseCheckAt("/proc", viewerSocket, serverSocket, pidFile) + `; echo "$viewer_reuse"`
		out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("reuse check failed: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := check(); got != "ok" {
		t.Fatalf("live server: viewer_reuse = %q, want ok", got)
	}

	// Not yet reaped: a zombie.
	if err := server.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", server.Process.Pid))
		if strings.Contains(string(status), "State:\tZ") || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := check(); got != "server-exited" {
		t.Fatalf("zombie server: viewer_reuse = %q, want server-exited", got)
	}
	_ = server.Wait()
	if got := check(); got != "server-exited" {
		t.Fatalf("reaped server: viewer_reuse = %q, want server-exited", got)
	}

	// A live server whose listener closed: the file stays, the table entry goes.
	server2 := exec.Command("/bin/sh", "-c", "sleep 60", viewerServerClass)
	if err := server2.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server2.Process.Kill(); _ = server2.Wait() }()
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(server2.Process.Pid)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := check(); got != "ok" {
		t.Fatalf("second live server: viewer_reuse = %q, want ok", got)
	}
	_ = serverListener.Close()
	if _, err := os.Stat(serverSocket); err != nil {
		t.Fatalf("socket file should outlive its listener: %v", err)
	}
	if got := check(); got != "server-not-listening" {
		t.Fatalf("closed listener: viewer_reuse = %q, want server-not-listening", got)
	}
}

func TestViewerScriptRecordsItsServerOnceItListens(t *testing.T) {
	socketWait := strings.Index(viewerScriptContent, `echo "scrcpy socket did not open"`)
	record := strings.Index(viewerScriptContent, `echo "$SERVER_PID" > "$SOCKETS/server.pid"`)
	crypt := strings.Index(viewerScriptContent, `"$VIEWERCRYPT" -listen`)
	if socketWait < 0 || record < 0 || crypt < 0 {
		t.Fatalf("viewer script lacks the socket wait, the pid record or viewercrypt (%d, %d, %d)", socketWait, record, crypt)
	}
	if !(socketWait < record && record < crypt) {
		t.Fatal("the viewer script must record its server after the socket opens and before viewercrypt listens")
	}
	if viewerServerPIDPath != viewerSocketDir+"/server.pid" {
		t.Fatalf("node reads %s, script writes %s/server.pid", viewerServerPIDPath, viewerSocketDir)
	}
	if !strings.Contains(viewerScriptContent, "app_process / "+viewerServerClass+" ") {
		t.Fatalf("viewer script does not start %s, which the reuse check looks for", viewerServerClass)
	}
}

func TestViewerRestartReason(t *testing.T) {
	for output, want := range map[string]string{
		"":                                      "",
		"virtroid_viewer_restart=server-exited": "server-exited",
		"something\nvirtroid_viewer_restart=server-not-listening\n": "server-not-listening",
		"service=stopped\n": "",
	} {
		if got := viewerRestartReason(output); got != want {
			t.Fatalf("viewerRestartReason(%q) = %q, want %q", output, got, want)
		}
	}
}

// dockerExecOutput frames output as Docker's multiplexed stdout stream.
func dockerExecOutput(output string) []byte {
	var buf bytes.Buffer
	header := []byte{1, 0, 0, 0, 0, 0, 0, 0}
	n := len(output)
	header[4], header[5], header[6], header[7] = byte(n>>24), byte(n>>16), byte(n>>8), byte(n)
	buf.Write(header)
	buf.WriteString(output)
	return buf.Bytes()
}

func TestViewerStartChecksTheIdleServerAndReportsAReplacement(t *testing.T) {
	var mu sync.Mutex
	var logs []string
	node := &nodeAgent{}
	node.cfg = config.NodeConfig{ControlPlaneURL: "https://control-plane.invalid"}
	node.controlPlane = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body map[string]any
		_ = json.NewDecoder(req.Body).Decode(&body)
		mu.Lock()
		logs = append(logs, fmt.Sprint(body["level"], " ", body["message"]))
		mu.Unlock()
		return dockerTestResponse(http.StatusOK, `{}`), nil
	})}
	runtime := runtimeAssignment{ID: "rt-viewer"}
	node.cacheRuntimeBlobKey(runtime.ID, bytes.Repeat([]byte{0x42}, 32))

	var command string
	node.docker = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/exec") && req.Method == http.MethodPost:
			var created map[string]any
			if err := json.NewDecoder(req.Body).Decode(&created); err != nil {
				t.Fatalf("decode exec create: %v", err)
			}
			command = fmt.Sprint(created["Cmd"])
			return dockerTestResponse(http.StatusCreated, `{"Id":"exec-test"}`), nil
		case strings.HasSuffix(req.URL.Path, "/start"):
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(dockerExecOutput("virtroid_viewer_restart=server-exited\n"))), Header: make(http.Header)}, nil
		default:
			return dockerTestResponse(http.StatusOK, `{"ExitCode":0,"Running":false}`), nil
		}
	})}

	if err := node.startViewerService(context.Background(), runtime, "virtroid-runtime-test", "127.0.0.1", 1280, 4000000); err != nil {
		t.Fatalf("startViewerService: %v", err)
	}
	for _, want := range []string{
		viewerReuseCheck(),
		`[ "$viewer_reuse" = ok ]; then exit 0; fi`,
		"rm -f /data/local/tmp/virtroid-viewer.log \"$public_key\" " + encryptedViewerSocketPath + " " + scrcpySocketPath + " " + viewerServerPIDPath + ";",
	} {
		if !strings.Contains(command, want) {
			t.Fatalf("viewer start command lacks %q:\n%s", want, command)
		}
	}
	// Reuse is decided before anything is removed or restarted.
	if strings.Index(command, viewerReuseCheck()) > strings.Index(command, "rm -f /data/local/tmp/virtroid-viewer.log") {
		t.Fatal("the reuse check runs after the old viewer's files are removed")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logs) != 1 || !strings.HasPrefix(logs[0], "warn ") || !strings.Contains(logs[0], "server-exited") {
		t.Fatalf("runtime logs = %q, want one warning naming server-exited", logs)
	}
}
