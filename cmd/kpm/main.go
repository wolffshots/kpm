// Command kpm is the Kobo package manager. See PLAN.md for the design.
package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"kpm/internal/config"
	"kpm/internal/device"
	"kpm/internal/forge"
	"kpm/internal/registry"
	"kpm/internal/state"
	"kpm/internal/version"
)

const usage = `kpm — Kobo package manager

Usage:
  kpm add <url> [--asset <glob>] [--forge github|forgejo] [--name <id>] [--installed <ver>]
  kpm remove <id>              (unregister only — see "kpm uninstall" to delete files)
  kpm uninstall <id> [--purge] [--dry-run] [--yes] [--force] [--keep-registration] [--reboot] [--notify]
  kpm list
  kpm check [<id>] [--notify]
  kpm update [<id>...] [--all] [--reboot] [--notify]
  kpm unstage                  (cancel a pending staged update)
  kpm pin <id> <tag>
  kpm unpin <id>
  kpm registry add <url> [--name <n>] [--ref <branch>] [--path <p>] [--forge github|forgejo]
  kpm registry remove <name>
  kpm registry list
  kpm registry refresh [<name>]
  kpm search [<term>]
  kpm doctor [<id>]            (diagnose whether installed Nickel plugins actually loaded)
  kpm info <id>                (show the def, versions, files and carry-over of one package)
  kpm install <id> [--pin <tag>] [--installed <ver>] [--yes] [--adopt]
  kpm adopt-self               (enrol kpm's own self-update from a configured registry)
  kpm sync [<id>...] [--overwrite]
  kpm config list <id>
  kpm config show <id> <name-or-index>
  kpm config set <id> <name> --key K [--section S] --value V
  kpm config set <id> <name> --line N --value V [--append|--delete]
  kpm config init <id> <name-or-index> [--force]   (create a file from its example template)
  kpm log [-n N]
  kpm status
  kpm carryover                (firmware 4.x: build the bundle that keeps the mods on the upgrade to 6.x)
  kpm exclude-sync [set dot-folders|off] [--dry-run] [--json]   (hide folders from the library scan)
  kpm ui                       (open the graphical package manager; used by NickelMenu)
  kpm ssh <enable|disable|start|stop|restart|status|install> [--json] [--keys <file>] [--port N]
  kpm version
`

// exit codes per §6.
const (
	exitOK      = 0
	exitError   = 1
	exitPartial = 2
	exitConfirm = 3 // uninstall requires --yes
)

// mutatingCmds are the commands that change state/files: they acquire the
// single-instance lock and run reconcile/seedSelf. Read-only commands
// (list/status/log/version/search) run without the lock and never write (B1).
var mutatingCmds = map[string]bool{
	"add": true, "remove": true, "uninstall": true, "check": true,
	"update": true, "pin": true, "unpin": true, "unstage": true,
	"install": true, "sync": true, "adopt-self": true, "carryover": true,
}

// isMutating decides whether a command acquires the lock. Most commands are
// classified by name; the "registry" and "config" groups split per subcommand:
// registry add/remove/refresh and config set mutate, their list/show are
// read-only (REGISTRY.md §9.1, CONFIG.md §3.2).
func isMutating(cmd string, args []string) bool {
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch cmd {
	case "registry":
		return sub == "add" || sub == "remove" || sub == "refresh"
	case "config":
		return sub == "set" || sub == "init"
	case "exclude-sync":
		// set and off write; the bare command and a dry run only read. Flags
		// may come first, so look at the positionals.
		flags, pos := splitArgs(args, nil)
		for _, f := range flags {
			if f == "--dry-run" || f == "-dry-run" {
				return false
			}
		}
		return len(pos) > 0
	}
	return mutatingCmds[cmd]
}

func main() {
	os.Exit(run(os.Args[1:]))
}

// run dispatches one kpm invocation and guarantees the lock is released on
// every exit path (B1).
func run(argv []string) int {
	if len(argv) < 1 {
		fmt.Fprint(os.Stderr, usage)
		return exitError
	}
	cmd := argv[0]
	args := argv[1:]

	// version/help are fast/offline and need no state, dirs, or lock.
	switch cmd {
	case "version":
		flags, pos := splitArgs(args, nil)
		flags, jsonMode := takeJSON(flags)
		if len(flags) > 0 || len(pos) > 0 {
			fmt.Fprintln(os.Stderr, "usage: kpm version [--json]")
			return exitError
		}
		fmt.Println(version.Version)
		if jsonMode {
			// commit is null: no VCS revision is compiled in (JSON-OUTPUT.md §2.4).
			jsonLine(jsonVersion{Version: version.Version, Commit: nil})
		}
		return exitOK
	case "-h", "--help", "help":
		fmt.Print(usage)
		return exitOK
	case "ui":
		// UI launch trigger for the NickelKPM hook: no state, no lock (§ui).
		return cmdUI(args)
	case "ssh":
		// SSH server control (SSH.md section 4): no state, no lock. The
		// long-running `kpm ssh serve` must never hold the kpm lock.
		return cmdSSH(args)
	}

	app, err := newApp(isMutating(cmd, args))
	if err != nil {
		fmt.Fprintln(os.Stderr, "kpm:", err)
		return exitError
	}
	defer app.releaseLock()

	// Progress lines for the UI (progress.go). With them on, the payload waits
	// for the carry-over refresh, which reports progress too.
	app.prog = newProgress()
	if app.prog != nil {
		heldJSON = &[]string{}
	}
	code := app.dispatch(cmd, args)
	app.carryoverAfter(cmd)
	writeHeldJSON()
	return code
}

// dispatch runs one command on a ready App.
func (a *App) dispatch(cmd string, args []string) int {
	switch cmd {
	case "add":
		return a.cmdAdd(args)
	case "remove":
		return a.cmdRemove(args)
	case "uninstall":
		return a.cmdUninstall(args)
	case "list":
		return a.cmdList(args)
	case "check":
		return a.cmdCheck(args)
	case "update":
		return a.cmdUpdate(args)
	case "unstage":
		return a.cmdUnstage(args)
	case "pin":
		return a.cmdPin(args)
	case "unpin":
		return a.cmdUnpin(args)
	case "registry":
		return a.cmdRegistry(args)
	case "config":
		return a.cmdConfig(args)
	case "search":
		return a.cmdSearch(args)
	case "doctor":
		return a.cmdDoctor(args)
	case "info":
		return a.cmdInfo(args)
	case "install":
		return a.cmdInstall(args)
	case "adopt-self":
		return a.cmdAdoptSelf(args)
	case "sync":
		return a.cmdSync(args)
	case "log":
		return a.cmdLog(args)
	case "status":
		return a.cmdStatus(args)
	case "carryover":
		return a.cmdCarryover(args)
	case "exclude-sync":
		return a.cmdExcludeSync(args)
	default:
		fmt.Fprintf(os.Stderr, "kpm: unknown command %q\n\n%s", cmd, usage)
		return exitError
	}
}

// splitArgs separates flag arguments from positionals so the two may
// intersperse (stdlib flag stops at the first positional). valueFlags names
// the flags that consume a following value when written as "--flag value".
func splitArgs(args []string, valueFlags map[string]bool) (flags, positionals []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			flags = append(flags, a)
			name := a[1:]
			if len(name) > 0 && name[0] == '-' {
				name = name[1:]
			}
			if !containsByte(a, '=') && valueFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		positionals = append(positionals, a)
	}
	return flags, positionals
}

func containsByte(s string, b byte) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return true
		}
	}
	return false
}

// App wires the shared dependencies for a single kpm invocation.
type App struct {
	paths  device.Paths
	state  *state.State
	client *forge.Client
	prog   *progress // UI progress lines, nil when off (progress.go)

	readOnly bool          // read-only command: no lock, no state/status writes (B1)
	locked   bool          // holds the single-instance lock (mutating commands)
	lockStop chan struct{} // closed by releaseLock to stop the heartbeat
	// skipped holds the packages.d entries loadPackages could not return this
	// run (E2), split by cause: the status line counts them all, the
	// conflict-gated refusal (§4.3) reads only Unparseable.
	skipped config.SkippedDefs

	// reportedDrops keys the (registry, id) pairs whose ParseManifest refusal has
	// already been reported this invocation, so a command that reads a registry
	// cache once per package (sync) does not repeat the same WARN.
	reportedDrops map[string]bool

	// nickelMaps is the seam `kpm doctor` reads the running Nickel process's
	// memory map through (signal 3). Nil in normal use — mapsReader() falls back
	// to readNickelMaps, which reads /proc; tests inject a fake (DOCTOR.md).
	nickelMaps func() (string, bool)

	// netWait is the connectivity gate adopt-self's best-effort refresh polls
	// before attempting a network refresh (kpm-self-enrol-plan §3). Nil in normal
	// use — netUp() falls back to device.WaitForNetwork; a test injects a fast stub
	// so the offline paths don't wait out the ~30s network budget.
	netWait func(host string) bool

	// viewChanged is set when viewStaged changed the state of a read-only
	// command, so the stored status summary is stale (cmdStatus).
	viewChanged bool
}

// newApp resolves paths, ensures directories, loads state, and — for mutating
// commands — acquires the single-instance lock and runs the staged->installed
// reconcile and self-seed (§4, B1).
func newApp(mutating bool) (*App, error) {
	// Off-device safety: refuse to write under a fake /mnt/onboard on a
	// non-Linux host unless KPM_ROOT points somewhere real (G5).
	if runtime.GOOS != "linux" && os.Getenv("KPM_ROOT") == "" {
		return nil, errors.New("set KPM_ROOT when running off-device")
	}
	p := device.New()
	if err := p.EnsureDirs(); err != nil {
		return nil, err
	}
	st, err := state.Load(p.StateFile())
	if err != nil {
		return nil, err
	}
	if st.CorruptBackup != "" {
		p.Log("WARN", "state.json was unreadable; renamed to "+filepath.Base(st.CorruptBackup)+" and started fresh")
	}
	a := &App{paths: p, state: st, client: forge.NewClient()}
	// A private GitHub registry or release needs a token (README "Private
	// repositories"). An unreadable config.toml is reported by the commands that
	// use it, not here.
	if cfg, err := registry.LoadConfig(p.ConfigFile()); err == nil {
		a.client.SetGitHubToken(strings.TrimSpace(cfg.GitHubToken))
	}

	if !mutating {
		a.readOnly = true // pure read: no lock, no reconcile/seedSelf, no writes
		a.viewStaged()
		return a, nil
	}
	// Conditional forge API requests: replay the previous ETag so a forge that
	// answers 304 costs no rate-limit budget. Enabled for MUTATING commands only
	// — a cache entry is a write, and a read-only command writes nothing (B1).
	a.client.SetCacheDir(p.CacheDir())

	locked, err := acquireLock(p.LockFile())
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, errors.New("another kpm instance is running")
	}
	a.locked = true
	a.startLockHeartbeat()

	// The firmware-change check wraps reconcile (QT6-FIRMWARE6.md section 3f).
	// See firmware.go for why each half is on its side.
	oldFw, curFw, fwChanged := a.firmwareChange()
	if fwChanged {
		a.dropOldLineStaged(oldFw)
	}
	if err := a.reconcile(); err != nil {
		a.releaseLock()
		return nil, err
	}
	// The carry-over bundle (section 3h) runs before forgetWipedInstalls, so
	// the check sees the 6.x files of the carried packages.
	if a.adoptCarryover() && !(curFw != "" && curFw != oldFw) {
		if err := a.state.Save(); err != nil {
			a.releaseLock()
			return nil, err
		}
	}
	if curFw != "" && curFw != oldFw {
		if fwChanged {
			a.forgetWipedInstalls(false)
			a.syncForLine()
			a.removeBuiltin()
		}
		a.state.Firmware = curFw
		if err := a.state.Save(); err != nil {
			a.releaseLock()
			return nil, err
		}
	}
	if err := a.seedSelf(); err != nil {
		a.releaseLock()
		return nil, err
	}
	return a, nil
}

// releaseLock stops the heartbeat and removes the lock file (best-effort) if
// this invocation holds it.
func (a *App) releaseLock() {
	if a != nil && a.locked {
		if a.lockStop != nil {
			close(a.lockStop)
			a.lockStop = nil
		}
		os.Remove(a.paths.LockFile())
		a.locked = false
	}
}

// startLockHeartbeat refreshes the lock's mtime every lockRefresh while the
// command runs, so an operation legitimately longer than staleLockAge (a large
// download on slow Wi-Fi) is not mistaken for an abandoned lock and broken by a
// concurrent instance.
func (a *App) startLockHeartbeat() {
	a.lockStop = make(chan struct{})
	stop := a.lockStop
	go func() {
		t := time.NewTicker(lockRefresh)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				a.refreshLock()
			}
		}
	}()
}

// Lock timing constants (B1). A live run refreshes the lock every lockRefresh;
// a lock not refreshed within staleLockAge is presumed abandoned and broken.
const (
	lockWait     = 5 * time.Second
	lockRetry    = 250 * time.Millisecond
	lockRefresh  = 2 * time.Minute
	staleLockAge = 10 * time.Minute
)

// acquireLock takes an exclusive lock file, retrying for up to lockWait and
// breaking a lock older than staleLockAge. Returns (false, nil) if the lock is
// held by a live instance within the wait window (B1).
//
// A stale lock is broken by RENAME-then-claim, not remove-then-create: the
// staler renames it to a private name and only proceeds if that rename
// succeeded, so two racing processes can't both delete each other's fresh lock
// and both "win" (the old remove-by-path TOCTOU).
func acquireLock(path string) (bool, error) {
	deadline := time.Now().Add(lockWait)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%d %s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339))
			f.Sync()
			f.Close()
			return true, nil
		}
		if !os.IsExist(err) {
			return false, err
		}
		// Held: break it if stale, otherwise wait and retry.
		if info, e := os.Stat(path); e == nil && time.Since(info.ModTime()) > staleLockAge {
			// Claim the stale lock by renaming it aside. Only the process whose
			// rename succeeds gets to remove it and loop back to re-create; a
			// loser's rename fails (the file is already gone) and it just
			// retries against whatever lock now exists.
			aside := fmt.Sprintf("%s.stale-%d", path, os.Getpid())
			if rerr := os.Rename(path, aside); rerr == nil {
				os.Remove(aside)
			}
			continue
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		time.Sleep(lockRetry)
	}
}

// refreshLock bumps the lock file's mtime so a legitimately long operation (a
// large download on slow Wi-Fi) is not mistaken for a stale lock and broken by a
// concurrent instance. Best-effort: a failure just means the staleness clock
// isn't reset this tick. Called only from the heartbeat goroutine, which runs
// only between lock acquisition and release.
func (a *App) refreshLock() {
	now := time.Now()
	_ = os.Chtimes(a.paths.LockFile(), now, now)
}

// seedSelf records and reconciles kpm's own state from the running binary and
// its adopted def. It runs only when kpm.toml is registered and only on mutating
// commands, after a.reconcile() has promoted any just-installed staged
// self-update (SELF-VERSION §1, SELF-SOURCE §2). It first migrates kpm's own
// source/forge into state.json (see migrateSelfSource), then reconciles the
// installed_version:
//
//   - Empty record: seed it, exactly as before (any binary, including "dev").
//   - Stale record: overwrite from the running binary, refresh InstalledAt,
//     save, and log INFO — so an out-of-band update (USB sideload, manual
//     KoboRoot.tgz) self-heals on the next mutating command. A normalized-equal
//     record (tagsEqual, e.g. "v0.4.1" vs "0.4.1") gets the running version
//     with no log and no new InstalledAt. A self-update promotes the tag form.
//   - A "dev" binary never reconciles an existing record, so host sandboxes /
//     `go run` against a copied device tree cannot pollute state.
//
// The version reconcile never uses --installed.
func (a *App) seedSelf() error {
	if _, err := os.Stat(a.paths.PackageFile(selfID)); err != nil {
		return nil // kpm not registered (e.g. tests)
	}
	if err := a.migrateSelfSource(); err != nil {
		return err
	}
	if err := a.migrateSelfRegistry(); err != nil {
		return err
	}
	if err := a.restoreSelfDef(); err != nil {
		return err
	}
	ps := a.state.Get(selfID)
	if ps.InstalledVersion == "" {
		ps.InstalledVersion = version.Version
		ps.InstalledAt = time.Now().UTC().Format(state.TimeFormat)
		if err := a.state.Save(); err != nil {
			return fmt.Errorf("seed self version: %w", err)
		}
		return nil
	}
	// Existing record: a "dev" binary never overwrites it (§1.5).
	if version.Version == "dev" {
		return nil
	}
	// A normalized-equal record is the same version. A self-update promotes
	// the release tag ("v0.16.1"), so kpm writes the running version
	// ("0.16.1") in its place, with no log and no new InstalledAt.
	if tagsEqual(ps.InstalledVersion, version.Version) {
		if ps.InstalledVersion == version.Version {
			return nil
		}
		ps.InstalledVersion = version.Version
		if err := a.state.Save(); err != nil {
			return fmt.Errorf("normalize self version: %w", err)
		}
		return nil
	}
	old := ps.InstalledVersion
	ps.InstalledVersion = version.Version
	ps.InstalledAt = time.Now().UTC().Format(state.TimeFormat)
	if err := a.state.Save(); err != nil { // save before logging (B5)
		return fmt.Errorf("reconcile self version: %w", err)
	}
	a.paths.Log("INFO", fmt.Sprintf("%s  self version reconciled %s -> %s (running binary is authoritative)", selfID, old, version.Version))
	return nil
}

// migrateSelfSource captures an adopted kpm's source/forge into state.json the
// first time a fixed (>=0.5.0) binary runs while the adoption still lives in
// kpm.toml — the adopted-but-not-yet-clobbered case (SELF-SOURCE §2.1). Once in
// state, the identity survives the self-update that overwrites kpm.toml (§10),
// mirroring the pin, so kpm stops un-adopting itself on every self-update.
//
// It is a no-op when the source is already in state (never overwrites a durable
// value), when the loaded kpm.toml has no usable source (a never-adopted kpm, or
// an already-clobbered device that needs the one-time re-adopt of §2.2), and
// under a "dev" binary (host sandboxes / `go run` against a copied device tree
// must not pollute state).
func (a *App) migrateSelfSource() error {
	if version.Version == "dev" {
		return nil
	}
	if a.state.Get(selfID).Source != "" {
		return nil // already durable in state
	}
	p, err := a.loadPackage(selfID)
	if err != nil {
		return nil // unreadable def: nothing to migrate
	}
	if !p.Configured() {
		return nil // never adopted, or already clobbered (§2.2)
	}
	ps := a.state.Get(selfID)
	ps.Source = p.Source
	ps.Forge = p.Forge
	if err := a.state.Save(); err != nil { // save before logging (B5)
		return fmt.Errorf("migrate self source: %w", err)
	}
	a.paths.Log("INFO", fmt.Sprintf("%s  self source migrated to state (%s)", selfID, p.Source))
	return nil
}

// migrateSelfRegistry records an adopted kpm's registry name in state.json, so
// it survives the self-update that overwrites kpm.toml (mirrors
// migrateSelfSource). It handles two cases:
//
//  1. kpm.toml still names the registry (adopted, not yet clobbered): copy it.
//  2. kpm.toml was already clobbered (a v0.16.0 self-update) but state holds
//     the source: find the configured registry whose cached kpm def has that
//     source, with the same precedence as install, and record its name.
//
// It never overwrites a registry already in state, reads only the local
// cache (no network), and is a no-op under a "dev" binary.
func (a *App) migrateSelfRegistry() error {
	if version.Version == "dev" {
		return nil
	}
	ps := a.state.Get(selfID)
	if ps.Registry != "" {
		return nil // already durable in state
	}
	name := ""
	if p, err := a.loadPackage(selfID); err == nil && p.Registry != "" {
		name = p.Registry
	} else if ps.Source != "" {
		cfg, cerr := a.loadRegistryConfig()
		if cerr != nil {
			return nil // no usable registry config: nothing to infer from
		}
		mans, _ := a.cachedManifests(cfg)
		entries, _ := registry.Merge(mans)
		if e, ok := entries[selfID]; ok && e.Def.Source == ps.Source {
			name = e.Registry
		}
	}
	if name == "" {
		return nil
	}
	ps.Registry = name
	if err := a.state.Save(); err != nil { // save before logging (B5)
		return fmt.Errorf("migrate self registry: %w", err)
	}
	a.paths.Log("INFO", fmt.Sprintf("%s  self registry recorded in state (%s)", selfID, name))
	return nil
}

// reconcile promotes staged versions once the boot installer has run. It saves
// state before logging INSTALLED so a save failure fails the command and does
// not emit duplicate INSTALLED lines on retry (B5).
//
// A staged tgz is still pending only when it is present AND provably the one we
// staged (content hash). If it is gone — or a foreign tgz now occupies the slot
// — our committed staging was consumed, so we promote (B6, fixes the foreign-tgz
// freeze). A transient stat/hash error is surfaced, not treated as "gone", so a
// filesystem hiccup can never falsely promote. An uncommitted staging that
// vanished (a crash before the tgz went live) is rolled back, never promoted.
func (a *App) reconcile() error {
	promos, warnings, changed, err := a.settleStaged()
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	if serr := a.state.Save(); serr != nil { // save before logging (B5)
		return fmt.Errorf("reconcile: save state: %w", serr)
	}
	for _, pr := range promos {
		a.paths.Log("INSTALLED", fmt.Sprintf("%s  %s", pr.ID, pr.Version))
	}
	for _, w := range warnings {
		a.paths.Log("WARN", "files missing after install: "+w)
	}
	return nil
}

// settleStaged is the in-memory half of reconcile. It applies the outcome of
// the staged tgz to a.state and reports the promotions, the missing-file
// warnings, and whether state changed. It writes and logs nothing.
func (a *App) settleStaged() (promos []state.Promotion, warnings []string, changed bool, err error) {
	// Self-clearing pass (A): re-verify ONLY packages currently flagged with
	// missing files — never a blanket sweep, whose false-positive hazard (mods
	// that legitimately move or delete their own files later) the design rejects.
	// A package whose files have reappeared clears here on the next mutating run.
	changed = a.reverifyMissing()

	pending, err := a.stagedTgzPending()
	if err != nil {
		return nil, nil, false, fmt.Errorf("reconcile: %w", err)
	}
	if pending {
		return nil, nil, changed, nil // reboot hasn't happened yet
	}
	if !a.state.StagedCommitted {
		// Staged fields may have been recorded, but the tgz never went live
		// (interrupted stage). Nothing was installed: discard the intent.
		if a.stateHasStaged() {
			a.state.RollbackStaged()
			changed = true
		}
		return nil, nil, changed, nil
	}
	promos = a.state.PromoteStaged()
	if len(promos) == 0 {
		// Committed flag set but nothing staged (e.g. already promoted): clear
		// the stale identity so the guard doesn't see a phantom staging.
		a.state.RollbackStaged()
		return nil, nil, true, nil
	}
	// Post-install manifest verification (A): the staged->installed flip inferred
	// "installed" purely from the tgz vanishing, so an rcS failure or foreign tgz
	// could promote without the files landing. Existence-check each promoted
	// package's manifest, stamp VerifiedAt, and record any missing members. Never
	// refuse the promotion (the tgz IS consumed) and never change the exit code.
	now := time.Now().UTC().Format(state.TimeFormat)
	for _, pr := range promos {
		ps := a.state.Get(pr.ID)
		ps.VerifiedAt = now
		ps.MissingFiles = verifyManifest(a.paths, ps.Manifest)
		if len(ps.MissingFiles) > 0 {
			warnings = append(warnings, fmt.Sprintf("%s  missing: %s", pr.ID, strings.Join(ps.MissingFiles, ", ")))
		}
	}
	return promos, warnings, true, nil
}

// viewStaged gives a read-only command the state that the next mutating run
// will record. Read-only commands skip reconcile (B1), but the UI opens with
// `kpm search --json`: without this view it showed "reboot pending" after the
// boot that installed the package. It runs settleStaged in memory only and
// writes nothing. After a firmware change it first does in memory what
// dropOldLineStaged does on disk: if the old line's slot still holds the tgz
// that kpm staged, the new firmware never reads it, so the staging is rolled
// back. After the settle step it marks the installs that the firmware removed,
// as forgetWipedInstalls does. If settleStaged fails, the view stops there and
// the staging stays as stored. It always shows the running binary as
// kpm's own version, as seedSelf records it after any firmware change: a
// manual KoboRoot.tgz install has no staging to settle.
func (a *App) viewStaged() {
	a.viewSelfVersion()
	old, _, fwChanged := a.detectFirmwareChange()
	if fwChanged && a.oldLineStaged(old) != "" {
		a.state.RollbackStaged()
		a.viewChanged = true
	}
	_, _, changed, err := a.settleStaged()
	if err != nil {
		fmt.Fprintln(os.Stderr, "kpm:", err)
		return
	}
	a.viewChanged = a.viewChanged || changed
	// A promoted self-update holds the release tag. Show it as seedSelf
	// records it.
	a.viewSelfVersion()
	if fwChanged && len(a.forgetWipedInstalls(true)) > 0 {
		a.viewChanged = true
	}
}

// viewSelfVersion shows the running binary as kpm's own version, in memory
// only, as seedSelf records it.
func (a *App) viewSelfVersion() {
	if _, err := os.Stat(a.paths.PackageFile(selfID)); err != nil || version.Version == "dev" {
		return
	}
	if ps := a.state.Get(selfID); ps.InstalledVersion != "" && ps.InstalledVersion != version.Version {
		ps.InstalledVersion = version.Version
		a.viewChanged = true
	}
}

// reverifyMissing re-runs manifest verification for every package that currently
// carries missing files, updating its state when the set changes (files
// reappeared, or more went missing) and stamping VerifiedAt. It reports whether
// any package's state changed so the caller can save. It never logs (self-clear
// is not a WARN) and never touches clean packages, keeping the common reconcile
// path allocation-free (A).
func (a *App) reverifyMissing() bool {
	changed := false
	now := time.Now().UTC().Format(state.TimeFormat)
	for _, ps := range a.state.Packages {
		if len(ps.MissingFiles) == 0 {
			continue
		}
		missing := verifyManifest(a.paths, ps.Manifest)
		if !equalStrings(missing, ps.MissingFiles) {
			ps.MissingFiles = missing
			ps.VerifiedAt = now
			changed = true
		}
	}
	return changed
}

// equalStrings reports whether two string slices are element-wise equal.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// stagedTgzPending reports whether kpm's staged tgz is still awaiting the boot
// installer: it exists AND its content hash matches what we recorded at stage
// time. A missing tgz, or a foreign tgz in the slot, means ours was consumed. A
// stat or hash error (not "not exist") is returned so the caller can abort
// rather than guess.
func (a *App) stagedTgzPending() (bool, error) {
	fi, err := os.Stat(a.paths.StagedTgz())
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil // gone -> consumed
		}
		return false, err // transient: do not guess
	}
	if a.state.StagedSHA256 == "" {
		// A tgz is present but we recorded no identity for it (e.g. after
		// corrupt-state recovery). We can't prove it's ours, so don't promote on
		// unprovable evidence — treat as pending; the guard/unstage handle it.
		return true, nil
	}
	sum, size, err := sha256AndSize(a.paths.StagedTgz())
	if err != nil {
		return false, err
	}
	return size == a.state.StagedSize && fi.Size() == size && sum == a.state.StagedSHA256, nil
}

// stateHasStaged reports whether any package currently carries a staged version.
func (a *App) stateHasStaged() bool {
	for _, ps := range a.state.Packages {
		if ps.StagedVersion != "" {
			return true
		}
	}
	return false
}
