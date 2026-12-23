package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Microck/elevenlabs-cli/internal/elevenlabs"
	"github.com/Microck/elevenlabs-cli/internal/testgalleton"
	"github.com/Microck/galleton/client"
)

const fixtureSession = `{"user_agent":"Mozilla/5.0 fixture","api_key":"fixture-key","access_token":"fixture-access","refresh_token":"fixture-refresh","expires_at":"2099-01-01T00:00:00Z"}`

// fixture is a local site, a computer without Galleton, and the CLI on it.
type fixture struct {
	dir, shared string // the CLI's directory and Galleton's
	provider    func(string) client.ProviderConfig
	release     client.Release // built from the version in go.mod
	run         func([]string, string) (int, string, string)
}

func newFixture(t *testing.T) fixture {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			if r.PostForm.Get("refresh_token") == "rejected-refresh" {
				w.WriteHeader(401)
				return
			}
			fmt.Fprint(w, `{"access_token":"fixture-access","refresh_token":"fixture-refresh","expires_in":"3600"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture-access" {
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, `{"user_id":"fixture-account"}`)
	}))
	t.Cleanup(server.Close)
	shared, release := testgalleton.Isolate(t)
	f := fixture{dir: t.TempDir(), shared: shared, release: release}
	t.Setenv("ELEVENLABS_CONFIG_DIR", f.dir)
	f.provider = func(key string) client.ProviderConfig {
		return testgalleton.Provider(elevenlabs.Provider(key), server.URL, server.URL)
	}
	f.run = func(args []string, input string) (int, string, string) {
		var out, stderr bytes.Buffer
		a := &app{stdin: strings.NewReader(input), stdout: &out, stderr: &stderr, apiBase: server.URL, release: release, provider: f.provider}
		code := a.execute(context.Background(), "test", args)
		return code, out.String(), stderr.String()
	}
	return f
}

func (f fixture) must(t *testing.T, input string, args ...string) string {
	t.Helper()
	code, out, stderr := f.run(args, input)
	if code != 0 {
		t.Fatalf("%v: %d %s", args, code, stderr)
	}
	return out
}

func present(t *testing.T, path string) bool {
	t.Helper()
	found, err := exists(path)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func (f fixture) sessions(t *testing.T) []client.Metadata {
	t.Helper()
	engine, err := client.Open(context.Background(), client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := engine.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return sessions
}

func TestGalletonIsOnlyDownloadedForALogin(t *testing.T) {
	f := newFixture(t)
	// A profile that was copied here without its login.
	path := filepath.Join(f.dir, "profiles", "default.json")
	if err := elevenlabs.SaveSession(path, &elevenlabs.Session{GalletonID: "elevenlabs-elsewhere", APIKey: "fixture-key", UserAgent: "fixture"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"auth", "status"}, {"auth", "status", "--check"}, {"me", "show"}} {
		if code, _, stderr := f.run(args, ""); code != 3 || !strings.Contains(stderr, "auth login") {
			t.Fatalf("%v: %d %s", args, code, stderr)
		}
	}
	for _, args := range [][]string{{"--help"}, {"--version"}, {"auth", "service", "status"}, {"auth", "service", "remove"}, {"auth", "logout", "--yes"}, {"auth", "logout", "--yes"}} {
		f.must(t, "", args...)
	}
	if present(t, f.shared) || present(t, path) {
		t.Fatal("Galleton was installed or the profile stayed")
	}
	f.must(t, fixtureSession, "auth", "login", "--session", "-")
	if !present(t, filepath.Join(f.shared, "bin")) || len(f.sessions(t)) != 1 {
		t.Fatal("login did not use the shared Galleton")
	}
	if out := f.must(t, "", "auth", "service", "status"); !strings.Contains(out, `"installed":false`) {
		t.Fatal(out)
	}
}

func TestThePinnedReleaseMatchesTheClient(t *testing.T) {
	pinned, built := elevenlabs.Release(), newFixture(t).release
	if pinned.Version != built.Version || len(pinned.Files) != 6 {
		t.Fatalf("galleton.json has %s for %d systems, go.mod has %s", pinned.Version, len(pinned.Files), built.Version)
	}
}

// oldLogin is what elevenlabs-cli 0.1.1 leaves behind while its daemon still
// runs: Galleton 0.1.1, with its address published by the CLI, and a profile.
func oldLogin(t *testing.T, f fixture) (dir, profile string) {
	t.Helper()
	dir = filepath.Join(f.dir, "galleton")
	startOldDaemon(t, dir, oldProvider(f, "fixture-key"))
	profile = filepath.Join(f.dir, "profiles", "default.json")
	if err := elevenlabs.SaveSession(profile, &elevenlabs.Session{GalletonID: "elevenlabs-old", APIKey: "fixture-key", UserAgent: "Mozilla/5.0 fixture"}); err != nil {
		t.Fatal(err)
	}
	return dir, profile
}

// 0.1.x had one provider, named "elevenlabs".
func oldProvider(f fixture, key string) client.ProviderConfig {
	var provider map[string]any
	_ = json.Unmarshal(f.provider(key), &provider)
	provider["name"] = "elevenlabs"
	raw, _ := json.Marshal(provider)
	return raw
}

func writeOldConfig(t *testing.T, dir string, provider client.ProviderConfig) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "adapters.json"), []byte(`{"providers":[`+string(provider)+`]}`), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLoginsOfThePrivateDaemonMove(t *testing.T) {
	f := newFixture(t)
	old, _ := oldLogin(t, f)
	// Commands that start together must not disturb each other's move.
	failures := make(chan string, 3)
	for range cap(failures) {
		go func() {
			code, _, stderr := f.run([]string{"me", "show"}, "")
			if code == 0 {
				stderr = ""
			}
			failures <- stderr
		}()
	}
	for range cap(failures) {
		if failure := <-failures; failure != "" {
			t.Error(failure)
		}
	}
	if present(t, old) {
		t.Fatal("the old directory is still there")
	}
	f.must(t, "", "auth", "refresh")
	if sessions := f.sessions(t); len(sessions) != 1 || sessions[0].ID != "elevenlabs-old" || sessions[0].Status != "ready" {
		t.Fatalf("%+v", sessions)
	}
	f.must(t, "", "auth", "logout", "--yes")
	if len(f.sessions(t)) != 0 {
		t.Fatal("logout left the login")
	}
}

// A login that cannot move yet may move later, so its profile has to remember it.
func TestALoginThatCannotMoveIsNotLost(t *testing.T) {
	for _, relogin := range []bool{false, true} {
		t.Run(fmt.Sprintf("relogin %t", relogin), func(t *testing.T) {
			f := newFixture(t)
			old, profile := oldLogin(t, f)
			writeOldConfig(t, old, oldProvider(f, "other-key")) // Not what the login has.
			if relogin {
				f.must(t, fixtureSession, "auth", "login", "--session", "-")
				f.must(t, "", "me", "show")
			}
			if code, out, stderr := f.run([]string{"auth", "logout", "--yes"}, ""); code != 1 || out != "" || !strings.Contains(stderr, old) {
				t.Fatalf("logout forgot a login that still exists: %d %s %s", code, out, stderr)
			}
			if raw, err := os.ReadFile(profile); err != nil || !strings.Contains(string(raw), "elevenlabs-old") {
				t.Fatalf("the reference is lost: %s %v", raw, err)
			}
			writeOldConfig(t, old, oldProvider(f, "fixture-key"))
			f.must(t, "", "auth", "logout", "--yes")
			if len(f.sessions(t)) != 0 || present(t, old) || present(t, profile) {
				t.Fatal("logout left something behind")
			}
		})
	}
}

func TestLogoutKeepsTheProfileIfLoginsAreOutOfReach(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs directory permissions that apply to this user")
	}
	f := newFixture(t)
	f.must(t, fixtureSession, "auth", "login", "--session", "-")
	old := filepath.Join(f.dir, "galleton")
	if err := os.Mkdir(old, 0700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{f.shared, old} {
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		code, _, stderr := f.run([]string{"auth", "logout", "--yes"}, "")
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if code != 1 || !strings.Contains(stderr, "permission denied") || !present(t, filepath.Join(f.dir, "profiles", "default.json")) {
			t.Fatalf("%s: %d %s", dir, code, stderr)
		}
	}
	f.must(t, "", "auth", "logout", "--yes")
	if len(f.sessions(t)) != 0 {
		t.Fatal("logout left the login")
	}
}

func startOldDaemon(t *testing.T, dir string, provider client.ProviderConfig) {
	t.Helper()
	raw, err := testgalleton.Build("0.1.1")
	if err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(t.TempDir(), "galleton.exe")
	if err = os.WriteFile(program, raw, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(program, "init", "--dir", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	writeOldConfig(t, dir, provider)
	log, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	daemon := exec.Command(program, "serve", "--dir", dir, "--config", filepath.Join(dir, "adapters.json"), "--listen", "127.0.0.1:0")
	daemon.Stderr = log
	if err = daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Process.Kill(); _ = daemon.Wait() })
	var address string
	for deadline := time.Now().Add(20 * time.Second); address == ""; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the old daemon did not start")
		}
		out, _ := os.ReadFile(log.Name())
		if _, after, ok := strings.Cut(string(out), "Galleton listening on "); ok {
			address = "http://" + strings.Fields(after)[0]
		}
	}
	endpoint, _ := json.Marshal(map[string]string{"url": address, "version": "v0.1.1", "config": "fingerprint"})
	if err = os.WriteFile(filepath.Join(dir, "endpoint.json"), endpoint, 0600); err != nil {
		t.Fatal(err)
	}
	engine, err := client.FromDir(address, dir)
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour)
	if _, err = engine.Connect(context.Background(), "elevenlabs-old", client.Credentials{Provider: "elevenlabs", AccessToken: "fixture-access", RefreshToken: "fixture-refresh", AccessExpiresAt: &expires, Secrets: map[string]string{"user_agent": "Mozilla/5.0 fixture"}}); err != nil {
		t.Fatal(err)
	}
}

// Every application key has its own provider, so no login, accepted or not,
// affects the other profiles.
func TestLoginWithAnotherApplicationKey(t *testing.T) {
	f := newFixture(t)
	f.must(t, fixtureSession, "auth", "login", "--profile", "work", "--session", "-")
	otherKey := strings.Replace(fixtureSession, "fixture-key", "other-key", 1)
	rejected := strings.Replace(otherKey, "fixture-refresh", "rejected-refresh", 1)
	if code, _, stderr := f.run([]string{"auth", "login", "--session", "-"}, rejected); code != 3 {
		t.Fatalf("%d %s", code, stderr)
	}
	f.must(t, "", "auth", "refresh", "--profile", "work")
	engine, err := client.Open(context.Background(), client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if providers, err := engine.Providers(context.Background()); err != nil || len(providers) != 1 {
		t.Fatalf("the rejected login left its provider: %+v %v", providers, err)
	}
	f.must(t, otherKey, "auth", "login", "--session", "-")
	f.must(t, "", "auth", "refresh")
	f.must(t, "", "auth", "refresh", "--profile", "work")
}
