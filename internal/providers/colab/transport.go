package colab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	core "github.com/openclaw/crabbox/internal/cli"
)

type transport struct {
	binary, dir, identity string
	env                   []string
}

func supportedHost(host string) bool { return host == "linux" || host == "darwin" }

func newTransport() (*transport, error) {
	if !supportedHost(runtime.GOOS) {
		return nil, errors.New("Colab requires a Linux or macOS host")
	}
	binary, err := exec.LookPath("colab")
	if err != nil {
		return nil, errors.New("install google-colab-cli (0.8.1 or compatible) on PATH")
	}
	binary, err = filepath.EvalSymlinks(binary)
	if err != nil || !filepath.IsAbs(binary) {
		return nil, errors.New("cannot resolve installed colab executable")
	}
	cwd, err := filepath.Abs(".")
	if err != nil {
		return nil, err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, err
	}
	for p := cwd; ; p = filepath.Dir(p) {
		if _, err := os.Lstat(filepath.Join(p, ".git")); err == nil {
			cwd = p
			break
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	outside := func(path string) bool {
		rel, err := filepath.Rel(cwd, path)
		return err == nil && !filepath.IsLocal(rel)
	}
	if !outside(binary) {
		return nil, errors.New("colab executable must be installed outside the repository")
	}
	home, err := os.UserConfigDir()
	if err != nil || !filepath.IsAbs(home) {
		return nil, errors.New("colab needs an absolute user configuration directory")
	}
	dir := filepath.Join(home, "crabbox", "colab")
	if !outside(dir) {
		return nil, errors.New("colab state must be outside the repository")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil || !outside(dir) {
		return nil, errors.New("unsafe colab state path")
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("colab state directory must be private (0700)")
	}

	// The SSH proxy re-invokes Python with -m. Never import repository
	// modules or search the checkout for ssh, ssh-keygen or Python.
	env := []string{"PATH=/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin", "PYTHONSAFEPATH=1"}
	for _, key := range []string{"HOME", "USER", "LANG", "LC_ALL", "SSH_AUTH_SOCK", "DBUS_SESSION_BUS_ADDRESS", "XDG_RUNTIME_DIR", "COLAB_CLI_PUBLIC_API", "COLAB_CLI_REQUEST_TIMEOUT"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return &transport{binary: binary, dir: dir, env: env}, nil
}

var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,199}$`)

func (t *transport) config(name string) string { return filepath.Join(t.dir, name+".json") }

func (t *transport) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, t.binary, append([]string{"--config", t.config(name)}, args...)...)
	cmd.Dir = t.dir
	cmd.Env = t.env
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (t *transport) control(ctx context.Context, name string, args ...string) (string, error) {
	cmd := t.command(ctx, name, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	// Never surface control output: even upload errors may include proxy tokens.
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("colab %s failed: %w", args[0], err)
	}
	return buf.String(), nil
}

var balanceLine = regexp.MustCompile(`(?m)^Current balance: ([0-9]+\.[0-9]{2}) compute units\r?$`)

func (t *transport) preflight(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if err := core.ValidateLocalCommandProcessGroupJoin(ctx); err != nil {
			return err
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	paths := []string{filepath.Join(home, ".ssh", "id_ed25519.pub"), filepath.Join(home, ".ssh", "id_ecdsa.pub")}
	if key := os.Getenv("CRABBOX_COLAB_IDENTITY"); key != "" {
		if !filepath.IsAbs(key) || !strings.HasSuffix(key, ".pub") {
			return errors.New("CRABBOX_COLAB_IDENTITY must be an absolute public key path ending in .pub")
		}
		paths = []string{key}
	}
	t.identity = ""
	for _, path := range paths {
		if st, e := os.Stat(path); e == nil && st.Mode().IsRegular() && st.Size() > 0 {
			t.identity = path
			break
		}
	}
	if t.identity == "" {
		return errors.New("missing Colab SSH public key; set CRABBOX_COLAB_IDENTITY to an existing absolute .pub path")
	}
	// usage is itself an authenticated API request; no identity output needed.
	out, err := t.control(ctx, "account", "usage")
	if err != nil {
		return fmt.Errorf("check local Colab authentication with 'colab usage': %w", err)
	}
	m := balanceLine.FindStringSubmatch(out)
	if m == nil {
		return errors.New("cannot verify Colab compute-unit balance")
	}
	if v, err := strconv.ParseFloat(m[1], 64); err != nil || v <= 0 {
		return errors.New("Colab requires a positive compute-unit balance")
	}
	return nil
}

var sessionRow = regexp.MustCompile(`^\[([^]]+)\] ([^ ]+) \| Hardware: .+ \| Shape: .+ \| Variant: .+$`)
var prunedRow = regexp.MustCompile(`^\[colab\] Pruned [0-9]+ stale local session\(s\)\.$`)

// sessions includes every assignment on the account. "?" means no binding
// in this lease's store, not an available runtime.
func (t *transport) sessions(ctx context.Context, name string) (map[string]string, error) {
	// The CLI chmods and refreshes its store on read.
	info, err := os.Lstat(t.config(name))
	if err == nil && (!info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("unsafe Colab session file")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	// Colab refreshes and prunes its store even for read-only inventory.
	// Never give that operation the only copy of the lease binding.
	snapshot, err := os.CreateTemp(t.dir, "inventory-*.json")
	if err != nil {
		return nil, err
	}
	defer os.Remove(snapshot.Name())
	if info != nil {
		data, readErr := os.ReadFile(t.config(name))
		if readErr != nil {
			snapshot.Close()
			return nil, readErr
		}
		if _, err = snapshot.Write(data); err != nil {
			snapshot.Close()
			return nil, err
		}
	}
	if err = snapshot.Close(); err != nil {
		return nil, err
	}
	inventory := strings.TrimSuffix(filepath.Base(snapshot.Name()), ".json")
	out, err := t.control(ctx, inventory, "sessions")
	if err != nil {
		return nil, err
	}
	rows := map[string]string{}
	empty := false
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if line == "" || prunedRow.MatchString(line) {
			continue
		}
		if line == "[colab] No active sessions found on server." {
			empty = true
			continue
		}
		m := sessionRow.FindStringSubmatch(line)
		if m == nil || rows[m[2]] != "" {
			return nil, errors.New("unexpected colab sessions output")
		}
		rows[m[2]] = m[1]
	}
	if empty != (len(rows) == 0) {
		return nil, errors.New("inconclusive Colab assignment list")
	}
	if empty {
		// With an empty store, 0.8.1 can turn an auth failure into an empty
		// listing. Require authenticated usage too, even after balance depletion.
		usage, err := t.control(ctx, inventory, "usage")
		if err != nil {
			return nil, err
		}
		if !strings.HasSuffix(strings.TrimSpace(usage), "\nActive assignments: 0") {
			return nil, errors.New("could not confirm empty Colab assignment list")
		}
	}
	return rows, nil
}

func (t *transport) create(ctx context.Context, name, gpu string) (string, error) {
	if !sessionIDPattern.MatchString(name) {
		return "", errors.New("invalid Colab session name")
	}
	path := t.config(name)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", fmt.Errorf("reserve new Colab session: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	before, err := t.sessions(ctx, name)
	if err != nil {
		_ = os.Remove(path)
		return "", err
	}
	args := []string{"new", "-s", name}
	if gpu != "" {
		args = append(args, "--gpu", gpu)
	}
	_, createErr := t.control(ctx, name, args...)
	// "new" prints only READY. Recover the exact allocation even if canceled
	// after the CLI saved it, so the caller can still perform cleanup.
	var store map[string]struct{ Name, Endpoint string }
	data, err := os.ReadFile(path)
	if err == nil && json.Unmarshal(data, &store) == nil && len(store) == 1 {
		s := store[name]
		if s.Name == name && sessionIDPattern.MatchString(s.Endpoint) && before[s.Endpoint] == "" {
			return s.Endpoint, nil
		}
	}
	if createErr == nil {
		createErr = errors.New("could not identify a fresh Colab endpoint")
	}
	return "", fmt.Errorf("%w; check 'colab --config %q sessions' before retrying", createErr, path)
}

func (t *transport) exists(ctx context.Context, name, endpoint string) (bool, error) {
	if !sessionIDPattern.MatchString(name) || !sessionIDPattern.MatchString(endpoint) {
		return false, errors.New("invalid Colab session binding")
	}
	rows, err := t.sessions(ctx, name)
	if err != nil {
		return false, err
	}
	for ep, alias := range rows {
		if (alias == name && ep != endpoint) || (ep == endpoint && alias != name) || (alias == endpoint && ep != endpoint) {
			return false, errors.New("Colab session binding changed")
		}
	}
	return rows[endpoint] == name, nil
}

func (t *transport) stop(ctx context.Context, name, endpoint string) error {
	active, err := t.exists(ctx, name, endpoint)
	if err != nil {
		return err
	}
	receipt := t.config(name) + ".stopped"
	data, readErr := os.ReadFile(receipt)
	switch {
	case readErr == nil:
		if string(data) != endpoint {
			return errors.New("Colab stop receipt does not match endpoint")
		}
	case !errors.Is(readErr, os.ErrNotExist):
		return readErr
	default:
		if !active {
			return errors.New("Colab assignment not visible before stop; verify the original Google account and runtime manually")
		}
		if _, err := t.control(ctx, name, "stop", "-s", endpoint); err != nil {
			return err
		}
		if err := os.WriteFile(receipt, []byte(endpoint), 0600); err != nil {
			return fmt.Errorf("Colab stop acknowledged but receipt unavailable: %w", err)
		}
		active, err = t.exists(ctx, name, endpoint)
		if err != nil {
			return err
		}
	}
	if active {
		return errors.New("Colab endpoint still active after stop")
	}
	if err := os.Remove(t.config(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Remove(receipt)
}

func (t *transport) requireActive(ctx context.Context, name, endpoint string) error {
	active, err := t.exists(ctx, name, endpoint)
	if err != nil {
		return err
	}
	if !active {
		return errors.New("Colab session is not active")
	}
	return nil
}

func (t *transport) upload(ctx context.Context, name, endpoint, local, remote string) error {
	if err := t.requireActive(ctx, name, endpoint); err != nil {
		return err
	}
	path, err := filepath.Abs(local)
	if err != nil {
		return err
	}
	if _, err = t.control(ctx, name, "upload", "-s", name, "--", path, remote); err != nil {
		return fmt.Errorf("Colab workspace upload failed; check runtime availability and archive size, or use --no-sync: %w", err)
	}
	return nil
}

func (t *transport) exec(ctx context.Context, name, endpoint string, argv []string, stdout, stderr io.Writer) (int, error) {
	if len(argv) == 0 || argv[0] == "" {
		return 1, errors.New("missing Colab command")
	}
	if err := t.requireActive(ctx, name, endpoint); err != nil {
		return 1, err
	}
	// A single argument is interpreted as a shell line by colab ssh.
	if len(argv) == 1 {
		argv = []string{"env", "--", argv[0]}
	}
	if t.identity == "" {
		return 1, errors.New("Colab identity not verified")
	}
	cmd := t.command(ctx, name, append([]string{"ssh", "-s", name, "--identity", t.identity, "--"}, argv...)...)
	result, err := core.RuntimeForProviderOperation(stderr).Exec.Run(ctx, core.LocalCommandRequest{
		Name: cmd.Path, Args: cmd.Args[1:], Env: cmd.Env, Dir: cmd.Dir, Stdout: stdout, Stderr: stderr,
		DisableOutputCapture: true, CancelGracePeriod: 2 * time.Second,
		RequireProcessGroupJoin: runtime.GOOS == "linux" || runtime.GOOS == "darwin",
	})
	if ctx.Err() != nil {
		return 1, ctx.Err()
	}
	if err != nil && !core.IsPlainLocalCommandExit(result, err) {
		return 1, err
	}
	return result.ExitCode, nil
}
