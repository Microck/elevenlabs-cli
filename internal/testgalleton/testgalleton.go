// Package testgalleton runs the real Galleton with disposable state.
package testgalleton

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Microck/elevenlabs-cli/internal/filelock"
	"github.com/Microck/galleton/client"
)

// The Go caches are found through the environment, which tests replace.
var environ = append(os.Environ(), "GOWORK=off", "GOFLAGS=", "CGO_ENABLED=0")

// The program of the version that go.mod names for the client.
var current = sync.OnceValues(func() (program []byte, err error) {
	list := exec.Command("go", "list", "-m", "-f", "{{.Version}}", "github.com/Microck/galleton")
	list.Env = environ
	out, err := list.Output()
	if err != nil {
		return nil, err
	}
	version = strings.TrimPrefix(strings.TrimSpace(string(out)), "v")
	return Build(version)
})
var version string

// Build compiles a published Galleton version from its checksum-verified module.
func Build(version string) ([]byte, error) {
	download := exec.Command("go", "mod", "download", "-json", "github.com/Microck/galleton@v"+version)
	download.Env = environ
	raw, err := download.Output()
	if err != nil {
		return nil, fmt.Errorf("download Galleton %s: %w", version, err)
	}
	var module struct{ Dir string }
	if err := json.Unmarshal(raw, &module); err != nil {
		return nil, err
	}
	temp, err := os.MkdirTemp("", "galleton-build-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(temp)
	program := filepath.Join(temp, "galleton.exe")
	build := exec.Command("go", "build", "-o", program, "./cmd/galleton")
	build.Dir, build.Env = module.Dir, environ
	if out, err := build.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("build Galleton %s: %w: %s", version, err, out)
	}
	return os.ReadFile(program)
}

// Isolate gives the test its own user directories and stops the shared daemon
// there when the test ends. It returns the shared state directory and a release
// that is downloaded from a local server.
func Isolate(t *testing.T) (string, client.Release) {
	t.Helper()
	program, err := current()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, home)
	}
	t.Setenv("ELEVENLABS_GALLETON_DIR", "")
	dir, err := client.DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Stop(t, dir) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(program) }))
	t.Cleanup(server.Close)
	sum := sha256.Sum256(program)
	return dir, client.Release{Version: version, Files: map[string]client.ReleaseFile{
		runtime.GOOS + "-" + runtime.GOARCH: {URL: server.URL, SHA256: hex.EncodeToString(sum[:])},
	}}
}

// Stop ends the daemon of a state directory, if one runs, and waits for it.
func Stop(t *testing.T, dir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	raw, err := os.ReadFile(filepath.Join(dir, "endpoint.json"))
	if os.IsNotExist(err) {
		return
	}
	var endpoint struct{ URL string }
	if err == nil {
		err = json.Unmarshal(raw, &endpoint)
	}
	var daemon *client.Client
	if err == nil {
		daemon, err = client.FromDir(endpoint.URL, dir)
	}
	if err == nil {
		err = daemon.Shutdown(ctx)
	}
	var lock *os.File
	if err == nil {
		lock, err = filelock.Acquire(ctx, filepath.Join(dir, "daemon.lock"))
	}
	if err != nil {
		t.Error("the daemon did not stop:", err)
	}
	filelock.Release(lock)
}

// Provider redirects a provider definition to local fixture servers.
func Provider(raw client.ProviderConfig, tokenBase, apiBase string) client.ProviderConfig {
	var provider map[string]any
	if err := json.Unmarshal(raw, &provider); err != nil {
		panic(err)
	}
	refresh, err := url.Parse(provider["refresh_url"].(string))
	if err != nil {
		panic(err)
	}
	provider["origins"] = []string{tokenBase}
	if tokenBase != apiBase {
		provider["origins"] = []string{tokenBase, apiBase}
	}
	provider["refresh_url"] = tokenBase + "/token?" + refresh.RawQuery
	provider["allow_http_loopback"] = true
	out, _ := json.Marshal(provider)
	return out
}

// Fixture opens a daemon that holds the login "fixture" for a local API.
func Fixture(t *testing.T, provider client.ProviderConfig, apiBase string) *client.Client {
	t.Helper()
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"access_token":"fixture","refresh_token":"fixture-refresh","expires_in":"3600"}`)
	}))
	t.Cleanup(token.Close)
	_, release := Isolate(t)
	ctx := context.Background()
	engine, err := client.Open(ctx, client.Options{Release: release})
	if err != nil {
		t.Fatal(err)
	}
	registered, err := engine.Register(ctx, Provider(provider, token.URL, apiBase), false)
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour)
	if _, err := engine.Connect(ctx, "fixture", client.Credentials{Provider: registered.Name, AccessToken: "fixture", RefreshToken: "fixture-refresh", AccessExpiresAt: &expires, Secrets: map[string]string{"user_agent": "Mozilla/5.0 fixture"}}); err != nil {
		t.Fatal(err)
	}
	return engine
}
