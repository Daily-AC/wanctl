package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/catalog"
	"wanctl/internal/client"
	"wanctl/internal/config"
	"wanctl/internal/relayhttp"
	"wanctl/internal/script"
)

// withHelp points a FlagSet's -h at its catalog entry (falling back to the parent
// command for nested subcommands like "docs ls").
func withHelp(fs *flag.FlagSet) *flag.FlagSet {
	name := fs.Name()
	c, ok := catalog.Lookup(name)
	if !ok {
		if i := strings.Index(name, " "); i > 0 {
			c, ok = catalog.Lookup(name[:i])
		}
	}
	if !ok {
		return fs
	}
	fs.Usage = func() { fmt.Fprint(fs.Output(), catalog.Entry(c)) }
	return fs
}

func exitFlagSet(name string) *flag.FlagSet { return withHelp(flag.NewFlagSet(name, flag.ExitOnError)) }
func contFlagSet(name string) *flag.FlagSet {
	return withHelp(flag.NewFlagSet(name, flag.ContinueOnError))
}

func quietFlagSet(name string) *flag.FlagSet {
	fs := contFlagSet(name)
	fs.SetOutput(io.Discard)
	return fs
}

// isHelpFlag reports whether arg asks for help. Bare "help" is excluded so
// `wanctl exec help` stays a remote command.
func isHelpFlag(arg string) bool {
	return arg == "-h" || arg == "-help" || arg == "--help"
}

// parseAroundPositionals parses flags interleaved with positional arguments,
// working around Go's flag package stopping at the first non-flag token.
func parseAroundPositionals(fs *flag.FlagSet, args []string) []string {
	var positional []string
	for {
		fs.Parse(args)
		if fs.NArg() == 0 {
			return positional
		}
		positional = append(positional, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func dispatchSubcmd(args []string, help string, onEmpty func() error, routes map[string]func([]string) error) error {
	if len(args) == 0 {
		if onEmpty != nil {
			return onEmpty()
		}
		fmt.Println(help)
		return nil
	}
	if isHelpFlag(args[0]) || args[0] == "help" {
		fmt.Println(help)
		return nil
	}
	fn, ok := routes[args[0]]
	if !ok {
		return fmt.Errorf("unknown subcommand %q\n%s", args[0], help)
	}
	return fn(args[1:])
}

func settingValue(key string) string {
	v, _ := config.Setting(key)
	return v
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

type relayHTTPError struct {
	StatusCode int
	Status     string
	Body       string
}

func (e *relayHTTPError) Error() string {
	if e.Body == "" {
		return e.Status
	}
	return e.Status + ": " + e.Body
}

func isRelayError(err error, status int, body string) bool {
	var httpErr *relayHTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == status && httpErr.Body == body
}

func relayBase() (string, error) {
	relay, err := config.Relay()
	if err != nil {
		return "", err
	}
	return strings.TrimRight(relay, "/"), nil
}

func relayToken() (string, error) {
	t := config.EnvOr("WANCTL_TOKEN", config.StoredToken())
	if t == "" {
		return "", fmt.Errorf("没有可用 token；先运行 `wanctl login` 完成登录授权")
	}
	return t, nil
}

func relayJSON(ctx context.Context, method, path string, auth func(*http.Request), timeout time.Duration, body, out any) error {
	base, err := relayBase()
	if err != nil {
		return err
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != nil {
		auth(req)
	}
	resp, err := (&http.Client{Transport: relayhttp.Shared(), Timeout: timeout}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return &relayHTTPError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       strings.TrimSpace(string(raw)),
		}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func userRequest(ctx context.Context, method, path string, body, out any) error {
	tok, err := relayToken()
	if err != nil {
		return err
	}
	return relayJSON(ctx, method, path, func(r *http.Request) { admission.SetBearer(r, tok) }, 30*time.Second, body, out)
}

func relayGET(ctx context.Context, path string, out any) error {
	return relayJSON(ctx, http.MethodGet, path, nil, 30*time.Second, nil, out)
}

func relayPOST(ctx context.Context, path string, body any) error {
	return userRequest(ctx, http.MethodPost, path, body, nil)
}

func withClient(fn func(*client.Client) error) error {
	c, err := client.New()
	if err != nil {
		return err
	}
	return fn(c)
}

func withDeviceOut(f *os.File, fn func(io.Writer) error) error {
	w, flush := deviceOutput(f)
	defer flush()
	return fn(w)
}

func bindTargetWorkspace(fs *flag.FlagSet) (target, workspace *string) {
	return fs.String("target", "", "device ID or unique name (NS/DEV or DEV)"), workspaceFlag(fs)
}

func resolveWorkspaceClient(target, workspace string) (*client.Client, client.WorkspaceRef, error) {
	ref, err := workspaceRoute(target, workspace)
	if err != nil {
		return nil, client.WorkspaceRef{}, err
	}
	c, err := client.New()
	if err != nil {
		return nil, client.WorkspaceRef{}, err
	}
	return c, ref, nil
}

// encodeScript resolves the interpreter for path and wraps data into a shell-safe command.
func encodeScript(path, interpFlag string, data []byte) (string, script.Interp, error) {
	var in script.Interp
	var err error
	if interpFlag != "" {
		in, err = script.ParseInterp(interpFlag)
	} else {
		in, err = script.ForPath(path)
	}
	if err != nil {
		return "", "", err
	}
	cmd, err := script.Command(in, data)
	return cmd, in, err
}

func resolvedSelfPath() (string, error) {
	self, err := selfPath()
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(self); err == nil {
		return real, nil
	}
	return self, nil
}

func openAgentLog() (*os.File, string, error) {
	logPath, err := config.LogPath()
	if err != nil {
		return nil, "", err
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("open log: %w", err)
	}
	return f, logPath, nil
}

func installBinary(tmp, dst string) error {
	if err := os.Chmod(tmp, 0o755); err != nil {
		return fmt.Errorf("chmod new binary: %w", err)
	}
	if err := replaceBinary(tmp, dst); err != nil {
		return fmt.Errorf("replace binary at %s: %w", dst, err)
	}
	return nil
}
