package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

// The fleet: several ReFlux hosts driven from one machine.
//
//	~/.config/reflux/fleet.json (0600, no secrets)
//	  {"default":"edge","hosts":[{"name":"edge","ssh":"ru-vps",
//	   "sudo_user":"reflux","bin":"/home/reflux/.local/bin/reflux",
//	   "home":"/home/reflux/reflux","role":"primary"}, ...]}
//
// A host is selected with --host, REFLUX_HOST or the config's default;
// --local ignores the fleet and --all polls every host. Only a whitelist of
// commands is delegated, with their arguments checked locally first: the
// ssh command line carries client names, numbers and enums only, never URLs
// or secrets. Everything else runs locally and says which ssh command to
// use instead.

const (
	fleetLocalLabel  = "local"
	fleetDefaultUser = "reflux"
	fleetDefaultBin  = "/home/reflux/.local/bin/reflux"
	fleetDefaultHome = "/home/reflux/reflux"
)

var (
	fleetSSHRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.:@-]*$`)
	fleetUserRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]*$`)
	fleetPathRe  = regexp.MustCompile(`^/[A-Za-z0-9_./@+-]+$`)
	fleetWorldRe = regexp.MustCompile(`^world-[0-9]+\.conf$`)
)

// fleetHost is one host in fleet.json. The optional fields fall back to
// the values of the ReFlux installation the plan names.
type fleetHost struct {
	Name     string `json:"name"`
	SSH      string `json:"ssh"`
	SudoUser string `json:"sudo_user,omitempty"`
	Bin      string `json:"bin,omitempty"`
	Home     string `json:"home,omitempty"`
	Role     string `json:"role,omitempty"`
}

// fleetConfig is fleet.json.
type fleetConfig struct {
	Default string      `json:"default,omitempty"`
	Hosts   []fleetHost `json:"hosts"`
}

func (h *fleetHost) applyDefaults() {
	if h.SudoUser == "" {
		h.SudoUser = fleetDefaultUser
	}
	if h.Bin == "" {
		h.Bin = fleetDefaultBin
	}
	if h.Home == "" {
		h.Home = fleetDefaultHome
	}
}

func (c *fleetConfig) normalize() error {
	if len(c.Hosts) == 0 {
		return errors.New("no hosts")
	}
	seen := map[string]bool{}
	for i := range c.Hosts {
		h := &c.Hosts[i]
		h.Name = strings.TrimSpace(h.Name)
		h.SSH = strings.TrimSpace(h.SSH)
		h.SudoUser = strings.TrimSpace(h.SudoUser)
		h.Bin = strings.TrimSpace(h.Bin)
		h.Home = strings.TrimSpace(h.Home)
		h.Role = strings.TrimSpace(h.Role)
		if !nameRe.MatchString(h.Name) {
			return fmt.Errorf("host %q: use 1-32 lowercase letters, digits and dashes", h.Name)
		}
		if seen[h.Name] {
			return fmt.Errorf("host %q is listed twice", h.Name)
		}
		seen[h.Name] = true
		if !fleetSSHRe.MatchString(h.SSH) {
			return fmt.Errorf("host %q: ssh must be an ssh host or alias, not %q", h.Name, h.SSH)
		}
		h.applyDefaults()
		if !fleetUserRe.MatchString(h.SudoUser) {
			return fmt.Errorf("host %q: bad sudo_user %q", h.Name, h.SudoUser)
		}
		if !fleetPathRe.MatchString(h.Bin) {
			return fmt.Errorf("host %q: bin must be an absolute path, not %q", h.Name, h.Bin)
		}
		if !fleetPathRe.MatchString(h.Home) {
			return fmt.Errorf("host %q: home must be an absolute path, not %q", h.Name, h.Home)
		}
		if strings.ContainsAny(h.Role, "\r\n\t") {
			return fmt.Errorf("host %q: bad role %q", h.Name, h.Role)
		}
	}
	if c.Default != "" {
		if _, ok := c.host(c.Default); !ok {
			return fmt.Errorf("default host %q is not in hosts", c.Default)
		}
	}
	return nil
}

func (c fleetConfig) host(name string) (fleetHost, bool) {
	for _, h := range c.Hosts {
		if h.Name == name {
			return h, true
		}
	}
	return fleetHost{}, false
}

func (c fleetConfig) hostNames() []string {
	out := make([]string, len(c.Hosts))
	for i, h := range c.Hosts {
		out[i] = h.Name
	}
	return out
}

// fleetPath is fleet.json's path: REFLUX_FLEET, else
// ~/.config/reflux/fleet.json (os.UserConfigDir honours XDG_CONFIG_HOME).
func fleetPath() (string, error) {
	if p := os.Getenv("REFLUX_FLEET"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "reflux", "fleet.json"), nil
}

// loadFleet reads and validates fleet.json. A missing file is reported as
// os.ErrNotExist (wrapped with the path).
func loadFleet() (fleetConfig, string, error) {
	path, err := fleetPath()
	if err != nil {
		return fleetConfig{}, "", err
	}
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fleetConfig{}, path, fmt.Errorf("%s: %w", path, os.ErrNotExist)
		}
		return fleetConfig{}, path, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return fleetConfig{}, path, fmt.Errorf("%s must be 0600 (chmod 600 %s)", path, path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return fleetConfig{}, path, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var cfg fleetConfig
	if err := dec.Decode(&cfg); err != nil {
		return fleetConfig{}, path, fmt.Errorf("%s: %w", path, err)
	}
	if dec.More() {
		return fleetConfig{}, path, fmt.Errorf("%s: trailing data after the JSON object", path)
	}
	if err := cfg.normalize(); err != nil {
		return fleetConfig{}, path, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, path, nil
}

// fleetFlags are the global flags before the command:
//
//	reflux [--host H | --all | --local] [--json] <command> [args]
type fleetFlags struct {
	host  string
	all   bool
	local bool
	json  bool
}

// takeFleetFlags removes the leading global flags. It stops at the first
// argument that is not one of them: that is the command. Subcommands keep
// their own FlagSets, so a flag after the command never means a global one.
func takeFleetFlags(args []string) (fleetFlags, string, []string, error) {
	var f fleetFlags
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--host":
			if i+1 >= len(args) || args[i+1] == "" {
				return f, "", nil, errors.New("--host needs a host name")
			}
			f.host = args[i+1]
			i++
		case strings.HasPrefix(a, "--host="):
			f.host = strings.TrimPrefix(a, "--host=")
			if f.host == "" {
				return f, "", nil, errors.New("--host needs a host name")
			}
		case a == "--all":
			f.all = true
		case a == "--local":
			f.local = true
		case a == "--json":
			f.json = true
		default:
			if err := f.validate(); err != nil {
				return f, "", nil, err
			}
			return f, a, args[i+1:], nil
		}
	}
	if err := f.validate(); err != nil {
		return f, "", nil, err
	}
	return f, "", nil, nil
}

func (f fleetFlags) validate() error {
	if f.host != "" && f.all {
		return errors.New("--host and --all cannot be used together")
	}
	if f.local && (f.host != "" || f.all) {
		return errors.New("--local cannot be combined with --host or --all")
	}
	return nil
}

const (
	targetLocal = iota
	targetHost
	targetAll
)

type fleetTarget struct {
	mode int
	host fleetHost
	name string
	cfg  fleetConfig
	path string
}

// resolveFleetTarget picks where the command runs: --local stays here;
// --all and a named host read fleet.json; otherwise REFLUX_HOST, then the
// config's default host, else this machine. A missing fleet.json means
// local unless a host was asked for.
func resolveFleetTarget(f fleetFlags) (fleetTarget, error) {
	if f.local {
		return fleetTarget{mode: targetLocal, name: fleetLocalLabel}, nil
	}
	load := func(wanted string) (fleetTarget, error) {
		cfg, path, err := loadFleet()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if wanted != "" {
					return fleetTarget{}, fmt.Errorf("host %q: no fleet config at %s (set REFLUX_FLEET or create it)", wanted, path)
				}
				return fleetTarget{}, err
			}
			return fleetTarget{}, err
		}
		t := fleetTarget{cfg: cfg, path: path}
		if f.all {
			t.mode = targetAll
			return t, nil
		}
		if wanted == "" {
			wanted = cfg.Default
		}
		if wanted == "" {
			return fleetTarget{mode: targetLocal, name: fleetLocalLabel}, nil
		}
		h, ok := cfg.host(wanted)
		if !ok {
			return fleetTarget{}, fmt.Errorf("host %q is not in %s (hosts: %s)", wanted, path, strings.Join(cfg.hostNames(), ", "))
		}
		t.mode = targetHost
		t.host = h
		t.name = h.Name
		return t, nil
	}
	if f.all {
		return load("")
	}
	wanted := f.host
	if wanted == "" {
		wanted = os.Getenv("REFLUX_HOST")
	}
	if wanted != "" {
		return load(wanted)
	}
	// No explicit host: use the config's default when there is a config.
	cfg, path, err := loadFleet()
	if errors.Is(err, os.ErrNotExist) {
		return fleetTarget{mode: targetLocal, name: fleetLocalLabel}, nil
	}
	if err != nil {
		return fleetTarget{}, err
	}
	if cfg.Default == "" {
		return fleetTarget{mode: targetLocal, name: fleetLocalLabel}, nil
	}
	h, ok := cfg.host(cfg.Default)
	if !ok { // normalize checks this already
		return fleetTarget{}, fmt.Errorf("%s: default host %q is not in hosts", path, cfg.Default)
	}
	return fleetTarget{mode: targetHost, host: h, name: h.Name, cfg: cfg, path: path}, nil
}

// runFleetSSH runs ssh for fleet commands; tests replace it.
var runFleetSSH = func(stdout, stderr io.Writer, args ...string) error {
	cmd := exec.Command("ssh", args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	return cmd.Run()
}

// fleetStderr receives ssh's own error output. JSON output never goes
// there, so the JSON on stdout stays parseable.
var fleetStderr io.Writer = os.Stderr

// shellQuote single-quotes s for the remote shell: every ' becomes '\”.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// fleetSSHArgs builds the ssh invocation:
//
//	ssh -o BatchMode=yes -o ConnectTimeout=8 -o StrictHostKeyChecking=yes --
//	    <ssh> sudo -n -u <sudo_user> env REFLUX_HOME=<home> <bin> <cmd> '<arg>'...
//
// Host fields are validated by loadFleet (no whitespace or shell
// metacharacters); the command is from the whitelist and every argument is
// single-quoted, so nothing in an argument can reach the remote shell.
func fleetSSHArgs(h fleetHost, cmd string, args []string) []string {
	out := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=8",
		"-o", "StrictHostKeyChecking=yes",
		"--", h.SSH,
		"sudo", "-n", "-u", h.SudoUser,
		"env", "REFLUX_HOME=" + h.Home,
		h.Bin, cmd,
	}
	for _, a := range args {
		out = append(out, shellQuote(a))
	}
	return out
}

// fleetSSHCommandLine renders the ssh command for a local-only refusal: a
// hint how to run the command on the host by hand. The arguments are left
// out on purpose: they may be URLs or secrets.
func fleetSSHCommandLine(h fleetHost, cmd string) string {
	return "ssh " + strings.Join(fleetSSHArgs(h, cmd, nil), " ")
}

var jsonCommand = map[string]bool{
	"list": true, "status": true, "doctor": true, "version": true, "hosts": true,
}

var pollCommands = map[string]bool{
	"list": true, "status": true, "doctor": true, "version": true,
}

// knownCommands are all commands the CLI knows; anything else is an
// unknown command rather than a local-only one.
var knownCommands = map[string]bool{
	"add": true, "list": true, "show": true, "revoke": true, "rename": true,
	"pause": true, "resume": true, "expire": true, "apply": true, "update": true,
	"status": true, "restart": true, "logs": true, "client-logs": true, "debug": true,
	"setup": true, "requests": true, "invite": true, "docs": true, "mailru": true,
	"pool": true, "cups": true, "telemost": true, "vkteams": true, "jitsi": true, "board": true,
	"heal": true, "doctor": true, "speedtest": true, "gateway": true, "bot": true,
	"web": true, "backup": true, "restore": true, "version": true, "hosts": true,
}

// delegateCheck decides whether a command may be delegated to a host. It
// returns localOnly for forms that exist only locally (so the caller gives
// the ssh hint), and an argument error for a delegated form with bad
// arguments. Argument values are therefore checked before anything is
// launched: only client names, positive numbers and closed enums pass.
func delegateCheck(cmd string, args []string) (localOnly bool, err error) {
	switch cmd {
	case "list", "status", "doctor", "version":
		return false, validateDelegated(cmd, args)
	case "pause", "resume", "expire", "rename", "restart", "heal", "apply", "update", "gateway", "debug":
		return false, validateDelegated(cmd, args)
	case "cups":
		if len(args) == 0 {
			return true, nil
		}
		return false, validateDelegated(cmd, args)
	case "telemost":
		if len(args) > 0 && args[0] == "vp8" {
			return false, validateDelegated(cmd, args)
		}
		return true, nil
	case "docs":
		if len(args) > 0 && (args[0] == "remove" || (len(args) > 1 && args[1] == "remove")) {
			return false, validateDelegated(cmd, args)
		}
		return true, nil
	}
	// Every other known command exists only on the local machine.
	return true, nil
}

func validateDelegated(cmd string, args []string) error {
	switch cmd {
	case "list", "status", "doctor", "version":
		if len(args) != 0 {
			return fmt.Errorf("%s takes no arguments; global flags go before the command: reflux [--host H | --all | --local] [--json] %s",
				cmd, cmd)
		}
		return nil
	case "pause", "resume":
		if len(args) != 1 {
			return fmt.Errorf("usage: reflux %s <name>", cmd)
		}
		return validName(args[0])
	case "expire":
		if len(args) != 2 {
			return errors.New("usage: reflux expire <name> <never|2026-12-31|30d|2w|12h>")
		}
		if err := validName(args[0]); err != nil {
			return err
		}
		_, err := parseExpiry(args[1], time.Now())
		return err
	case "rename":
		if len(args) != 2 {
			return errors.New("usage: reflux rename <name> <new-name>")
		}
		if err := validName(args[0]); err != nil {
			return err
		}
		return validName(args[1])
	case "restart":
		if len(args) > 1 {
			return errors.New("usage: reflux restart [<name>]")
		}
		if len(args) == 1 {
			return validName(args[0])
		}
		return nil
	case "heal", "update":
		if len(args) != 0 {
			return fmt.Errorf("usage: reflux %s", cmd)
		}
		return nil
	case "apply":
		if len(args) == 0 || (len(args) == 1 && args[0] == "--dry-run") {
			return nil
		}
		return errors.New("usage: reflux apply [--dry-run]")
	case "gateway":
		switch {
		case len(args) == 0:
			return nil
		case len(args) == 1:
			if args[0] == "auto" || fleetWorldRe.MatchString(args[0]) {
				return nil
			}
			return errors.New("gateway: use auto or world-N.conf")
		case len(args) == 2 && args[0] == "russia":
			for _, m := range russiaModes {
				if args[1] == m {
					return nil
				}
			}
			return fmt.Errorf("gateway russia: use %s", strings.Join(russiaModes, ", "))
		case len(args) == 2 && args[0] == "carrier":
			if args[1] == "direct" || args[1] == "tunnel" {
				return nil
			}
			return errors.New("gateway carrier: use direct or tunnel")
		}
		return errors.New("usage: reflux gateway [world-N.conf|auto | russia <fallback|tunnel|direct> | carrier <direct|tunnel>]")
	case "debug":
		switch len(args) {
		case 0:
			return nil
		case 1:
			return validName(args[0])
		case 2:
			if err := validName(args[0]); err != nil {
				return err
			}
			n, err := strconv.Atoi(args[1])
			if err != nil || n < 0 || n > 3 {
				return fmt.Errorf("debug: the level is 0 to 3, not %q", args[1])
			}
			return nil
		}
		return errors.New("usage: reflux debug [<name> [0-3]]")
	case "cups":
		if len(args) == 1 && (args[0] == "on" || args[0] == "off") {
			return nil
		}
		if len(args) == 2 && (args[0] == "add" || args[0] == "remove") {
			return validName(args[1])
		}
		return errors.New("usage: reflux cups [on | off | add <name> | remove <name>]")
	case "telemost":
		if len(args) != 3 || args[0] != "vp8" {
			return errors.New("usage: reflux telemost vp8 <client> [kf|frame|auto]")
		}
		if err := validName(args[1]); err != nil {
			return err
		}
		switch strings.ToLower(args[2]) {
		case "kf", "frame", "auto":
			return nil
		}
		return errors.New("usage: reflux telemost vp8 <client> [kf|frame|auto]")
	case "docs":
		var name, num string
		switch {
		case len(args) == 3 && args[0] == "remove":
			name, num = args[1], args[2]
		case len(args) == 3 && args[1] == "remove":
			name, num = args[0], args[2]
		default:
			return errors.New("usage: reflux docs <name> remove <n>")
		}
		if err := validName(name); err != nil {
			return err
		}
		n, err := strconv.Atoi(num)
		if err != nil || n < 1 {
			return fmt.Errorf("docs remove: bad document number %q", num)
		}
		return nil
	}
	return fmt.Errorf("command %q is not delegated", cmd)
}

// delegatedArgs puts a delegated command's arguments in the form the
// remote CLI expects: both "docs remove <name> <n>" and the local
// "docs <name> remove <n>" go over the wire as the local order.
func delegatedArgs(cmd string, args []string) []string {
	if cmd == "docs" && len(args) == 3 && args[0] == "remove" {
		return []string{args[1], "remove", args[2]}
	}
	return append([]string(nil), args...)
}

// localOnlyError refuses a command that cannot run on a fleet host and
// prints how to run it there over ssh by hand (without its arguments, which
// may hold URLs or secrets).
func localOnlyError(h fleetHost, cmd string) error {
	return fmt.Errorf("reflux %s is not delegated to fleet hosts: run it on this machine, or on %s over ssh: %s <arguments>",
		cmd, h.Name, fleetSSHCommandLine(h, cmd))
}

// runFleet handles a command once a host or --all was selected.
func runFleet(t fleetTarget, cmd string, rest []string, wantJSON bool, stdout io.Writer) error {
	if !knownCommands[cmd] {
		return fmt.Errorf("unknown command %q (see reflux --help)", cmd)
	}
	localOnly, err := delegateCheck(cmd, rest)
	if localOnly {
		if t.mode == targetHost {
			return localOnlyError(t.host, cmd)
		}
		return fmt.Errorf("reflux %s runs only on this machine, not on fleet hosts", cmd)
	}
	if err != nil {
		return err
	}
	args := delegatedArgs(cmd, rest)
	if t.mode == targetAll {
		if !pollCommands[cmd] {
			return fmt.Errorf("--all is only for list, status, doctor and version (not %s)", cmd)
		}
		if wantJSON {
			return runAllJSON(t.cfg, cmd, stdout)
		}
		return runAllText(t.cfg, cmd, args, stdout)
	}
	if wantJSON {
		if !pollCommands[cmd] {
			return fmt.Errorf("%s does not support --json", cmd)
		}
		return runHostJSON(t.host, cmd, stdout)
	}
	return runFleetSSH(stdout, fleetStderr, fleetSSHArgs(t.host, cmd, args)...)
}

// captureFleetCommand runs ssh and returns what it printed.
func captureFleetCommand(h fleetHost, cmd string, args []string) (stdout, stderr []byte, err error) {
	var out, errb bytes.Buffer
	err = runFleetSSH(&out, &errb, fleetSSHArgs(h, cmd, args)...)
	return out.Bytes(), errb.Bytes(), err
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// looksLikeOldBinary says a remote stderr line is an old reflux refusing the
// command or flags the fleet passes, rather than a remote command failing
// for another reason (sudo without NOPASSWD, wrong permissions, ...).
func looksLikeOldBinary(detail string) bool {
	d := strings.ToLower(detail)
	for _, s := range []string{
		"unknown command", "flag provided but not defined", "no such flag", "usage: reflux",
	} {
		if strings.Contains(d, s) {
			return true
		}
	}
	return false
}

// classifyRemoteFailure turns a failed remote run into a useful error: the
// remote stderr keeps its own words (sudo failing, no permission on
// REFLUX_HOME or bin, an ssh failure), and "update reflux on the host" is
// kept for an old binary that takes no JSON or fails with an unknown
// command/flag, and for a silent failure with no stderr at all.
func classifyRemoteFailure(stderr []byte, err error, hadOutput bool) error {
	detail := firstLine(strings.TrimSpace(string(stderr)))
	if detail != "" {
		if looksLikeOldBinary(detail) {
			return errors.New("update reflux on the host")
		}
		return errors.New(detail)
	}
	// No stderr: an old binary that printed text instead of JSON or failed
	// with an unknown flag, or a silent failure.
	return errors.New("update reflux on the host")
}

// probeHostVersion asks one host for its version JSON (`version --json`).
func probeHostVersion(h fleetHost) (jsonVersion, error) {
	out, errb, err := captureFleetCommand(h, "version", []string{"--json"})
	raw := bytes.TrimSpace(out)
	if len(raw) > 0 {
		var v jsonVersion
		if json.Unmarshal(raw, &v) == nil && v.JSON == 1 && v.Version != "" {
			return v, nil
		}
	}
	return jsonVersion{}, classifyRemoteFailure(errb, err, len(raw) > 0)
}

// queryFleetJSON polls every host in parallel with a JSON command.
type remoteResult struct {
	host   fleetHost
	out    []byte
	stderr []byte
	err    error
}

func queryFleetJSON(cfg fleetConfig, cmd string, args []string) []remoteResult {
	results := make([]remoteResult, len(cfg.Hosts))
	var wg sync.WaitGroup
	for i, h := range cfg.Hosts {
		wg.Add(1)
		go func(i int, h fleetHost) {
			defer wg.Done()
			callArgs := append(append([]string(nil), args...), "--json")
			out, errb, err := captureFleetCommand(h, cmd, callArgs)
			results[i] = remoteResult{host: h, out: out, stderr: errb, err: err}
		}(i, h)
	}
	wg.Wait()
	return results
}

// runAllText polls every host in parallel and prints each one's output.
func runAllText(cfg fleetConfig, cmd string, args []string, stdout io.Writer) error {
	results := make([]remoteResult, len(cfg.Hosts))
	var wg sync.WaitGroup
	for i, h := range cfg.Hosts {
		wg.Add(1)
		go func(i int, h fleetHost) {
			defer wg.Done()
			out, errb, err := captureFleetCommand(h, cmd, args)
			results[i] = remoteResult{host: h, out: out, stderr: errb, err: err}
		}(i, h)
	}
	wg.Wait()
	var firstErr error
	for _, r := range results {
		fmt.Fprintf(stdout, "== %s ==\n", r.host.Name)
		if len(r.out) > 0 {
			_, _ = stdout.Write(r.out)
			if r.out[len(r.out)-1] != '\n' {
				fmt.Fprintln(stdout)
			}
		}
		if len(r.stderr) > 0 {
			_, _ = stdout.Write(r.stderr)
			if r.stderr[len(r.stderr)-1] != '\n' {
				fmt.Fprintln(stdout)
			}
		}
		if r.err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", r.host.Name, r.err)
		}
	}
	return firstErr
}

// jsonHostInfo is one host in `hosts` and in `--all ... version --json`.
type jsonHostInfo struct {
	Host     string `json:"host"`
	SSH      string `json:"ssh,omitempty"`
	Role     string `json:"role,omitempty"`
	Default  bool   `json:"default,omitempty"`
	SudoUser string `json:"sudo_user,omitempty"`
	Bin      string `json:"bin,omitempty"`
	Home     string `json:"home,omitempty"`
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
	Version  string `json:"version,omitempty"`
	Commit   string `json:"commit,omitempty"`
}

type jsonHosts struct {
	Hosts []jsonHostInfo `json:"hosts"`
}

type hostProbe struct {
	host fleetHost
	ver  jsonVersion
	err  error
}

func probeFleetHosts(cfg fleetConfig) []hostProbe {
	probes := make([]hostProbe, len(cfg.Hosts))
	var wg sync.WaitGroup
	for i, h := range cfg.Hosts {
		wg.Add(1)
		go func(i int, h fleetHost) {
			defer wg.Done()
			ver, err := probeHostVersion(h)
			probes[i] = hostProbe{host: h, ver: ver, err: err}
		}(i, h)
	}
	wg.Wait()
	return probes
}

// cmdFleetHosts lists the fleet config and asks every host for its
// version in parallel. An old binary that lacks `version --json` reads as
// "update reflux on the host".
func cmdFleetHosts(jsonOut bool, stdout io.Writer) error {
	cfg, path, err := loadFleet()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no fleet config at %s (create it with 0600 permissions)", path)
		}
		return err
	}
	probes := probeFleetHosts(cfg)
	infos := make([]jsonHostInfo, 0, len(probes))
	anyFailed := false
	for _, p := range probes {
		h := p.host
		info := jsonHostInfo{
			Host:     h.Name,
			SSH:      h.SSH,
			Role:     h.Role,
			Default:  cfg.Default == h.Name,
			SudoUser: h.SudoUser,
			Bin:      h.Bin,
			Home:     h.Home,
			OK:       p.err == nil,
		}
		if p.err != nil {
			anyFailed = true
			info.Error = p.err.Error()
		} else {
			info.Version, info.Commit = p.ver.Version, p.ver.Commit
		}
		infos = append(infos, info)
	}
	if jsonOut {
		if err := emitJSON(stdout, jsonHosts{Hosts: infos}); err != nil {
			return err
		}
		if anyFailed {
			return errors.New("one or more hosts failed")
		}
		return nil
	}
	lines := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(lines, "HOST\tSSH\tROLE\tVERSION")
	for _, info := range infos {
		name := info.Host
		if info.Default {
			name += "*"
		}
		ver := versionLabel(info.Version, info.Commit)
		if !info.OK {
			ver = info.Error
		}
		fmt.Fprintf(lines, "%s\t%s\t%s\t%s\n", name, info.SSH, info.Role, ver)
	}
	if err := lines.Flush(); err != nil {
		return err
	}
	if anyFailed {
		return errors.New("one or more hosts failed")
	}
	return nil
}

func versionLabel(v, commit string) string {
	switch {
	case v == "":
		return commit
	case commit == "" || v == commit:
		return v
	default:
		return v + " (" + commit + ")"
	}
}
