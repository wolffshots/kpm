package main

// json.go implements the machine-readable `--json` output mode shared by the
// UI-relevant commands (JSON-OUTPUT.md). Every command's human/progress output
// still streams to stdout exactly as before; when --json is set the final line
// of stdout is the literal marker BEGIN_JSON immediately followed by one
// compact, single-line JSON object (JSON-OUTPUT.md §1). The consumer (the
// NickelHardcover-derived hook parser) treats everything before the marker as
// log text and everything after it as JSON.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"kpm/internal/config"
	"kpm/internal/registry"
	"kpm/internal/uninstall"
	"kpm/internal/version"
)

// takeJSON splits a --json flag out of the pre-parsed flag list, returning the
// remaining flags and whether --json was present (JSON-OUTPUT.md §1). Commands
// call it after splitArgs so their existing flag validation still rejects any
// other stray flag, and commands NOT listed in §1 never call it (so --json is
// the usual unknown-flag error there).
func takeJSON(flags []string) (rest []string, jsonMode bool) {
	for _, f := range flags {
		if f == "--json" || f == "-json" {
			jsonMode = true
			continue
		}
		rest = append(rest, f)
	}
	return rest, jsonMode
}

// jsonLine writes the machine payload as the final stdout line: BEGIN_JSON then
// one compact JSON object (JSON-OUTPUT.md §1). HTML escaping is disabled so
// source/homepage URLs stay literal; a payload we built ourselves always
// marshals, but on the impossible error we still emit a structured object.
func jsonLine(v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	line := ""
	if err := enc.Encode(v); err != nil {
		line = fmt.Sprintf("BEGIN_JSON{\"error\":%q}\n", err.Error())
	} else {
		line = "BEGIN_JSON" + strings.TrimRight(buf.String(), "\n") + "\n"
	}
	if heldJSON != nil {
		*heldJSON = append(*heldJSON, line)
		return
	}
	fmt.Print(line)
}

// heldJSON keeps the payload line while progress lines are on. run() writes it
// after carryoverAfter, whose progress lines come after the command, so
// BEGIN_JSON stays the last stdout line (JSON-OUTPUT.md section 1). Nil when
// progress is off: then jsonLine writes at once, as before.
var heldJSON *[]string

// writeHeldJSON writes the held payload line and stops the hold.
func writeHeldJSON() {
	if heldJSON == nil {
		return
	}
	for _, line := range *heldJSON {
		fmt.Print(line)
	}
	heldJSON = nil
}

// jsonError emits the minimal structured-failure payload BEGIN_JSON{"error":…}
// for a command that failed before it had richer structure (JSON-OUTPUT.md §1).
func jsonError(msg string) { jsonLine(map[string]any{"error": msg}) }

// ptr returns &s, or nil when s is empty so an absent value marshals to JSON
// null (JSON-OUTPUT.md §1: unknown/absent values are null).
func ptr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ---- shared sub-objects -------------------------------------------------

type jsonStagedSummary struct {
	Count int      `json:"count"`
	IDs   []string `json:"ids"`
}

type jsonFailure struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

// stagedSummary is the global {"count","ids"} of packages carrying a pending
// staged change (JSON-OUTPUT.md §2.1).
func (a *App) stagedSummary() jsonStagedSummary {
	ids := []string{}
	for id, ps := range a.state.Packages {
		if ps.StagedVersion != "" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return jsonStagedSummary{Count: len(ids), IDs: ids}
}

// methodUninstallable reports whether an uninstall of this package would
// actually plan — the "an uninstall method exists" test of JSON-OUTPUT.md §2.1.
// It asks uninstall.Compute itself (pure, no filesystem access) rather than
// mirroring its rules, so policy refusals (e.g. a marker_file outside the
// deletable allowlist) are reflected instead of over-reported.
func methodUninstallable(u config.Uninstall, manifest []string) bool {
	_, err := uninstall.Compute(manifest, u, false)
	return err == nil
}

// ---- search (§2.1) ------------------------------------------------------

type jsonSearchPkg struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Description   *string `json:"description"`
	Homepage      *string `json:"homepage"`
	Source        string  `json:"source"`
	Registry      *string `json:"registry"`
	Installed     *string `json:"installed"`
	Pinned        *string `json:"pinned"`
	Staged        bool    `json:"staged"`
	Uninstallable bool    `json:"uninstallable"`
	MinKpm        *string `json:"min_kpm"`
	MinKpmOK      bool    `json:"min_kpm_ok"`
	HasConfig     bool    `json:"has_config"` // local snapshot declares >=1 config (CONFIG.md §4)
	// TestedFw/FwUntested are the advisory firmware-compat signal (D). TestedFw is
	// the def's curator-confirmed firmware (null when unset); FwUntested is
	// server-computed (device newer than tested by major.minor) and is false
	// whenever either firmware is unknown.
	TestedFw   *string `json:"tested_fw"`
	FwUntested bool    `json:"fw_untested"`
	// MissingFiles names manifest members that were absent at the last post-install
	// verification (A). Null when the package verified clean (or was never
	// verified); a JSON array — possibly naming a dropped .so — when files are gone.
	MissingFiles []string `json:"missing_files"`
	// IsSelf marks the one row that is kpm itself (id == selfID); SelfConfigured
	// reports whether that row's self-update is wired up (an adopted kpm resolves
	// its source from state, so self_configured honours the overlay). Every non-kpm
	// row serializes both false (bool default), so the UI can gate an "Enable
	// self-update" affordance on is_self && !self_configured (kpm-self-enrol-plan §1).
	IsSelf         bool `json:"is_self"`
	SelfConfigured bool `json:"self_configured"`
	// Conflicts is what this package's effective def declares (sorted, deduped,
	// self-reference removed); ConflictsActive is the subset that is currently
	// installed or staged on this device, in EITHER direction — non-empty means
	// installing this package is refused (INTEGRITY.md §6.1). Both are normalized
	// to [] before marshalling and are never null: unlike missing_files, where
	// absence is meaningful, a declaration list has nothing to say with null.
	// Rolling lets the UI render "Update available (release rebuilt)" instead of
	// a confusing latest -> latest.
	Conflicts       []string `json:"conflicts"`
	ConflictsActive []string `json:"conflicts_active"`
	// Requires is what this package's effective def requires (sorted, deduped,
	// self-reference removed). RequiresMissing is the subset that is not met on
	// this device. RequiredBy names the installed or staged packages that
	// require this one: non-empty means uninstall is refused
	// (docs/dependencies.md). All three are never null.
	Requires        []string `json:"requires"`
	RequiresMissing []string `json:"requires_missing"`
	RequiredBy      []string `json:"required_by"`
	Rolling         bool     `json:"rolling"`
	// InstallMethod is "tgz" or "app-tree": how this package installs. The hook
	// uses it to label the Install/Update action and to suppress reboot copy for a
	// package that installs immediately (APP-TREE.md §11.1). It is a STRING and
	// never null — there is always a method, and "" would be meaningless — so it
	// deliberately does not use ptr(), unlike description/tested_fw.
	InstallMethod string `json:"install_method"`
	// Kind is which browse tab this package belongs in: "mod" or "font" (the
	// dictionary release adds "dictionary"). It is DERIVED from the install
	// destination, not declared — there is no `kind` registry field, so no def hash
	// moves and the tab can never disagree with where the files actually go (D1).
	// A string, never null, like install_method.
	Kind string `json:"kind"`
	// Available is false for a package with no build for the firmware line of
	// the device. UnavailableReason says why, null when available. The UI shows
	// the reason in place of Install (QT6-FIRMWARE6.md section 3c rules 8, 9).
	Available         bool    `json:"available"`
	UnavailableReason *string `json:"unavailable_reason"`
	// Latest and Update are what the last check found, from state.json, as in
	// `kpm status`. So the UI shows a known update before its first Refresh.
	// The check merge of the UI replaces them. Latest is null when kpm has
	// not checked the package.
	Latest *string `json:"latest"`
	Update bool    `json:"update"`
}

// availability returns the available and unavailable_reason fields of a row.
func availability(p config.Package, line int) (bool, *string) {
	if why := p.UnavailableReason(line); why != "" {
		return false, ptr(why)
	}
	return true, nil
}

// kindMod is the kind every package with no content-dir destination reports —
// every package in the registry today.
const kindMod = "mod"

// effectiveInstall returns the [install] block to report for a row: the LOCAL
// packages.d snapshot when there is one (that is the def `update` will act on),
// else the registry def, else nil for the tgz default (APP-TREE.md §11.1).
//
// install_method and kind BOTH derive from this one result. A second precedence
// function for the second field is how the two would come to disagree about which
// def a row describes — the 0.10.0 review found that class three times.
func effectiveInstall(local *config.Package, e *registry.Entry) *config.Install {
	if local != nil {
		return local.Install
	}
	if e != nil {
		return e.Def.Install
	}
	return nil
}

// installMethodOf applies the tgz default to an effective install block.
func installMethodOf(i *config.Install) string {
	if i == nil || i.Method == "" {
		return config.MethodTgz
	}
	return i.Method
}

// kindOf derives the browse tab from where the package installs (D1).
func kindOf(i *config.Install) string {
	if c, ok := uninstall.ContentDirFor(i); ok {
		return c.Kind
	}
	return kindMod
}

type jsonRegistryFreshness struct {
	Name      string  `json:"name"`
	Refreshed *string `json:"refreshed"`
}

type jsonSearchPayload struct {
	Packages   []jsonSearchPkg         `json:"packages"`
	Staged     jsonStagedSummary       `json:"staged"`
	Registries []jsonRegistryFreshness `json:"registries"`
	// DeviceFw is the firmware kpm read from the device (null off-device or when
	// unreadable), the reference point for each package's fw_untested (D).
	DeviceFw *string `json:"device_fw"`
}

// registryFreshness renders each configured registry's name + last-refreshed
// timestamp (RFC3339, null if never), in config order (JSON-OUTPUT.md §2.1).
func (a *App) registryFreshness(cfg *registry.Config) []jsonRegistryFreshness {
	out := make([]jsonRegistryFreshness, 0, len(cfg.Registries))
	for _, r := range cfg.Registries {
		fetched := ""
		if a.state.Registries != nil {
			if rs := a.state.Registries[r.Name]; rs != nil {
				fetched = rs.LastFetched
			}
		}
		out = append(out, jsonRegistryFreshness{Name: r.Name, Refreshed: ptr(fetched)})
	}
	return out
}

// searchJSON builds and emits the browse payload (JSON-OUTPUT.md §2.1): the
// UNION of all registry entries and every locally-registered package, so the UI
// sees everything kpm manages — including installed-but-unregistered packages
// (in packages.d/state but no registry def), which carry registry:null,
// description:null. Read-only: registry cache + state only, no network, no lock.
func (a *App) searchJSON(cfg *registry.Config, entries map[string]*registry.Entry, term string) int {
	var localPkgs []*config.Package
	if pkgs, err := a.loadPackages(); err == nil {
		localPkgs = pkgs
	}
	locals := map[string]*config.Package{}
	for _, p := range localPkgs {
		locals[p.ID] = p
	}

	idset := map[string]bool{}
	for id := range entries {
		idset[id] = true
	}
	for id := range locals {
		idset[id] = true
	}
	ids := make([]string, 0, len(idset))
	for id := range idset {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	deviceFw, _ := a.paths.Firmware()
	line := a.paths.Line()

	// B: the conflict graph over the registry entries plus the local snapshot
	// (§6.1), from the SHARED construction install and update enforce with — the
	// reporting surface and the enforcing surface must be the same graph. Built
	// over every id BEFORE the term filter, because a filtered-out package can
	// still be an active blocker.
	graph := conflictGraphFor(entries, localPkgs)
	deps := requiresGraphFor(entries, localPkgs, line)

	tl := strings.ToLower(term)
	pkgs := make([]jsonSearchPkg, 0, len(ids))
	for _, id := range ids {
		e := entries[id]
		local := locals[id]
		ps := a.state.Get(id)

		var name, desc, home, source, regName, minKpm, testedFw string
		if e != nil {
			name = e.Def.Name
			desc = e.Def.Description
			home = e.Def.Homepage
			source = e.Def.Source
			regName = e.Registry
			minKpm = e.Def.MinKpm
			testedFw = e.Def.TestedFwFor(line)
		}
		if local != nil {
			if name == "" {
				name = local.Name
			}
			if source == "" {
				source = a.effectiveSource(local)
			}
			if regName == "" {
				regName = local.Registry
			}
			if minKpm == "" {
				minKpm = local.MinKpm
			}
		}
		if name == "" {
			name = id
		}

		// term filters on id or name, exactly like the human search path.
		if term != "" && !strings.Contains(strings.ToLower(id), tl) && !strings.Contains(strings.ToLower(name), tl) {
			continue
		}

		pin := ""
		if local != nil {
			pin = a.effectivePin(local)
		} else if id == selfID {
			pin = a.state.Get(selfID).Pin
		}

		// Uninstallable is driven by the LOCAL def only: cmdUninstall requires
		// loadPackage(id) to succeed, so a package that has only a registry def
		// (no local packages.d entry — e.g. after "kpm remove" left state behind)
		// is NOT uninstallable no matter what recipe the registry advertises, and
		// kpm refuses to uninstall itself (M2).
		uninstallable := false
		if local != nil && id != selfID {
			uninstallable = methodUninstallable(local.Uninstall, ps.Manifest)
		}

		// has_config is driven by the LOCAL snapshot only (like uninstallable): the
		// UI's Settings button opens the offline packages.d declarations, so a
		// registry-only package advertising configs is not yet editable (CONFIG.md §4).
		hasConfig := local != nil && len(local.Configs) > 0

		// is_self marks the kpm row; self_configured reads the state-resident source
		// overlay via a.configured, so an adopted kpm reads true even though its
		// kpm.toml is deliberately sourceless (kpm-self-enrol-plan §1, SELF-SOURCE §1).
		isSelf := id == selfID
		selfConfigured := isSelf && local != nil && a.configured(local)

		// rolling reads the effective def: the registry entry when one exists,
		// else the local snapshot — matching where `conflicts` comes from.
		rolling := false
		if e != nil {
			rolling = e.Def.EffectiveUpdateCheck() == config.UpdateCheckRolling
		} else if local != nil {
			rolling = local.EffectiveUpdateCheck() == config.UpdateCheckRolling
		}

		// One precedence decision feeds install_method and kind.
		inst := effectiveInstall(local, e)

		// Availability reads the local def when there is one (update acts on
		// it), else the registry def (install acts on it).
		var eff config.Package
		if local != nil {
			eff = *local
		} else if e != nil {
			eff = *e.Def.ToPackage(id, e.Registry, "")
		}
		available, reason := availability(eff, line)

		// The cached update, with the rules of `kpm status`.
		var latest *string
		update := false
		if local != nil && a.configured(local) {
			latest = ptr(ps.LatestSeen)
			if ps.InstalledVersion != "" && ps.StagedVersion == "" && local.AvailableOn(line) {
				if target, ok := updateTarget(local, ps, a.effectivePin(local)); ok {
					latest, update = ptr(target), true
				}
			}
		}

		pkgs = append(pkgs, jsonSearchPkg{
			ID:             id,
			Name:           name,
			Description:    ptr(desc),
			Homepage:       ptr(home),
			Source:         source,
			Registry:       ptr(regName),
			Installed:      ptr(ps.InstalledVersion),
			Pinned:         ptr(pin),
			Staged:         ps.StagedVersion != "",
			Uninstallable:  uninstallable,
			MinKpm:         ptr(minKpm),
			MinKpmOK:       registry.MinKpmSatisfied(version.Version, minKpm),
			HasConfig:      hasConfig,
			TestedFw:       ptr(testedFw),
			FwUntested:     registry.FirmwareUntested(deviceFw, testedFw),
			MissingFiles:   ps.MissingFiles,
			IsSelf:         isSelf,
			SelfConfigured: selfConfigured,

			Conflicts:       graph[id],
			ConflictsActive: a.activeConflicts(id, graph, nil),
			Requires:        reqList(deps.req[id]),
			RequiresMissing: a.unmetRequirements(id, deps, nil),
			RequiredBy:      a.dependents(id, deps),
			Rolling:         rolling,
			InstallMethod:   installMethodOf(inst),
			Kind:            kindOf(inst),

			Available:         available,
			UnavailableReason: reason,
			Latest:            latest,
			Update:            update,
		})
	}

	jsonLine(jsonSearchPayload{
		Packages:   pkgs,
		Staged:     a.stagedSummary(),
		Registries: a.registryFreshness(cfg),
		DeviceFw:   ptr(deviceFw),
	})
	return exitOK
}

// ---- doctor (DOCTOR.md / JSON-OUTPUT.md §2.5) ---------------------------
//
// This payload is a FORWARD contract: no hook consumes it yet (doctor is CLI +
// --json only in 0.9.0). It is pinned by json_test.go's golden and a shape block
// in uicontract_test.go so a Wave 3 badge can be built against a stable shape.

type jsonDoctorPkg struct {
	ID      string  `json:"id"`
	Verdict string  `json:"verdict"` // loaded|not-loaded|crashed|load-failed|unknown
	Detail  *string `json:"detail"`  // human sentence, null when none
	Plugin  *string `json:"plugin"`  // diagnosed plugin .so device path, null when non-diagnosable
	// TestedFw/FwUntested mirror search (D): the def's curator-confirmed firmware
	// and whether the device is newer by major.minor. FwUntested drives the
	// likely-cause clause appended to a bad verdict's detail.
	TestedFw   *string `json:"tested_fw"`
	FwUntested bool    `json:"fw_untested"`
	// RequiresMissing names the requirements of the package that are not met
	// on this device (docs/dependencies.md). Never null.
	RequiresMissing []string `json:"requires_missing"`
}

type jsonDoctorPayload struct {
	// DeviceFw is the firmware kpm read (null off-device or unreadable), the
	// reference point for each package's fw_untested (D).
	DeviceFw *string         `json:"device_fw"`
	Packages []jsonDoctorPkg `json:"packages"`
	// SSH is the kpm ssh row (SSH.md section 8), null when ssh was never
	// installed (no .adds/kpm/ssh/config.toml).
	SSH *jsonDoctorSSH `json:"ssh"`
}

// jsonDoctorSSH is the ssh row of `kpm doctor --json` (JSON-OUTPUT.md 2.6).
type jsonDoctorSSH struct {
	Enabled  bool   `json:"enabled"`
	Running  bool   `json:"running"`   // a server holds the pid file
	PidAlive bool   `json:"pid_alive"` // the pid of the pid file is a live process
	Port     int    `json:"port"`
	PortOpen bool   `json:"port_open"` // a socket listens on the port (/proc/net, else a local connect)
	Detail   string `json:"detail"`    // "" when all is well, else the problems
}

// ---- config list / show (CONFIG.md §3.3) --------------------------------
//
// These payloads are the forward contract the Nickel ConfigDialog (Phase 2)
// will be built against — pinned here in json_test.go/uicontract_test.go so the
// hook has a stable shape to render before the .cc code exists.

type jsonConfigFile struct {
	Name        string  `json:"name"`
	Path        string  `json:"path"`
	Format      string  `json:"format"`
	Reload      string  `json:"reload"`
	Exists      bool    `json:"exists"`
	CanCreate   bool    `json:"can_create"`
	Editable    bool    `json:"editable"`
	HasTemplate bool    `json:"has_template"` // a seed template is declared (`config init` — CONFIG.md §3.x)
	Description *string `json:"description"`
}

type jsonConfigListPayload struct {
	ID      string           `json:"id"`
	Configs []jsonConfigFile `json:"configs"`
}

type jsonConfigShowFile struct {
	Name        string `json:"name"`
	Format      string `json:"format"`
	Reload      string `json:"reload"`
	Exists      bool   `json:"exists"`
	HasTemplate bool   `json:"has_template"` // a seed template is declared (`config init` — CONFIG.md §3.x)
}

// jsonConfigEntry is one row of a show payload. key is null for text lines
// (they are addressed by line, not key); section is "" for text and for global
// ini keys. For a sensitive entry the real value IS included — the UI needs it to
// edit and masks display itself; --json is the only surface a token appears on
// (CONFIG.md §3.3).
type jsonConfigEntry struct {
	Section   string  `json:"section"`
	Key       *string `json:"key"`
	Line      int     `json:"line"`
	Value     string  `json:"value"`
	Sensitive bool    `json:"sensitive"`
}

type jsonConfigShowPayload struct {
	ID        string             `json:"id"`
	File      jsonConfigShowFile `json:"file"`
	Entries   []jsonConfigEntry  `json:"entries"`
	Truncated bool               `json:"truncated"`
}

// ---- check (§2.2) -------------------------------------------------------

type jsonCheckPkg struct {
	ID        string  `json:"id"`
	Installed *string `json:"installed"`
	Latest    *string `json:"latest"`
	Update    bool    `json:"update"`
	Pinned    *string `json:"pinned"`
	Error     *string `json:"error"`
}

type jsonCheckPayload struct {
	Packages []jsonCheckPkg `json:"packages"`
	Checked  string         `json:"checked"`
}

// ---- mutations: install / update / uninstall (§2.3) ---------------------

// jsonSkip is one entry of the mutation payload's `skipped` array: a package the
// command deliberately did not act on for a reason that a retry cannot change.
type jsonSkip struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

type jsonMutation struct {
	Changed        []string      `json:"changed"`
	Failed         []jsonFailure `json:"failed"`
	Staged         bool          `json:"staged"`
	RebootRequired bool          `json:"reboot_required"`
	// Skipped names packages left alone for a PERMANENT reason — currently only
	// a conflict refusal during `update --all` (INTEGRITY.md §4.3). It is not an
	// error: it never enters `failed` and never changes the exit code, because a
	// retry cannot clear it and an otherwise-successful run must not be reported
	// as failed. `omitempty` keeps every other command's payload byte-identical.
	Skipped []jsonSkip `json:"skipped,omitempty"`
	Error   string     `json:"error,omitempty"`
}

// emitMutation writes the shared install/update/uninstall payload (§2.3),
// normalizing nil slices to [] so they never marshal as null.
func emitMutation(changed []string, failed []jsonFailure, staged, reboot bool, errMsg string) {
	emitMutationWithSkips(changed, failed, nil, staged, reboot, errMsg)
}

// emitMutationWithSkips is emitMutation plus the §4.3 skip list. Only `update`
// produces skips, so every other caller goes through emitMutation.
func emitMutationWithSkips(changed []string, failed []jsonFailure, skipped []jsonSkip, staged, reboot bool, errMsg string) {
	if changed == nil {
		changed = []string{}
	}
	if failed == nil {
		failed = []jsonFailure{}
	}
	jsonLine(jsonMutation{Changed: changed, Failed: failed, Staged: staged,
		RebootRequired: reboot, Skipped: skipped, Error: errMsg})
}

type jsonUnstage struct {
	Unstaged bool     `json:"unstaged"`
	IDs      []string `json:"ids"`
}

// ---- registry refresh / list (§2.4) -------------------------------------

type jsonRefreshed struct {
	Name     string `json:"name"`
	Packages int    `json:"packages"`
}

type jsonRegFailure struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

type jsonRegRefreshPayload struct {
	Refreshed []jsonRefreshed  `json:"refreshed"`
	Failed    []jsonRegFailure `json:"failed"`
}

type jsonRegListEntry struct {
	Name      string  `json:"name"`
	URL       string  `json:"url"`
	Ref       string  `json:"ref"`
	Path      string  `json:"path"`
	Forge     string  `json:"forge"`
	Refreshed *string `json:"refreshed"`
}

type jsonRegListPayload struct {
	Registries []jsonRegListEntry `json:"registries"`
}

// ---- list / status / version (§2.4) -------------------------------------

type jsonListPkg struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Installed *string `json:"installed"`
	Pinned    *string `json:"pinned"`
	Source    string  `json:"source"`
	Registry  *string `json:"registry"`
	// Available and UnavailableReason as in jsonSearchPkg.
	Available         bool    `json:"available"`
	UnavailableReason *string `json:"unavailable_reason"`
}

type jsonListPayload struct {
	Packages []jsonListPkg `json:"packages"`
}

type jsonStatusPkg struct {
	ID        string  `json:"id"`
	Installed *string `json:"installed"`
	Staged    *string `json:"staged"`
	Latest    *string `json:"latest"`
	Pinned    *string `json:"pinned"`
	State     string  `json:"state"` // unconfigured|staged|unavailable|update-available|up-to-date
	// MissingFiles names manifest members absent at the last post-install
	// verification (A): null when the package verified clean (or was never
	// verified), a JSON array when files are gone. Same shape as jsonSearchPkg.
	MissingFiles []string `json:"missing_files"`
	// ConflictsActive has the same semantics as jsonSearchPkg's, but is computed
	// from the LOCAL packages.d snapshot only — statusJSON loads no registry
	// caches, mirroring the existing local-only rule for uninstallable and
	// has_config (INTEGRITY.md §6.2). Never null.
	ConflictsActive []string `json:"conflicts_active"`
	// Requires, RequiresMissing and RequiredBy mirror jsonSearchPkg's, from the
	// local packages.d snapshot only. Never null.
	Requires        []string `json:"requires"`
	RequiresMissing []string `json:"requires_missing"`
	RequiredBy      []string `json:"required_by"`
	// InstallMethod mirrors jsonSearchPkg's: "tgz" | "app-tree", a string, never
	// null. statusJSON reads only the local snapshot, which is the right source
	// for an installed package anyway (APP-TREE.md §11.1).
	InstallMethod string `json:"install_method"`
}

type jsonStatusPayload struct {
	Version  string            `json:"version"`
	Checked  *string           `json:"checked"`
	Packages []jsonStatusPkg   `json:"packages"`
	Staged   jsonStagedSummary `json:"staged"`
	// FirmwareLine is 4 (Qt 5) or 6 (Qt 6), the line kpm acts on
	// (QT6-FIRMWARE6.md section 3a).
	FirmwareLine int `json:"firmware_line"`
}

type jsonVersion struct {
	Version string  `json:"version"`
	Commit  *string `json:"commit"`
}

// statusJSON mirrors the human status output as flat structured fields
// (JSON-OUTPUT.md §2.4): kpm version, last-check time, per-package one-liners,
// and the global staged summary. Read-only (loads packages + state, no writes).
func (a *App) statusJSON() int {
	pkgs, err := a.loadPackages()
	if err != nil {
		jsonError(err.Error())
		return exitError
	}
	graph := localConflictGraph(pkgs)
	line := a.paths.Line()
	deps := requiresGraphFor(nil, pkgs, line)
	out := make([]jsonStatusPkg, 0, len(pkgs))
	for _, p := range pkgs {
		ps := a.state.Get(p.ID)
		target, avail := updateTarget(p, ps, a.effectivePin(p))
		st := "up-to-date"
		var latest *string
		switch {
		case !a.configured(p):
			st = "unconfigured"
		case ps.StagedVersion != "":
			st = "staged"
		case !p.AvailableOn(line):
			// No build for this firmware line: update skips it, so the
			// latest_seen of the old line is no update.
			st = "unavailable"
		case avail:
			st = "update-available"
			latest = ptr(target)
		}
		if latest == nil && a.configured(p) {
			latest = ptr(ps.LatestSeen)
		}
		out = append(out, jsonStatusPkg{
			ID:              p.ID,
			Installed:       ptr(ps.InstalledVersion),
			Staged:          ptr(ps.StagedVersion),
			Latest:          latest,
			Pinned:          ptr(a.effectivePin(p)),
			State:           st,
			MissingFiles:    ps.MissingFiles,
			ConflictsActive: a.activeConflicts(p.ID, graph, nil),
			Requires:        reqList(deps.req[p.ID]),
			RequiresMissing: a.unmetRequirements(p.ID, deps, nil),
			RequiredBy:      a.dependents(p.ID, deps),
			InstallMethod:   p.EffectiveInstallMethod(),
		})
	}
	jsonLine(jsonStatusPayload{
		Version:      version.Version,
		Checked:      ptr(a.state.LastCheck),
		Packages:     out,
		Staged:       a.stagedSummary(),
		FirmwareLine: a.paths.Line(),
	})
	return exitOK
}

// reqList returns list, or an empty slice for nil, so a JSON array never
// marshals null.
func reqList(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}
