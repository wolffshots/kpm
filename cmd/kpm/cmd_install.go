package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"kpm/internal/config"
	"kpm/internal/registry"
	"kpm/internal/state"
	"kpm/internal/version"
)

// cmdInstall copies a package def from a cached registry into packages.d,
// provenance-stamped, after a confirm pause (§9.6). It reads caches only — never
// the network. Afterwards the package behaves exactly like a hand-added one, so
// "check"/"update" install the actual software.
func (a *App) cmdInstall(args []string) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	pin := fs.String("pin", "", "pin the installed def to an exact tag")
	installed := fs.String("installed", "", "seed installed_version for a pre-kpm install")
	yes := fs.Bool("yes", false, "write the def (required; install pauses to show it first)")
	adopt := fs.Bool("adopt", false, "take over an existing local def, preserving its pin and state")
	flags, pos := splitArgs(args, map[string]bool{"pin": true, "installed": true})
	flags, jsonMode := takeJSON(flags)
	if err := fs.Parse(flags); err != nil {
		return exitError
	}
	if len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "usage: kpm install <id> [--pin <tag>] [--installed <ver>] [--yes] [--adopt] [--json]")
		return exitError
	}
	id := pos[0]
	// failJSON emits a best-effort structured error for the UI (JSON-OUTPUT.md
	// §1/§2.3); the exit code stays authoritative.
	failJSON := func(msg string) {
		if jsonMode {
			emitMutation(nil, []jsonFailure{{ID: id, Error: msg}}, false, false, msg)
		}
	}
	if !config.ValidID(id) {
		fmt.Fprintf(os.Stderr, "kpm install: invalid package id %q\n", id)
		return exitError
	}

	// Resolve the def from cached registries (earliest in config order wins, §9.6).
	cfg, err := a.loadRegistryConfig()
	if err != nil {
		fmt.Fprintln(os.Stderr, "kpm install:", err)
		return exitError
	}
	mans, missing := a.cachedManifests(cfg)
	entries, _ := registry.Merge(mans)
	entry, ok := entries[id]
	if !ok {
		if len(missing) > 0 {
			failJSON(fmt.Sprintf("%q not found; some registries have no cache", id))
			fmt.Fprintf(os.Stderr, "kpm install: %q not found; some registries have no cache (%v) — run: kpm registry refresh\n", id, missing)
		} else {
			failJSON(fmt.Sprintf("%q not found in any registry", id))
			fmt.Fprintf(os.Stderr, "kpm install: %q not found in any registry\n", id)
		}
		return exitError
	}

	// Reject an under-specified registry def before writing it, so a registry
	// typo never produces a silently "unconfigured" package (C1).
	if missing := missingDefFields(entry.Def); len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "kpm install: %q from registry %q is missing required field(s): %s — fix the registry def\n",
			id, entry.Registry, strings.Join(missing, ", "))
		return exitError
	}

	// min_kpm gate: refuse if the running kpm is too old (§9.8). A dev build
	// skips the gate with a printed note instead of refusing everything (C9).
	if !registry.MinKpmSatisfied(version.Version, entry.Def.MinKpm) {
		if version.Version == "dev" {
			fmt.Println("(dev build: skipping min_kpm check)")
		} else {
			fmt.Fprintf(os.Stderr, "kpm install: %q requires kpm >= %s (running %s)\n", id, entry.Def.MinKpm, version.Version)
			return exitError
		}
	}

	// A tgz package needs an [fw6] build on firmware 6.x (QT6-FIRMWARE6.md
	// section 3c rule 4). Refuse it before anything is written.
	line := a.paths.Line()
	if why := entry.Def.ToPackage(id, entry.Registry, "").UnavailableReason(line); why != "" {
		msg := fmt.Sprintf("%s: %s.", id, why)
		failJSON(msg)
		fmt.Fprintln(os.Stderr, "kpm install:", msg)
		return exitError
	}

	// Guard an existing local def (§9.6).
	existing, existsErr := a.loadPackage(id)
	if existsErr != nil {
		// A present-but-unparseable def must not be silently overwritten: a
		// malformed TOML looks "absent" to loadPackage but still holds the
		// user's config. Refuse unless --adopt is explicit.
		if _, statErr := os.Stat(a.paths.PackageFile(id)); statErr == nil && !*adopt {
			fmt.Fprintf(os.Stderr, "kpm install: %q already exists but its def is unreadable — fix it, \"kpm remove %s\", or use --adopt to replace it\n", id, id)
			return exitError
		}
	}
	if existsErr == nil {
		switch {
		case existing.Registry != "" && !*adopt:
			// Idempotent re-install: if the local def is exactly this registry
			// entry (no local drift), report success so the UI's install->update
			// chain proceeds instead of dead-ending. Without this, a failed update
			// right after a successful install leaves "Install" as the only UI
			// action, and a second tap would error here forever (M1). A drifted
			// def still routes the user to sync.
			if h, herr := registry.HashDef(entry.Def); herr == nil && h == a.state.Get(id).SyncedDefSHA256 {
				fmt.Printf("%s is already installed from registry %s\n", id, existing.Registry)
				if jsonMode {
					emitMutation(nil, nil, false, false, "") // kpm wrote no def
				}
				return exitOK
			}
			failJSON(fmt.Sprintf("%q is already installed from registry %q", id, existing.Registry))
			fmt.Fprintf(os.Stderr, "kpm install: %q is already installed from registry %q — use \"kpm sync %s\" to update its def\n", id, existing.Registry, id)
			return exitError
		case existing.Registry == "" && !*adopt:
			failJSON(fmt.Sprintf("%q already exists as a hand-added package", id))
			fmt.Fprintf(os.Stderr, "kpm install: %q already exists as a hand-added package — \"kpm remove %s\" first, or use --adopt to take it over\n", id, id)
			return exitError
		}
	}

	// B: refuse an install that would put a conflicting pair on the device
	// (INTEGRITY.md §4.3). This is the earliest, most informative point — after
	// the idempotent re-install short-circuit above, before anything is written.
	// It is a HARD refusal: --yes does not override it, because the hook always
	// passes --yes, so a confirm-and-proceed design would be silently bypassed by
	// the only surface most users have. The graph is the local packages.d
	// snapshot plus the def about to be written, and it is checked in both
	// directions (§4.2).
	blockers, berr := a.installBlockers(id, entry.Def, entries)
	if berr != nil {
		failJSON(berr.Error())
		fmt.Fprintln(os.Stderr, "kpm install:", berr)
		return exitError
	}
	if len(blockers) > 0 {
		msg := fmt.Sprintf("%q %s", id, a.conflictRefusal(blockers))
		failJSON(msg)
		fmt.Fprintln(os.Stderr, "kpm install:", msg)
		return exitError
	}

	// Requires: find each requirement that has no def yet, and check that kpm
	// can register it. A refusal here, like a conflict, is hard: --yes does not
	// override it (docs/dependencies.md).
	extra, rerr := a.requirementPlan(id, entry.Def, entries)
	if rerr != nil {
		msg := fmt.Sprintf("%q %v", id, rerr)
		failJSON(msg)
		fmt.Fprintln(os.Stderr, "kpm install:", msg)
		return exitError
	}

	// Disclose a provenance change: adopting an already-registry-managed id
	// whose winning registry differs from the recorded one (C5).
	provenanceChange := ""
	if *adopt && existsErr == nil && existing.Registry != "" && existing.Registry != entry.Registry {
		provenanceChange = existing.Registry + " -> " + entry.Registry
	}

	// Decide the pin: --pin overrides; otherwise adopt preserves the local pin.
	pinVal := *pin
	if *pin == "" && *adopt && existsErr == nil {
		pinVal = existing.Pin
	}

	pkg := entry.Def.ToPackage(id, entry.Registry, pinVal)

	// Confirm pause: print the def and exit 3 unless --yes (§9.6). The firmware
	// note (D) reads the device firmware and the registry def's tested_fw — both
	// advisory, so a missing/unreadable value simply omits the line.
	// The review shows the source, forge and asset of the device's line.
	deviceFw, _ := a.paths.Firmware()
	shown := pkg.ForLine(line)
	printInstallDef(os.Stdout, id, entry.Registry, &shown, provenanceChange, deviceFw, entry.Def.TestedFwFor(line))
	if len(extra) > 0 {
		fmt.Printf("  also installs %s (required by %s)\n", strings.Join(extra, ", "), id)
	}
	if !*yes {
		// Human line before the emit: BEGIN_JSON must be the final stdout
		// line on every branch (JSON-OUTPUT.md §1).
		fmt.Println("\nRe-run with --yes to write this def.")
		failJSON("re-run with --yes to write this def")
		return exitConfirm
	}

	// kpm's own source/forge/pin live in state.json (so a self-update that
	// overwrites kpm.toml can't drop them, §10); persistDef moves them there and
	// blanks them in the def before it is written (SELF-SOURCE §5).
	// Write the requirement defs first, in install order. If one fails, the
	// package that needs it is not written, so no def ever points at a
	// requirement kpm could not register.
	for _, r := range extra {
		if err := a.writeRegistryDef(r, entries[r], ""); err != nil {
			fmt.Fprintln(os.Stderr, "kpm install:", err)
			failJSON(err.Error())
			return exitError
		}
		a.paths.Log("INSTALL", fmt.Sprintf("%s  from %s (%s), required by %s", r, entries[r].Registry, entries[r].Def.Source, id))
		fmt.Printf("installed def for %s from registry %s (required by %s)\n", r, entries[r].Registry, id)
	}
	logSource := entry.Def.Source // record the real source for the INSTALL log, pre-blank
	ps := a.state.Get(id)
	if id == selfID {
		// kpm's adoption identity → state.json, kpm.toml stays sourceless; the exact
		// write is shared with `adopt-self` (kpm-self-enrol-plan §2). It records the
		// synced def hash and preserves the existing state pin when pinVal is empty.
		if err := a.adoptSelfFromEntry(entry, pinVal); err != nil {
			fmt.Fprintln(os.Stderr, "kpm install:", err)
			return exitError
		}
	} else if err := a.writeDef(id, entry, pkg, ps); err != nil {
		fmt.Fprintln(os.Stderr, "kpm install:", err)
		return exitError
	}
	if *installed != "" {
		ps.InstalledVersion = *installed
		ps.InstalledAt = time.Now().UTC().Format(state.TimeFormat)
	}
	if err := a.state.Save(); err != nil {
		fmt.Fprintln(os.Stderr, "kpm install: state:", err)
		return exitError
	}

	verb := "INSTALL"
	a.paths.Log(verb, fmt.Sprintf("%s  from %s (%s)", id, entry.Registry, logSource))
	if *adopt {
		fmt.Printf("adopted %s from registry %s (pin and state preserved)\n", id, entry.Registry)
		if provenanceChange != "" {
			fmt.Printf("provenance: %s\n", provenanceChange)
		}
	} else {
		fmt.Printf("installed def for %s from registry %s\n", id, entry.Registry)
	}
	fmt.Printf("run \"kpm check\" then \"kpm update %s\" to fetch and stage the software\n", id)
	// install only writes the def (it does not fetch/stage the software), so
	// nothing is staged and no reboot is required (JSON-OUTPUT.md §2.3).
	if jsonMode {
		emitMutation(sortedUnion(extra, []string{id}), nil, false, false, "")
	}
	return exitOK
}

// installBlockers returns the installed-or-staged package ids that must block
// installing id, in either direction. The graph is the shared
// registry-first-with-local-fallback construction (conflictGraphFor) — the same
// one `search --json` reports on, so the UI's greyed-out Install and the CLI's
// refusal can never disagree — with the incoming registry def's own list
// overlaid, so a conflict the def only just declared is honoured before it is
// written (§4.3).
//
// An error means the answer cannot be trusted (an unreadable packages.d, or a
// def that failed to parse and is therefore invisible to the graph). The caller
// refuses rather than proceeding on a knowingly partial view (M5). Only
// Unparseable counts — see the note in cmdUpdate.
func (a *App) installBlockers(id string, def *registry.PackageDef, entries map[string]*registry.Entry) ([]string, error) {
	pkgs, err := a.loadPackages()
	if err != nil {
		return nil, fmt.Errorf("cannot check conflicts: %v", err)
	}
	if len(a.skipped.Unparseable) > 0 {
		return nil, errors.New(unreadableRefusal(a.skipped.Unparseable))
	}
	graph := conflictGraphFor(entries, pkgs)
	graph[id] = normalizeConflicts(def.Conflicts, id)
	return a.blockingConflicts(id, graph, nil), nil
}

// writeDef writes the def of a registry package to packages.d and records its
// synced def hash in ps (§9.7). kpm itself never comes here: its identity goes
// to state.json through adoptSelfFromEntry.
func (a *App) writeDef(id string, entry *registry.Entry, pkg *config.Package, ps *state.PackageState) error {
	a.persistDef(id, pkg, ps)
	if err := config.SaveReplace(a.paths.PackageFile(id), pkg); err != nil {
		return err
	}
	hash, err := registry.HashDef(entry.Def)
	if err != nil {
		return err
	}
	ps.SyncedDefSHA256 = hash
	return nil
}

// writeRegistryDef registers a requirement from its registry entry, with no
// pin. The caller saves state.
func (a *App) writeRegistryDef(id string, entry *registry.Entry, pin string) error {
	return a.writeDef(id, entry, entry.Def.ToPackage(id, entry.Registry, pin), a.state.Get(id))
}

// requirementPlan returns the requirements of id, directly or not, that kpm must
// register with it, in install order. A requirement that is already met, or
// that already has a def in packages.d, is left out: `kpm update` installs a
// registered one. An error says why kpm cannot install id with its
// requirements: a loop, a requirement that no registry offers, one that kpm
// cannot install here, or one that conflicts with the device or with the
// packages in the same install.
func (a *App) requirementPlan(id string, def *registry.PackageDef, entries map[string]*registry.Entry) ([]string, error) {
	pkgs, err := a.loadPackages()
	if err != nil {
		return nil, fmt.Errorf("cannot check requires: %v", err)
	}
	line := a.paths.Line()
	g := requiresGraphFor(entries, pkgs, line)
	g.req[id] = normalizeRequires(def.Requires, id)
	closure, err := requirementClosure(id, g)
	if err != nil {
		return nil, err
	}
	local := make(map[string]bool, len(pkgs))
	for _, p := range pkgs {
		local[p.ID] = true
	}
	conflicts := conflictGraphFor(entries, pkgs)
	conflicts[id] = normalizeConflicts(def.Conflicts, id)
	set := []string{id}
	var extra []string
	for _, r := range closure {
		if a.requirementMet(r, g, nil) || local[r] {
			continue
		}
		e := entries[r]
		if e == nil || e.Def == nil {
			return nil, fmt.Errorf("requires package %q, which no registry offers — add a registry that has it, or \"kpm add <url>\" it by hand", r)
		}
		if missing := missingDefFields(e.Def); len(missing) > 0 {
			return nil, fmt.Errorf("requires package %q, whose def in registry %q is missing required field(s): %s", r, e.Registry, strings.Join(missing, ", "))
		}
		if !registry.MinKpmSatisfied(version.Version, e.Def.MinKpm) && version.Version != "dev" {
			return nil, fmt.Errorf("requires package %q, which needs kpm >= %s (running %s)", r, e.Def.MinKpm, version.Version)
		}
		if why := e.Def.ToPackage(r, e.Registry, "").UnavailableReason(line); why != "" {
			return nil, fmt.Errorf("requires package %q, which cannot install here: %s", r, why)
		}
		if blockers := a.blockingConflicts(r, conflicts, nil); len(blockers) > 0 {
			return nil, fmt.Errorf("requires package %q, which %s", r, a.conflictRefusal(blockers))
		}
		for _, other := range set {
			if listHas(conflicts[r], other) || listHas(conflicts[other], r) {
				return nil, fmt.Errorf("requires package %q, which conflicts with %q", r, other)
			}
		}
		set = append(set, r)
		extra = append(extra, r)
	}
	return extra, nil
}

// listHas reports whether list holds s.
func listHas(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// missingDefFields returns the required def fields (source, forge, asset) that
// are empty, so install can refuse an under-specified registry entry and search
// can flag it (C1).
func missingDefFields(d *registry.PackageDef) []string {
	var missing []string
	if strings.TrimSpace(d.Source) == "" {
		missing = append(missing, "source")
	}
	if strings.TrimSpace(d.Forge) == "" {
		missing = append(missing, "forge")
	}
	if strings.TrimSpace(d.Asset) == "" {
		missing = append(missing, "asset")
	}
	return missing
}

// printInstallDef renders the def install is about to write, so the user can
// review the source, asset, min_kpm and full uninstall recipe (incl. hooks that
// run as root) before it is committed (§6/§9.6). A non-empty provenanceChange is
// disclosed as "provenance: <old> -> <new>" for an adopt that switches registry
// (C5). When both the device firmware and the def's tested_fw are known and the
// device is newer by major.minor, an advisory firmware note is appended — never
// blocking, never changing the exit code (D).
func printInstallDef(w io.Writer, id, regName string, p *config.Package, provenanceChange, deviceFw, testedFw string) {
	fmt.Fprintf(w, "install %s from registry %s:\n", id, regName)
	if provenanceChange != "" {
		fmt.Fprintf(w, "  provenance: %s\n", provenanceChange)
	}
	fmt.Fprintf(w, "  name     %s\n", p.Name)
	fmt.Fprintf(w, "  source   %s\n", p.Source)
	fmt.Fprintf(w, "  forge    %s\n", p.Forge)
	fmt.Fprintf(w, "  asset    %s\n", p.Asset)
	if p.MinKpm != "" {
		fmt.Fprintf(w, "  min_kpm  %s\n", p.MinKpm)
	}
	if p.Pin != "" {
		fmt.Fprintf(w, "  pin      %s\n", p.Pin)
	}
	// Disclose declared conflicts even when nothing is currently blocking, so a
	// user reviewing the def sees the constraint before agreeing to it (§4.6).
	for _, c := range normalizeConflicts(p.Conflicts, id) {
		fmt.Fprintf(w, "  conflicts %s\n", c)
	}
	for _, r := range normalizeRequires(p.Requires, id) {
		fmt.Fprintf(w, "  requires %s\n", r)
	}
	// The destination is the most safety-relevant thing in the whole def — it is
	// where kpm will write bulk payload as root — so it goes ABOVE the uninstall
	// recipe, where the confirm pause puts it in front of the user (§12.2).
	if i := p.Install; i != nil {
		fmt.Fprintf(w, "  install  %s  ->  %s\n", p.EffectiveInstallMethod(), i.Dest)
		if i.Root != "" {
			fmt.Fprintf(w, "    root      %s\n", i.Root)
		}
		if i.Launcher != nil {
			fmt.Fprintf(w, "    nm_file   %s\n", i.Launcher.NmFile)
		}
	}
	u := p.Uninstall
	if u.EffectiveMethod() != config.MethodManifest || u.MarkerFile != "" ||
		len(u.ExtraPaths) > 0 || len(u.PurgePaths) > 0 || len(u.KeepPaths) > 0 ||
		len(u.AllowPaths) > 0 || u.RunBefore != "" || u.RunAfter != "" {
		fmt.Fprintf(w, "  uninstall method %s\n", u.EffectiveMethod())
		if u.MarkerFile != "" {
			fmt.Fprintf(w, "    marker_file %s\n", u.MarkerFile)
		}
		printPathList(w, "extra_paths", u.ExtraPaths)
		printPathList(w, "purge_paths", u.PurgePaths)
		printPathList(w, "keep_paths", u.KeepPaths)
		printPathList(w, "allow_paths", u.AllowPaths)
		if u.RunBefore != "" {
			fmt.Fprintf(w, "    run_before %s\n", u.RunBefore)
		}
		if u.RunAfter != "" {
			fmt.Fprintf(w, "    run_after %s\n", u.RunAfter)
		}
	}
	if registry.FirmwareUntested(deviceFw, testedFw) {
		fmt.Fprintf(w, "  note     last confirmed on firmware %s; your device runs %s — it may not work\n", testedFw, deviceFw)
	}
}

func printPathList(w io.Writer, name string, paths []string) {
	for _, p := range paths {
		fmt.Fprintf(w, "    %s %s\n", name, p)
	}
}
