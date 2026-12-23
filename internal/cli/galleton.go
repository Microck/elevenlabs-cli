package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Microck/elevenlabs-cli/internal/elevenlabs"
	"github.com/Microck/elevenlabs-cli/internal/filelock"
	"github.com/Microck/galleton/client"
	"github.com/spf13/cobra"
)

// galletonDir is the state directory that all CLIs of this user share.
func galletonDir() (string, error) {
	if dir := os.Getenv("ELEVENLABS_GALLETON_DIR"); dir != "" {
		return filepath.Abs(dir)
	}
	return client.DefaultDir()
}

// exists fails if it cannot tell, for example without permission: a login that
// is out of reach must not count as absent.
func exists(path string) (bool, error) {
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

// hasLogins reports whether any login can exist on this computer. Without one,
// a command must not download Galleton only to find that out.
func (a *app) hasLogins() (bool, error) {
	old, err := a.oldLogins()
	if err != nil || old != "" {
		return old != "", err
	}
	dir, err := galletonDir()
	if err != nil {
		return false, err
	}
	return exists(filepath.Join(dir, "api.token"))
}

// openEngine connects to the shared daemon, which is downloaded and started if
// needed. Only a login registers a provider; Galleton saves it with the session.
func (a *app) openEngine(ctx context.Context) (*client.Client, error) {
	dir, err := galletonDir()
	if err != nil {
		return nil, err
	}
	engine, err := client.Open(ctx, client.Options{Release: a.release, Dir: dir})
	if err != nil {
		return nil, elevenlabs.ManagedError(err)
	}
	return engine, a.moveOldLogins(ctx, engine)
}

// oldLogins is the private Galleton directory of elevenlabs-cli 0.1.x, or empty.
// Its key file goes first when it is deleted, so it tells whether a move is done.
func (a *app) oldLogins() (string, error) {
	old, err := filepath.Abs(filepath.Join(a.dir, "galleton"))
	if err != nil {
		return "", err
	}
	shared, err := galletonDir()
	// They are the same if ELEVENLABS_CONFIG_DIR is the user's config directory.
	if err != nil || old == shared {
		return "", err
	}
	found, err := exists(filepath.Join(old, "master.key"))
	if err != nil || !found {
		return "", err
	}
	return old, nil
}

// moveOldLogins moves the logins of elevenlabs-cli 0.1.x, which ran a private
// daemon, into the shared one, so nobody has to log in again. Session IDs stay,
// so the profiles stay valid. Delete it together with oldLogins once users of
// 0.1.x have upgraded.
func (a *app) moveOldLogins(ctx context.Context, engine *client.Client) (err error) {
	old, err := a.oldLogins()
	if err != nil || old == "" {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	defer func() {
		if err != nil {
			err = fmt.Errorf("could not move the saved logins from %s: %w. Nothing was deleted; retry, or delete that directory and run auth login", old, err)
		}
	}()
	// This lock also keeps a 0.1.x command from starting the old daemon again.
	lock, lockErr := filelock.Acquire(ctx, filepath.Join(old, "startup.lock"))
	defer func() { filelock.Release(lock) }()
	if left, err := a.oldLogins(); err != nil || left == "" {
		return err // Without an error, another command moved them meanwhile.
	}
	if lockErr != nil {
		return lockErr
	}
	vault, stopped, err := filelock.Try(filepath.Join(old, "daemon.lock"))
	if err != nil {
		return err
	}
	filelock.Release(vault)
	if !stopped { // Only then is the published address surely the old daemon's.
		raw, err := os.ReadFile(filepath.Join(old, "endpoint.json"))
		if err != nil {
			return err
		}
		var endpoint struct{ URL string }
		if err = json.Unmarshal(raw, &endpoint); err != nil {
			return err
		}
		daemon, err := client.FromDir(endpoint.URL, old)
		if err != nil {
			return err
		}
		if err = daemon.Shutdown(ctx); err != nil {
			return err
		}
	}
	// The daemon finishes a renewal before it stops. Its host process follows.
	for _, name := range []string{"daemon.lock", "host.lock"} {
		held, err := filelock.Acquire(ctx, filepath.Join(old, name))
		if err != nil {
			return err
		}
		filelock.Release(held)
	}
	// The definition that 0.1.x wrote for its daemon is the one its logins have.
	raw, err := os.ReadFile(filepath.Join(old, "adapters.json"))
	if err != nil {
		return err
	}
	var config struct{ Providers []client.ProviderConfig }
	if err = json.Unmarshal(raw, &config); err != nil {
		return err
	}
	for _, provider := range config.Providers {
		_, err = engine.Register(ctx, provider, false)
		var failure *client.Error
		// After a conflict, Adopt keeps these logins and names the reason.
		if err != nil && !(errors.As(err, &failure) && failure.Code == "provider_conflict") {
			return err
		}
	}
	moved, err := engine.Adopt(ctx, old)
	if err != nil {
		return err
	}
	for _, login := range moved.Kept {
		a.kept = append(a.kept, login.ID)
	}
	if len(moved.Kept) > 0 {
		fmt.Fprintf(a.stderr, "elevenlabs: could not move every saved login from %s (%s). Run auth login for the profiles that no longer work, then delete that directory.\n", old, moved.Kept[0].Reason)
		return nil
	}
	if err = os.Remove(filepath.Join(old, "master.key")); err != nil {
		return err
	}
	filelock.Release(lock) // Windows cannot delete an open file.
	lock = nil
	_ = os.RemoveAll(old) // No login is left in it, so a leftover does no harm.
	return nil
}

func (a *app) service() *cobra.Command {
	service := &cobra.Command{Use: "service", Short: "Keep saved logins renewed from OS login on",
		Long: "Keep saved logins renewed from OS login on, also while no command runs.\nThe service is optional. All CLIs that use Galleton share it, so installing or removing it affects their logins too."}
	command := func(name, short, note string) *cobra.Command {
		return &cobra.Command{Use: name, Short: short, Args: exact(0), RunE: func(cmd *cobra.Command, _ []string) error {
			if name == "install" {
				if _, err := a.openEngine(cmd.Context()); err != nil {
					return err
				}
			}
			installed, err := runService(cmd.Context(), name)
			if err != nil {
				return err
			}
			return a.print(map[string]any{"installed": installed, "note": note})
		}}
	}
	service.AddCommand(
		command("status", "Show whether the shared service is installed", "All CLIs that use Galleton share this service."),
		command("install", "Install the shared service", "All CLIs that use Galleton share this service."),
		command("remove", "Remove the shared service, also for the other CLIs", "This also applies to the other CLIs that use Galleton. Saved logins stay and are renewed when a command runs."),
	)
	return service
}

// runService runs the installed Galleton; without one there is no service.
func runService(ctx context.Context, action string) (bool, error) {
	dir, err := galletonDir()
	if err != nil {
		return false, err
	}
	program := filepath.Join(dir, "bin", "galleton")
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	if found, err := exists(program); err != nil || !found {
		return false, err
	}
	out, err := exec.CommandContext(ctx, program, "service", action, "--dir", dir).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return false, errors.New(strings.TrimSpace(string(exit.Stderr)))
	}
	if err != nil {
		return false, err
	}
	// install answers with the address of the daemon it started.
	result := struct{ Installed bool }{action == "install"}
	return result.Installed, json.Unmarshal(out, &result)
}
