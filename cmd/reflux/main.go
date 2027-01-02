// Command reflux manages the ReFlux exit nodes on one Docker host: one
// channel (a document, a key and an exit node container) per client, all
// leaving through a shared egress container.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
)

const usage = `reflux — manage ReFlux exit nodes (one per client) on this host.

USAGE
  reflux [--host H | --all | --local] [--json] <command> [args...]
                           global flags go before the command; --json is also
                           accepted after list, status, doctor, version, hosts
  reflux setup [--check]   install this server step by step (safe to run again;
                           --check only says what is missing)
  reflux version           the release, the commit and the images in use
  reflux hosts [--json]    fleet hosts from fleet.json: reachability and the
                           version of reflux on each
  reflux menu              interactive menu (plain reflux on a terminal too)
  reflux add <name> --transport <type> --url <document-url> [--expires <when>] [--note <text>]
  reflux list
  reflux show <name> [--png <file>]
  reflux pause <name>      stop the node, keep the key and the document
  reflux resume <name>
  reflux expire <name> <when>
                           when: never, a date (through that day), 30d, 2w, 12h;
                           heal stops expired nodes
  reflux rename <name> <new-name>
                           the link and the key stay; the node restarts
  reflux docs <name> [add <url|pool> | remove <n>]
                           a client's documents: backups make its node a
                           Session exit (the app imports the new link)
  reflux requests [approve|reject|block|forget <id|@user>] [--expires +30|never]
                           access requests from the client bot
  reflux invite [--expires +30|+90|never] [--note <who>] | list | revoke <code>
                           a one-time client bot link that gives access at once
  reflux pool [add <url>... | check | recheck [<url>...]]
                           prepared documents (docs-pool.txt): free, taken, in
                           quarantine and dead; check finds and replaces dead
                           ones now (the bot does it every 15 minutes), recheck
                           tries dead ones again
  reflux cups [on | off | add <name> | remove <name>]
                           cups.online rooms: the fast channel next to the
                           mail.ru documents (4 rooms a client, made by the
                           egress; the document checks replace closed ones);
                           on/off for every client, add makes new rooms now,
                           remove takes a client's away for good
  reflux mailru [login [<file>] | check]
                           the mail.ru account the nodes sign in with (mail.ru
                           opens documents for a signed-in account only): its
                           state; login takes the cookies of cloud.mail.ru
                           (a file, or pasted) and checks them; check again
  reflux telemost [login | create [<client>]]
                           Yandex Telemost meetings (the fastest carrier,
                           priority 120; joining needs no cookies): status,
                           login saves the Yandex Cookie header from stdin,
                           create makes a meeting for a client or the pool
  reflux telemost vp8 <client> [kf|frame|auto]
                           Telemost VP8 framing: kf is the old keyframe wire
                           format, frame sends inter-frames (needs the new
                           app decoder), auto = role default (kf on an exit)
  reflux vkteams [status [--probe] [<client>] | create [<client>] |
                 renew <client> [<n>]]
                           VK Teams rooms (the vkteams carrier: the tunnel
                           runs inside a call's VP8 video track, guests only):
                           create makes a room for a client or, without a
                           name, for the room pool (vkteams/rooms.json);
                           renew replaces a client's room; status lists the
                           rooms and probes them (--probe). A gone link is
                           replaced by the check itself, a live room rotates
                           at 04:00-05:00
  reflux jitsi [status [--probe] [<client>] | instances [--check] |
               check <url> | create [<client>] | renew <client> [<n>]]
                           Jitsi rooms (the jitsi carrier: the tunnel runs over
                           the room's data channel, guests only): create makes a
                           room on an instance that answers the deep probe, for
                           a client or the room pool (jitsi/rooms.json);
                           instances lists or deep-probes the instances; check
                           probes one room; renew replaces a client's room;
                           status lists the rooms and probes them (--probe). A
                           room whose instance stopped answering is replaced
                           by the check itself
  reflux revoke <name> [--yes]
  reflux apply [--dry-run] render compose.yml and start/stop containers
  reflux update            pull new images, apply, remove old ReFlux images
  reflux restart [name]    recreate egress and all nodes, or one client's node
  reflux heal              recreate nodes stranded by an egress restart
                           (quiet; for cron: * * * * * reflux heal)
  reflux status            egress tunnels, nodes, who is online
  reflux doctor            check the host, egress and every node; says what to fix
  reflux speedtest         download speed through the egress: Russia and the world
  reflux gateway [world-N.conf|auto|russia <fallback|tunnel|direct>]
                           choose the world server, or how Russia leaves
  reflux bot <setup|install|test|run>
                           Telegram bot: alerts when a doctor check changes,
                           /status, /doctor, /pause, /resume, /expire
  reflux web <install|login|run>
                           web panel for the home network (same as the bot)
  reflux logs <name|egress> [--follow]
  reflux client-logs [<name> [last|<file>]]
                           the logs clients sent from the app: who sent any,
                           a client's list, or one printed (last: the newest)
  reflux debug [<name> [0-3]]
                           how much a client's node logs: 1 adds the carriers'
                           per-lane figures (cheap), 2 a line per packet,
                           3 hexdumps; the node is recreated
  reflux backup [list]     back up the data directory now / list the backups
  reflux backup install [--dir <dir>] [--keep <n>]
                           a backup a day (default ~/reflux-backups, 14 kept);
                           backups stay on this server
  reflux board [show <name> | add <name> <hash> | remove <name> <hash> | up <name> <hash> |
                check <name> | report <name> | invite <name> | publish <name> | sync [<name>]]
                           the whiteboard a channel's record is left on: the
                           app reads its config there without a Session, and a
                           record the server signs cannot be forged. The bot
                           keeps the record up to date by itself; sync does it
                           now, publish always makes a new version
  reflux restore <backup> [--yes]
                           put a backup back (the current state is backed up
                           first) and recreate egress and every node

ENVIRONMENT
  REFLUX_HOME          data directory (default: ~/reflux)
  REFLUX_NODE_IMAGE    exit node image (default: ghcr.io/belebob/reflux-node:main,
                       :latest for a release build)
  REFLUX_EGRESS_IMAGE  egress image (default: ghcr.io/belebob/reflux-egress:main,
                       :latest for a release build)
  REFLUX_HOST          run on this host from fleet.json (as --host)
  REFLUX_FLEET         fleet.json path (default: ~/.config/reflux/fleet.json)

FLEET
  ~/.config/reflux/fleet.json (0600, no secrets) names the hosts:
    {"default":"edge","hosts":[
      {"name":"edge","ssh":"ru-vps","sudo_user":"reflux",
       "bin":"/home/reflux/.local/bin/reflux",
       "home":"/home/reflux/reflux","role":"primary"}]}
  With a host selected (--host, REFLUX_HOST or default) reflux runs there over
  ssh as sudo_user with REFLUX_HOME=home: list, status, doctor, version,
  pause, resume, expire, rename, restart, heal, apply, update, gateway,
  debug, cups on|off|add|remove, telemost vp8, docs remove. Other commands
  run locally only and print the ssh command to use by hand. --all polls
  every host (list, status, doctor, version); --local ignores the fleet.
  JSON output: list, status, doctor, version, hosts; --all prints
  {"hosts":[...]}; doctor exits non-zero when a check fails.

Transports: %s. The link and the key printed by add/show give access to
the channel: pass them to its client only.
`

// runDocker runs the docker CLI; tests replace it.
var runDocker = func(stdout io.Writer, args ...string) error {
	cmd := exec.Command("docker", args...)
	cmd.Stdout = stdout
	cmd.Stderr = dockerStderr
	return cmd.Run()
}

// dockerStderr receives docker's error output.
var dockerStderr io.Writer = os.Stderr

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "reflux:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout io.Writer) error {
	// Plain `reflux` on a terminal is the menu; anywhere else (pipes, scripts)
	// it stays the usage text.
	if len(args) == 0 && isCharDevice(stdin) && isCharDevice(stdout) {
		return runMenu(stdin, stdout)
	}
	ff, cmd, rest, err := takeFleetFlags(args)
	if err != nil {
		return err
	}
	if cmd == "" || cmd == "-h" || cmd == "--help" || cmd == "help" {
		fmt.Fprintf(stdout, usage, strings.Join(supportedTransports(), ", "))
		return nil
	}
	if cmd == "--version" {
		return printVersion(stdout)
	}
	// -h/--help is a request for usage only: it must never run the action
	// (least of all update, apply, backup or restore). It is handled here,
	// before the store, locks, ssh or any command's own flags.
	if text, ok := commandUsage[cmd]; ok && wantsHelp(rest) {
		fmt.Fprintln(stdout, strings.TrimRight(text, "\n"))
		return nil
	}
	if cmd == "menu" {
		if ff.json {
			return errors.New("--json is only for list, status, doctor, version and hosts")
		}
		if ff.host != "" || ff.all {
			return errors.New("menu shows the fleet itself; --host and --all are not used with it")
		}
		if len(rest) != 0 {
			return errors.New("usage: reflux menu")
		}
		return runMenu(stdin, stdout)
	}
	wantJSON := ff.json
	if jsonCommand[cmd] && len(rest) > 0 && rest[len(rest)-1] == "--json" {
		wantJSON = true
		rest = rest[:len(rest)-1]
	}
	if ff.json && !jsonCommand[cmd] {
		return errors.New("--json is only for list, status, doctor, version and hosts")
	}
	if cmd == "hosts" {
		if ff.host != "" || ff.all {
			return errors.New("hosts lists every host; --host and --all are not used with it")
		}
		if len(rest) != 0 {
			return errors.New("usage: reflux hosts [--json]")
		}
		return cmdFleetHosts(wantJSON, stdout)
	}
	target, err := resolveFleetTarget(ff)
	if err != nil {
		return err
	}
	if target.mode != targetLocal {
		return runFleet(target, cmd, rest, wantJSON, stdout)
	}
	return runLocal(cmd, rest, wantJSON, stdin, stdout)
}

// wantsHelp reports whether the arguments ask for help (-h, --h, --help or
// Go's single-dash -help), wherever they appear after the command.
func wantsHelp(args []string) bool {
	for _, a := range args {
		switch a {
		case "-h", "--h", "--help", "-help":
			return true
		}
	}
	return false
}

// commandUsage is the usage text of every command, printed for -h/--help
// before anything is read, locked, launched or changed.
var commandUsage = map[string]string{
	"add":         "usage: reflux add <name> [--transport <type>] --url <document-url> [--no-apply] [--expires <when>] [--note <text>]",
	"list":        "usage: reflux list",
	"show":        "usage: reflux show <name> [--png <file>]",
	"pause":       "usage: reflux pause <name>",
	"resume":      "usage: reflux resume <name>",
	"expire":      "usage: reflux expire <name> <never|2026-12-31|30d|2w|12h>",
	"rename":      "usage: reflux rename <name> <new-name>",
	"docs":        "usage: reflux docs <name> [add <url|pool> | remove <n>]",
	"requests":    "usage: reflux requests [approve|reject|block|forget <id|@user>] [--expires +30|never]",
	"invite":      "usage: reflux invite [--expires +30|+90|never] [--note <who>] [--client <name>] | list | revoke <code>",
	"pool":        "usage: reflux pool [add <url>... | check | recheck [<url>...]]",
	"cups":        "usage: reflux cups [on | off | add <name> | remove <name>]",
	"mailru":      "usage: reflux mailru [status | login [file] | check]",
	"telemost":    "usage: reflux telemost [status | login | create [--no-apply] [<client>] | renew [--no-apply] <client> | vp8 <client> [kf|frame|auto]]",
	"vkteams":     "usage: reflux vkteams [status [--probe] [<client>] | create [--no-apply] [<client>] | renew [--no-apply] <client> [<n>]]",
	"jitsi":       "usage: reflux jitsi [status [--probe] [<client>] | instances [--check] | check <url> | create [--no-apply] [<client>] | renew [--no-apply] <client> [<n>]]",
	"revoke":      "usage: reflux revoke <name> [--yes]",
	"apply":       "usage: reflux apply [--dry-run]",
	"update":      "usage: reflux update",
	"restart":     "usage: reflux restart [name]",
	"heal":        "usage: reflux heal",
	"status":      "usage: reflux status",
	"doctor":      "usage: reflux doctor [--json]",
	"speedtest":   "usage: reflux speedtest",
	"gateway":     gatewayUsage,
	"bot":         botUsage,
	"web":         webUsage,
	"logs":        "usage: reflux logs <name|egress> [--follow]",
	"client-logs": "usage: reflux client-logs [<name> [last | <file>]]",
	"debug":       "usage: reflux debug [<name> [0-3]]",
	"backup":      "usage: reflux backup [list | install [--dir <dir>] [--keep <n>]]",
	"restore":     "usage: reflux restore <backup> [--yes]",
	"setup":       "usage: reflux setup [--check]",
	"board":       "usage: reflux board show <name> | add <name> <hash> | remove <name> <hash> | up <name> <hash> | check <name> | report <name> | invite <name> | publish <name> | sync [<name>]",
	"version":     "usage: reflux version [--json]",
	"hosts":       "usage: reflux hosts [--json]",
	"menu":        "usage: reflux menu",
}

func printVersion(stdout io.Writer) error {
	o := options()
	fmt.Fprintf(stdout, "reflux %s (commit %s, %s)\nnode image   %s\negress image %s\n",
		version(), commit(), runtime.Version(), o.NodeImage, o.EgressImage)
	return nil
}

// localNoArgs are local commands that take no arguments: trailing flags
// are refused rather than silently ignored, so a global flag put after the
// command cannot make it run locally by mistake (and a typo like
// `update --dry-run` never starts the update).
var localNoArgs = map[string]bool{
	"list": true, "status": true, "doctor": true, "heal": true, "version": true,
	"update": true, "speedtest": true,
}

// runLocal runs a command on this machine (the fleet not selected).
func runLocal(cmd string, rest []string, wantJSON bool, stdin io.Reader, stdout io.Writer) error {
	if len(rest) > 0 && localNoArgs[cmd] {
		return fmt.Errorf("%s takes no arguments; global flags go before the command: reflux [--host H | --all | --local] [--json] %s (see reflux %s --help)",
			cmd, cmd, cmd)
	}
	if cmd == "version" {
		if wantJSON {
			return cmdVersionJSON(stdout)
		}
		return printVersion(stdout)
	}
	root, err := dataDir()
	if err != nil {
		return err
	}
	s := Store{Root: root}
	if wantJSON {
		switch cmd {
		case "list":
			return cmdListJSON(s, fleetLocalLabel, stdout)
		case "status":
			return cmdStatusJSON(s, fleetLocalLabel, stdout)
		case "doctor":
			return cmdDoctorJSON(s, fleetLocalLabel, stdout)
		}
	}
	if changes[cmd] {
		wait := lockWait
		if cmd == "heal" {
			wait = 0 // from cron: skip this minute rather than pile up
		}
		unlock, err := s.Lock(wait)
		if errors.Is(err, errBusy) && cmd == "heal" {
			return nil
		}
		if err != nil {
			return err
		}
		defer unlock()
	}
	switch cmd {
	case "add":
		return cmdAdd(s, rest, stdout)
	case "list":
		return cmdList(s, stdout)
	case "show":
		return cmdShow(s, rest, stdout)
	case "revoke":
		return cmdRevoke(s, rest, stdin, stdout)
	case "rename":
		if len(rest) != 2 {
			return errors.New("usage: reflux rename <name> <new-name>")
		}
		return cmdRename(s, rest[0], rest[1], stdout)
	case "pause":
		return cmdPause(s, rest, stdout)
	case "resume":
		return cmdResume(s, rest, stdout)
	case "expire":
		return cmdExpire(s, rest, stdout)
	case "apply":
		fs := newFlagSet("apply")
		dryRun := fs.Bool("dry-run", false, "only write compose.yml; do not touch containers")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if *dryRun {
			if err := s.Init(); err != nil {
				return err
			}
			if err := render(s); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "Wrote %s; containers unchanged.\n", composePath(s))
			return nil
		}
		return apply(s, stdout)
	case "update":
		return updateImages(s, stdout)
	case "status":
		states := containerStates()
		egress := states["reflux-egress"]
		if egress == "" {
			egress = "not running"
		}
		h := measureHost(measureWindow)
		fmt.Fprintf(stdout, "host: CPU %.0f%% (load %.2f, %d CPUs), memory %.0f%% (%s of %s)",
			h.Point.CPU, h.Load[0], h.CPUs, h.Point.Mem, humanBytes(h.Mem.Used()), humanBytes(h.Mem.Total))
		if len(h.Temps) > 0 {
			fmt.Fprintf(stdout, ", %.0f °C", h.Temps[0].C)
		}
		fmt.Fprintf(stdout, ", up %s\n", humanDurationEN(h.Uptime))
		fmt.Fprintf(stdout, "egress container: %s\n", egress)
		if err := runDocker(stdout, "exec", "reflux-egress", "reflux-egress", "status"); err != nil {
			fmt.Fprintln(stdout, "egress: no status (not running?)")
		}
		fmt.Fprintln(stdout)
		if err := printClients(s, stdout, states); err != nil {
			return err
		}
		if err := checkHost(); err != nil {
			fmt.Fprintln(stdout, "WARNING:", err)
		}
		return nil
	case "restart":
		if len(rest) == 1 {
			return restartNode(s, rest[0], stdout)
		}
		return cmdRestart(s, stdout)
	case "logs":
		return cmdLogs(rest, stdout)
	case "client-logs":
		return cmdClientLogs(s, rest, stdout)
	case "debug":
		return cmdDebug(s, rest, stdout)
	case "setup":
		return cmdSetup(s, rest, stdin, stdout)
	case "requests":
		return cmdRequests(s, rest, stdout)
	case "invite":
		return cmdInvite(s, rest, stdout)
	case "docs":
		return cmdDocs(s, rest, stdout)
	case "mailru":
		return cmdMailru(s, rest, stdin, stdout)
	case "pool":
		return cmdPool(s, rest, stdout)
	case "cups":
		return cmdCups(s, rest, stdout)
	case "telemost":
		return cmdTelemost(s, rest, stdin, stdout)
	case "vkteams":
		return cmdVKTeams(s, rest, stdout)
	case "jitsi":
		return cmdJitsi(s, rest, stdout)
	case "board":
		return cmdBoard(s, rest, stdout)
	case "heal":
		return heal(s, stdout)
	case "doctor":
		return cmdDoctor(s, stdout)
	case "speedtest":
		return cmdSpeedtest(stdout)
	case "gateway":
		return cmdGateway(s, rest, stdout)
	case "bot":
		return cmdBot(s, rest, stdin, stdout)
	case "web":
		return cmdWeb(s, rest, stdout)
	case "backup":
		return cmdBackup(s, rest, stdout)
	case "restore":
		return cmdRestore(s, rest, stdin, stdout)
	}
	return fmt.Errorf("unknown command %q (see reflux --help)", cmd)
}

// imageSourceLabel marks the images built from this repository.
const imageSourceLabel = "org.opencontainers.image.source=https://github.com/BeleBob/ReFlux"

// changes are the commands that change the data directory or the
// containers; they run one at a time (Store.Lock).
var changes = map[string]bool{
	"docs": true, "pool": true, "requests": true, "mailru": true, "cups": true, "telemost": true, "vkteams": true, "jitsi": true,
	"add": true, "pause": true, "resume": true, "expire": true, "revoke": true, "rename": true, "gateway": true,
	"apply": true, "update": true, "restart": true, "heal": true, "backup": true, "restore": true,
}

// lockWait is how long a command waits for another one to finish.
var lockWait = 2 * time.Minute

// cmdRestart recreates egress and every node. Nodes live in the egress
// container's network namespace; when egress restarts, they must be
// recreated to join the new one.
func cmdRestart(s Store, stdout io.Writer) error {
	if err := s.Init(); err != nil {
		return err
	}
	if err := render(s); err != nil {
		return err
	}
	if err := checkHost(); err != nil {
		return err
	}
	saveAllLogs(s, stdout)
	return runDocker(stdout, composeArgs(s, "up", "--detach", "--remove-orphans", "--force-recreate")...)
}

// restartNode recreates one client's node; egress and the others stay.
func restartNode(s Store, name string, stdout io.Writer) error {
	c, err := s.Get(name)
	if err != nil {
		return err
	}
	if !c.Active(time.Now()) {
		return fmt.Errorf("%s is %s: its node does not run", name, accessText(c, time.Now()))
	}
	if err := render(s); err != nil {
		return err
	}
	saveLogs(s, []string{"reflux-node-" + name}, stdout)
	return runDocker(stdout, composeArgs(s, "up", "--detach", "--no-deps", "--force-recreate", "node-"+name)...)
}

func humanDurationEN(d time.Duration) string { return durationIn(langEN, d) }

func dataDir() (string, error) {
	if d := os.Getenv("REFLUX_HOME"); d != "" {
		return filepath.Abs(d)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "reflux"), nil
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// imageTag is the images' tag: main for a build of the main branch,
// latest (the newest release's images) for a release build
// (reflux-release.yml sets it with -ldflags).
var imageTag = "main"

func options() Options {
	return Options{
		NodeImage:   env("REFLUX_NODE_IMAGE", "ghcr.io/belebob/reflux-node:"+imageTag),
		EgressImage: env("REFLUX_EGRESS_IMAGE", "ghcr.io/belebob/reflux-egress:"+imageTag),
		UID:         os.Getuid(),
		GID:         os.Getgid(),
	}
}

func newFlagSet(name string) *flag.FlagSet {
	return flag.NewFlagSet(name, flag.ContinueOnError)
}

// parseArgs splits a command's arguments into its one positional name and
// its flags, in any order ("show phone --png x" and "show --png x phone").
func parseArgs(fs *flag.FlagSet, args []string) (string, error) {
	var names []string
	for {
		if err := fs.Parse(args); err != nil {
			return "", err
		}
		if fs.NArg() == 0 {
			break
		}
		names = append(names, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(names) != 1 {
		return "", fmt.Errorf("%s: expected one client name", fs.Name())
	}
	return names[0], nil
}

func cmdAdd(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("add")
	transport := fs.String("transport", "mailru", "carrier type")
	url := fs.String("url", "", "document URL (a new document for every client)")
	noApply := fs.Bool("no-apply", false, "do not start the node")
	expires := fs.String("expires", "never", "when access ends: never, a date, 30d, 2w, 12h")
	note := fs.String("note", "", "who or what the client is, for you")
	name, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	when, err := parseExpiry(*expires, time.Now())
	if err != nil {
		return err
	}
	c, err := s.Add(name, *transport, *url)
	if err != nil {
		return err
	}
	if !when.IsZero() || *note != "" {
		c.Expires, c.Note = when, strings.Join(strings.Fields(*note), " ")
		if err := s.Save(c); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "Added %s (%s), access %s.\n", c.Name, c.Transport, accessText(c, time.Now()))
	if !*noApply {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("added %s, but starting it failed: %w", c.Name, err)
		}
	}
	return printAccess(s, c, stdout, "")
}

func cmdList(s Store, stdout io.Writer) error {
	return printClients(s, stdout, containerStates())
}

// printClients prints one line per channel: its node's container state
// and, from the node itself, whether the client is on the channel now and
// the traffic since the node started.
func printClients(s Store, stdout io.Writer, states map[string]string) error {
	clients, err := s.List()
	if err != nil {
		return err
	}
	if len(clients) == 0 {
		fmt.Fprintln(stdout, "No clients. Add one: reflux add <name> --transport mailru --url <document-url>")
		return nil
	}
	live := nodeStatuses(s, clients)
	seen := s.lastSeen()
	w := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tTRANSPORT\tACCESS\tNODE\tCLIENT\tDOWN\tUP\tNOTE")
	now := time.Now()
	for _, c := range clients {
		node := states["reflux-node-"+c.Name]
		if node == "" {
			node = "not running"
		}
		client, down, up := "-", "-", "-"
		if st, ok := live[c.Name]; ok {
			client = "offline"
			if t := seen[c.Name]; !t.IsZero() {
				client = "offline, " + durationIn(langEN, now.Sub(t)) + " ago"
			}
			if st.Connected {
				client = "online"
			}
			// The node's view: what it sends goes down to the client.
			down, up = humanBytes(st.BytesOut), humanBytes(st.BytesIn)
		}
		transport := c.Transport
		if n := len(c.Backups); n > 0 {
			transport += fmt.Sprintf("+%d", n) // backup documents
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", c.Name, transport, accessText(c, now), node, client, down, up, c.Note)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "DOWN/UP: channel traffic to/from the client since the node started; +N: backup documents.")
	return nil
}

// containerStates maps container names to their docker status line. It
// returns an empty map when docker is unavailable: list still works.
func containerStates() map[string]string {
	var out strings.Builder
	states := map[string]string{}
	if err := runDocker(&out, "ps", "--all", "--filter", "name=^reflux-",
		"--format", "{{.Names}}\t{{.Status}}"); err != nil {
		return states
	}
	for _, line := range strings.Split(out.String(), "\n") {
		if name, status, ok := strings.Cut(line, "\t"); ok {
			states[name] = status
		}
	}
	return states
}

func cmdShow(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("show")
	png := fs.String("png", "", "also write the QR code to this PNG file (0600)")
	name, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	c, err := s.Get(name)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Access: %s\n", accessText(c, time.Now()))
	return printAccess(s, c, stdout, *png)
}

// printAccess prints what a client needs: the fields for manual entry
// (apps without link import) and the reflux:// link with its QR code.
func printAccess(s Store, c Client, stdout io.Writer, pngPath string) error {
	key, err := s.Key(c.Name)
	if err != nil {
		return err
	}
	link, err := shownLink(c, key)
	if err != nil {
		return err
	}
	qr, err := share.Terminal(link)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "\nClient %s — gives access to the channel, pass it to its owner only.\n\nManual entry:\n", c.Name)
	if c.session() {
		fmt.Fprintf(stdout, "  Mode            Session (several documents, in this order)\n")
		names := carrierNames(c.Docs())
		docs := c.Docs()
		for i, d := range docs {
			fmt.Fprintf(stdout, "  %-15s %s, priority %d: %s\n", names[i], d.Transport, docPriority(docs, i), d.URL)
		}
		fmt.Fprintf(stdout, "  Context         %s\n", c.context())
	} else {
		fmt.Fprintf(stdout, "  Transport       %s\n  Document URL    %s\n", c.Transport, c.URL)
	}
	fmt.Fprintf(stdout, `  Encryption key  %s
  Legacy codec    off

Link (ReFlux for Android 1.1.1+: scan or paste):
%s
%s`, key, link, qr)
	if pngPath != "" {
		img, err := share.PNG(link, 512)
		if err != nil {
			return err
		}
		if err := os.WriteFile(pngPath, img, 0o600); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "QR code written to %s\n", pngPath)
	}
	return nil
}

func cmdRevoke(s Store, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := newFlagSet("revoke")
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	name, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if _, err := s.Get(name); err != nil {
		return err
	}
	if !*yes {
		fmt.Fprintf(stdout, "Revoke %s? Its node stops and its key is deleted for good. Type the name to confirm: ", name)
		answer, _ := bufio.NewReader(stdin).ReadString('\n')
		if strings.TrimSpace(answer) != name {
			return errors.New("not confirmed; nothing changed")
		}
	}
	// Stop the node before its key goes: a running node keeps the key in
	// memory and would go on serving the channel.
	saveLogs(s, []string{"reflux-node-" + name}, stdout)
	if err := runDocker(io.Discard, "rm", "--force", "reflux-node-"+name); err != nil {
		return fmt.Errorf("stopping reflux-node-%s failed, nothing revoked: %w", name, err)
	}
	dst, err := s.Revoke(name, time.Now())
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Revoked %s; record kept in %s.\n", name, dst)
	return apply(s, stdout)
}

// cmdRename renames a client. Its node stops first, so the old and the
// new one never serve the channel at once; apply starts the new one. The
// link and the key stay the same.
func cmdRename(s Store, old, name string, stdout io.Writer) error {
	if _, err := s.Get(old); err != nil {
		return err
	}
	if err := validName(name); err != nil {
		return err
	}
	if _, err := s.Get(name); err == nil {
		return fmt.Errorf("client %q already exists", name)
	}
	saveLogs(s, []string{"reflux-node-" + old}, stdout)
	if err := runDocker(io.Discard, "rm", "--force", "reflux-node-"+old); err != nil {
		return fmt.Errorf("stopping reflux-node-%s failed, nothing renamed: %w", old, err)
	}
	if _, err := s.Rename(old, name); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Renamed %s to %s; the link and the key stay the same.\n", old, name)
	return apply(s, stdout)
}

func cmdLogs(args []string, stdout io.Writer) error {
	fs := newFlagSet("logs")
	follow := fs.Bool("follow", false, "keep printing new lines")
	name, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	container := "reflux-egress"
	if name != "egress" {
		if err := validName(name); err != nil {
			return err
		}
		container = "reflux-node-" + name
	}
	dockerArgs := []string{"logs", "--tail", "100"}
	if *follow {
		dockerArgs = append(dockerArgs, "--follow")
	}
	return runDocker(stdout, append(dockerArgs, container)...)
}

func composePath(s Store) string { return filepath.Join(s.Root, "compose.yml") }

func composeArgs(s Store, args ...string) []string {
	return append([]string{"compose", "--file", composePath(s), "--project-name", "reflux"}, args...)
}

// render writes compose.yml for the current clients and brings their
// node.conf files up to date.
func render(s Store) error {
	clients, err := s.List()
	if err != nil {
		return err
	}
	for _, c := range clients {
		if err := s.SyncConf(c); err != nil {
			return fmt.Errorf("%s: node.conf: %w", c.Name, err)
		}
		if err := s.writeOffer(c, time.Now()); err != nil {
			return fmt.Errorf("%s: offer: %w", c.Name, err)
		}
	}
	b, err := composeYAML(s.Root, activeClients(clients, time.Now()), options())
	if err != nil {
		return err
	}
	tmp := composePath(s) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, composePath(s))
}

// apply renders compose.yml and brings the containers in line with it,
// removing the nodes of revoked clients. It refuses while the host would
// route the egress tunnels through a VPN of its own.
func apply(s Store, stdout io.Writer) error {
	if err := s.Init(); err != nil {
		return err
	}
	if err := render(s); err != nil {
		return err
	}
	if err := checkHost(); err != nil {
		return err
	}
	// up recreates what changed (an image, compose.yml) and removes the
	// nodes of revoked clients.
	saveAllLogs(s, stdout)
	if err := runDocker(stdout, composeArgs(s, "up", "--detach", "--remove-orphans")...); err != nil {
		return err
	}
	return recreateStale(s, stdout)
}

// refluxService is a container reflux manages: the shared egress or one
// client's node.
type refluxService struct {
	service   string // the compose service name
	container string // the container name
	conf      string // node.conf, "" for the egress
	image     string // the image tag it must run
}

// refluxServices is the egress plus the nodes of the active clients.
func refluxServices(s Store, clients []Client, o Options) []refluxService {
	svcs := make([]refluxService, 0, 1+len(clients))
	svcs = append(svcs, refluxService{
		service:   "egress",
		container: "reflux-egress",
		image:     o.EgressImage,
	})
	for _, c := range clients {
		svcs = append(svcs, refluxService{
			service:   "node-" + c.Name,
			container: "reflux-node-" + c.Name,
			conf:      filepath.Join(s.clientDir(c.Name), "node.conf"),
			image:     o.NodeImage,
		})
	}
	return svcs
}

// recreateStale recreates running containers whose image tag moved on or
// whose node.conf changed after they started: compose compares images by
// name and sees node.conf only as a mounted directory, so a plain `up`
// leaves both on the old state.
func recreateStale(s Store, stdout io.Writer) error {
	all, err := s.List()
	if err != nil {
		return err
	}
	svcs := refluxServices(s, activeClients(all, time.Now()), options())
	names := make([]string, len(svcs))
	for i, svc := range svcs {
		names[i] = svc.container
	}
	started := containerStarts(names)
	if len(started) == 0 {
		return nil
	}
	images := containerImages(names)
	wantImage := map[string]string{}
	stale := map[string]bool{}
	for _, svc := range svcs {
		t, ok := started[svc.container]
		if !ok {
			continue
		}
		if _, cached := wantImage[svc.image]; !cached {
			wantImage[svc.image] = imageID(svc.image)
		}
		if want, got := wantImage[svc.image], images[svc.container]; want != "" && got != "" && got != want {
			stale[svc.service] = true
			continue
		}
		if svc.conf != "" {
			if st, err := os.Stat(svc.conf); err == nil && st.ModTime().After(t) {
				stale[svc.service] = true
			}
		}
	}
	// Nodes share the egress's network namespace: recreating the egress
	// alone would leave them stranded in the old one (see heal).
	if stale["egress"] {
		for _, svc := range svcs[1:] {
			stale[svc.service] = true
		}
	}
	var list []string
	for _, svc := range svcs {
		if stale[svc.service] {
			list = append(list, svc.service)
		}
	}
	if len(list) == 0 {
		return nil
	}
	fmt.Fprintf(stdout, "Config or image changed; recreating %s\n", strings.Join(list, ", "))
	return runDocker(stdout, composeArgs(s, append([]string{"up", "--detach", "--no-deps", "--force-recreate"}, list...)...)...)
}

// startTimes maps the running reflux containers (egress and the clients'
// nodes) to when they started.
func startTimes(clients []Client) map[string]time.Time {
	names := []string{"reflux-egress"}
	for _, c := range clients {
		names = append(names, "reflux-node-"+c.Name)
	}
	return containerStarts(names)
}

// containerStarts maps the running containers among names to when they
// started.
func containerStarts(names []string) map[string]time.Time {
	var out strings.Builder
	args := append([]string{"inspect", "--format", "{{.Name}} {{.State.Running}} {{.State.StartedAt}}"}, names...)
	// inspect fails when a container is missing (an expired client's node);
	// what it printed still counts, and its complaint is no news.
	quiet(&out, args...)
	started := map[string]time.Time{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 || f[1] != "true" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, f[2])
		if err == nil {
			started[strings.TrimPrefix(f[0], "/")] = t
		}
	}
	return started
}

// containerImages maps the containers among names to the image ID each is
// running.
func containerImages(names []string) map[string]string {
	var out strings.Builder
	quiet(&out, append([]string{"inspect", "--format", "{{.Name}} {{.Image}}"}, names...)...)
	images := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		images[strings.TrimPrefix(f[0], "/")] = f[1]
	}
	return images
}

// imageID returns the local image ID that image currently points to, or ""
// when the image is not present.
func imageID(image string) string {
	var b strings.Builder
	if err := quiet(&b, "image", "inspect", "--format", "{{.Id}}", image); err != nil {
		return ""
	}
	return strings.TrimSpace(b.String())
}

func checkHost() error {
	rules, err := readRules()
	if err != nil {
		return fmt.Errorf("cannot read the host's routing rules (ip -4 rule show): %w", err)
	}
	if p := hostRuleProblem(rules); p != "" {
		return errors.New(p)
	}
	return nil
}

// heal stops the nodes whose access expired and recreates the nodes that
// started before the running egress: they share its network namespace,
// and when egress restarts (a crash, a Docker update) they are left in the
// old one, which has no way out. Only those nodes are recreated; egress is
// left alone. It prints nothing when all is well, so it can run from cron.
func heal(s Store, stdout io.Writer) error {
	clients, err := s.List()
	if err != nil || len(clients) == 0 {
		return err
	}
	started := startTimes(clients)
	now := time.Now()
	var ended []string
	for _, c := range clients {
		if _, running := started["reflux-node-"+c.Name]; running && !c.Active(now) {
			ended = append(ended, c.Name)
		}
	}
	if len(ended) > 0 {
		fmt.Fprintf(stdout, "%s: access ended for %s; stopping\n", now.Format(time.DateTime), strings.Join(ended, ", "))
		return apply(s, stdout)
	}
	egress, ok := started["reflux-egress"]
	if !ok {
		return nil // egress is down: nothing to rejoin yet
	}
	var stranded []string
	for _, c := range clients {
		if t, ok := started["reflux-node-"+c.Name]; ok && t.Before(egress) {
			stranded = append(stranded, "node-"+c.Name)
		}
	}
	if len(stranded) == 0 {
		return nil
	}
	fmt.Fprintf(stdout, "%s: egress restarted; recreating %s\n", time.Now().Format(time.DateTime), strings.Join(stranded, ", "))
	if err := render(s); err != nil {
		return err
	}
	var containers []string
	for _, n := range stranded {
		containers = append(containers, "reflux-"+n)
	}
	saveLogs(s, containers, stdout)
	return runDocker(stdout, composeArgs(s, append([]string{"up", "--detach", "--no-deps", "--force-recreate"}, stranded...)...)...)
}
