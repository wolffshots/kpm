// Package config handles packages.d/*.toml: the on-disk package definitions,
// their load/save, and parsing of "kpm add" URLs into those definitions.
package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// Forge identifiers.
const (
	ForgeGitHub  = "github"
	ForgeForgejo = "forgejo"
)

// DefaultAsset is used when the user does not pass --asset.
const DefaultAsset = "KoboRoot.tgz"

// Uninstall methods.
const (
	MethodManifest     = "manifest"
	MethodMarker       = "marker"
	MethodMarkerRemove = "marker-remove"
)

// Update-check modes (INTEGRITY.md §3). Empty means the default, "tag" — see
// EffectiveUpdateCheck. The zero value is NEVER materialized into a stored def:
// a def that omits the key must hash identically to one that does, or every
// package reads as permanently drifted (INTEGRITY.md §2.2 hazard 1).
const (
	UpdateCheckTag     = "tag"
	UpdateCheckRolling = "rolling"
)

// NormalizeTag strips a single leading "v" so "v1.2.0" and "1.2.0" name the
// same release. It is the one place that rule lives: tagsEqual and the
// checksums lookup both delegate here (INTEGRITY.md §5.2).
func NormalizeTag(tag string) string { return strings.TrimPrefix(tag, "v") }

// sha256HexLen is the length of a hex-encoded SHA-256 digest.
const sha256HexLen = 64

// NormalizeChecksum trims a declared checksum and strips an optional "sha256:"
// prefix (case-insensitive). §5.5 steers a curator straight at GitHub's asset
// digest, which is published in exactly that `sha256:<hex>` form — pasting it
// verbatim used to fail validation and take the WHOLE package out of the
// registry, silently. It normalizes at USE only: the stored bytes are untouched,
// so HashDef is unaffected and a def can never read as drifted for this.
func NormalizeChecksum(s string) string {
	s = strings.TrimSpace(s)
	const prefix = "sha256:"
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		s = strings.TrimSpace(s[len(prefix):])
	}
	return strings.ToLower(s)
}

// isSHA256Hex reports whether s is exactly 64 hex characters (either case).
func isSHA256Hex(s string) bool {
	if len(s) != sha256HexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// Uninstall is the per-package [uninstall] table (UNINSTALL.md §2). All fields
// are optional; a bad block only surfaces errors when "kpm uninstall" runs, so
// registration/check/update never fail on it.
type Uninstall struct {
	Method      string   `toml:"method"`       // "manifest" (default) | "marker" | "marker-remove"
	ExtraPaths  []string `toml:"extra_paths"`  // always-delete software artifacts
	PurgePaths  []string `toml:"purge_paths"`  // user data/config; deleted only with --purge
	KeepPaths   []string `toml:"keep_paths"`   // subtract from the deletion set
	AllowPaths  []string `toml:"allow_paths"`  // per-package allowlist extension (§4)
	MarkerFile  string   `toml:"marker_file"`  // method="marker": file to create; "marker-remove": file to delete
	NeedsReboot *bool    `toml:"needs_reboot"` // nil => default (true for the marker methods, else false)
	RunBefore   string   `toml:"run_before"`   // /bin/sh -c before removal; nonzero aborts
	RunAfter    string   `toml:"run_after"`    // /bin/sh -c after removal; nonzero is WARN
}

// EffectiveMethod returns Method with the default ("manifest") applied.
func (u Uninstall) EffectiveMethod() string {
	if u.Method == "" {
		return MethodManifest
	}
	return u.Method
}

// RebootRequired reports whether removal needs a reboot to complete: the
// explicit needs_reboot if set, otherwise true for the marker methods (the
// package only acts on its trigger at the next boot — MARKER-REMOVE §1).
func (u Uninstall) RebootRequired() bool {
	if u.NeedsReboot != nil {
		return *u.NeedsReboot
	}
	m := u.EffectiveMethod()
	return m == MethodMarker || m == MethodMarkerRemove
}

// Validate checks the method and marker constraints. Path-policy validation of
// allow_paths lives in internal/uninstall (it needs the denylist). Called only
// at uninstall time so a bad block never breaks other commands.
func (u Uninstall) Validate() error {
	m := u.EffectiveMethod()
	switch m {
	case MethodManifest, MethodMarker, MethodMarkerRemove:
	default:
		return fmt.Errorf("invalid uninstall method %q (want %q, %q, or %q)", u.Method, MethodManifest, MethodMarker, MethodMarkerRemove)
	}
	if (m == MethodMarker || m == MethodMarkerRemove) && strings.TrimSpace(u.MarkerFile) == "" {
		return fmt.Errorf("uninstall method %q requires marker_file", m)
	}
	return nil
}

// Install methods (APP-TREE.md §2). The default is MethodTgz: a package stages a
// KoboRoot.tgz that rcS unpacks at the next boot, which is every def written
// before 0.11.0.
const (
	MethodTgz     = "tgz"      // default: stage a KoboRoot.tgz for rcS
	MethodAppTree = "app-tree" // kpm extracts a directory tree from the release zip
	MethodFile    = "file"     // kpm places the release asset itself, unchanged, at dest
)

// MaxNmEntry caps a launcher drop-in body (4 KiB). NickelMenu configs are a
// handful of short lines; this is a hostile-registry bound, not a real limit.
const MaxNmEntry = 4 * 1024

// Launcher is the [install.launcher] sub-table: the NickelMenu drop-in kpm
// writes so an app-tree package is launchable after install (APP-TREE.md §8).
type Launcher struct {
	NmFile  string `toml:"nm_file"`  // device-absolute; must be under /mnt/onboard/.adds/nm
	NmEntry string `toml:"nm_entry"` // literal drop-in body
}

// Install is the per-package [install] table (APP-TREE.md §2). A nil *Install
// means the default tgz shape — every def written before 0.11.0.
//
// The POINTER is mandatory, not stylistic. Uninstall is a value field with no
// omitempty, so every def already encodes an (empty) [uninstall] table. A value
// Install would add an empty [install] table to the canonical encoding of EVERY
// def and change EVERY synced_def_sha256 — the false-drift bug fixed in 0.5.0,
// which would make sync skip every package forever. registry.HashDef's
// TestHashDefNilInstallUnchanged pins that a nil *Install emits nothing.
type Install struct {
	Method   string    `toml:"method"`             // "tgz" (default) | "app-tree" | "file"
	Root     string    `toml:"root,omitempty"`     // zip prefix to extract ("" = whole zip)
	Dest     string    `toml:"dest"`               // device-absolute dir Root lands in; for "file", the full file path
	Launcher *Launcher `toml:"launcher,omitempty"` // optional NickelMenu registration
}

// Clone deep-copies an Install (including its Launcher), so a registry def and
// the local packages.d snapshot never share the pointer — a mutation on one
// would silently alter the other's hash input (APP-TREE.md §12.2).
func (i *Install) Clone() *Install {
	if i == nil {
		return nil
	}
	out := *i
	if i.Launcher != nil {
		l := *i.Launcher
		out.Launcher = &l
	}
	return &out
}

// IsZero reports whether an Install carries no information at all, so a registry
// that writes a bare `[install]` table normalizes to nil and hashes identically
// to omitting it (APP-TREE.md §12.1).
func (i *Install) IsZero() bool {
	return i == nil || (i.Method == "" && i.Root == "" && i.Dest == "" && i.Launcher == nil)
}

// Validate checks the method enum, the root shape, and the launcher body. The
// PATH POLICY for dest and nm_file lives in internal/uninstall (it needs the
// denylist), exactly as Uninstall.Validate defers allow_paths — so the end-to-end
// check every call site uses is uninstall.ValidateInstallDecl, never this alone.
func (i Install) Validate() error {
	method := i.Method
	if method == "" {
		method = MethodTgz
	}
	switch method {
	case MethodTgz, MethodAppTree, MethodFile:
	default:
		return fmt.Errorf("invalid install method %q (want %q, %q or %q)", i.Method, MethodTgz, MethodAppTree, MethodFile)
	}
	if (method == MethodAppTree || method == MethodFile) && strings.TrimSpace(i.Dest) == "" {
		return fmt.Errorf("install method %q requires dest", method)
	}
	// A file asset is placed whole: there is no tree to take a root from, and no
	// program to launch.
	if method == MethodFile && (i.Root != "" || i.Launcher != nil) {
		return fmt.Errorf("install method %q takes no root and no launcher", MethodFile)
	}
	if err := ValidateInstallRoot(i.Root); err != nil {
		return err
	}
	return i.Launcher.validate()
}

// ValidateInstallRoot checks the zip-prefix shape: a slash-separated relative
// path with no ".." segment and no trailing "/". "" (the whole zip) is valid.
// Backslash is rejected here as it is in the extractor: on the Linux target it is
// a filename byte, on a Windows host a separator, and a prefix that means two
// things is a prefix kpm must not accept (APP-TREE.md §5.1 rule 1).
//
// Exported so internal/apptree re-checks the root it is handed immediately before
// using it, against this ONE implementation. The local packages.d snapshot is
// user-editable, so the parse-time check is not the last word.
func ValidateInstallRoot(root string) error {
	if root == "" {
		return nil
	}
	bad := strings.HasPrefix(root, "/") || strings.HasSuffix(root, "/") ||
		strings.Contains(root, "\\") || strings.TrimSpace(root) != root
	if !bad {
		for _, seg := range strings.Split(root, "/") {
			if seg == ".." || seg == "" {
				bad = true
				break
			}
		}
	}
	if bad {
		return fmt.Errorf(`install root %q must be a relative path without ".." or a trailing "/"`, root)
	}
	return nil
}

// validate checks the launcher body: both fields required, a bounded, non-binary
// drop-in, and the PLAN.md §8 rule that a menu_item label must not contain ':'.
// A nil launcher (the common case) is valid.
func (l *Launcher) validate() error {
	if l == nil {
		return nil
	}
	if strings.TrimSpace(l.NmFile) == "" || strings.TrimSpace(l.NmEntry) == "" {
		return fmt.Errorf("install launcher requires nm_file and nm_entry")
	}
	if len(l.NmEntry) > MaxNmEntry {
		return fmt.Errorf("install launcher nm_entry is %d bytes, over the %d-byte limit", len(l.NmEntry), MaxNmEntry)
	}
	if strings.IndexByte(l.NmEntry, 0) >= 0 {
		return fmt.Errorf("install launcher nm_entry contains a NUL byte (binary), refusing")
	}
	for n, raw := range strings.Split(strings.ReplaceAll(l.NmEntry, "\r\n", "\n"), "\n") {
		if err := checkMenuItemLine(strings.TrimSpace(raw), n+1); err != nil {
			return err
		}
	}
	return nil
}

// nmActionRE matches a NickelMenu action identifier: the cmd_/dbg_/nickel_
// families plus the three standalone actions (power, skip, kfmon, and kfmon's
// kfmon_id variant, which the families already cover).
//
// It is a shape rather than an enumeration so a NickelMenu release that adds an
// action to an existing family does not invalidate a valid registry entry — but
// the shape is anchored to the family PREFIX, because a bare [a-z][a-z0-9_]*
// was not narrow enough to do the job it exists for. This check detects a ':' in
// the label by its consequence: the label's tail lands in the action slot. With
// the loose shape, `menu_item:main:ko:reader:cmd_spawn:exec /x` passed — "reader"
// is a plausible identifier — and NickelMenu, which reads exactly the same field
// as the action, then rejected the user's WHOLE menu config, every other
// package's entries included.
var nmActionRE = regexp.MustCompile(`^(cmd|dbg|nickel)_[a-z0-9_]+$|^(power|skip|kfmon)$`)

// checkMenuItemLine enforces PLAN.md §8 on one line: NickelMenu splits a
// menu_item into menu_item:location:label:action:arg, so a ':' inside the LABEL
// silently shifts every later field and breaks the whole config (res/nm-config
// carries the same warning; build/package.go asserts it for kpm's own drop-in).
//
// A colon in the label is not directly observable — ':' IS the separator — so it
// is detected by its consequence: the field that lands in the action position
// stops looking like an action identifier. That check is exact for the failure
// mode ("KOReader: the reader" puts " the reader" in the action slot) and stays
// forward-compatible with actions NickelMenu has not shipped yet. A line with
// fewer than five fields cannot parse as a menu_item at all and is refused the
// same way. Non-menu_item lines (comments, chain_success continuations) pass.
func checkMenuItemLine(line string, n int) error {
	if !strings.HasPrefix(line, "menu_item") {
		return nil
	}
	fields := strings.SplitN(line, ":", 5)
	if len(fields) == 5 && nmActionRE.MatchString(strings.TrimSpace(fields[3])) {
		return nil
	}
	return fmt.Errorf("install launcher nm_entry line %d: a menu_item label must not contain ':' (NickelMenu field separator)", n)
}

// Config formats (CONFIG.md §2). Only ini and text are editable in this
// release; env/keyvalue are reserved for a future additive extension and are
// deliberately rejected by Validate for now (forward-compat: bump min_kpm when a
// new format is added).
const (
	FormatINI  = "ini"
	FormatText = "text"
)

// Config reload modes (CONFIG.md §2). Empty means auto (see EffectiveReload).
const (
	ReloadAuto   = "auto"
	ReloadReboot = "reboot"
)

// MaxTemplate caps a config declaration's seed template (16 KiB). A template is
// starter content a mod ships so `kpm config init` can create the file from an
// example; these are short hand-authored files, not data blobs (CONFIG.md §2).
const MaxTemplate = 16 * 1024

// ModConfig is one [[configs]] entry: a config file a package declares so kpm
// can view and edit it on-device (CONFIG.md §2). All fields are optional except
// name/path/format. Like Uninstall, a bad block only surfaces errors when
// "kpm config" runs, so registration/check/update never fail on it.
type ModConfig struct {
	Name          string   `toml:"name"`                     // display label + CLI/UI selector (unique per package)
	Path          string   `toml:"path"`                     // device-absolute path; must pass the uninstall path policy
	Format        string   `toml:"format"`                   // "ini" | "text" (env/keyvalue reserved)
	Reload        string   `toml:"reload,omitempty"`         // "auto" (default) | "reboot"
	Create        bool     `toml:"create,omitempty"`         // create the file on first edit when missing
	SensitiveKeys []string `toml:"sensitive_keys,omitempty"` // keys whose values are masked in human output/logs
	Description   string   `toml:"description,omitempty"`    // one-liner for the UI; presentational
	Template      string   `toml:"template,omitempty"`       // starter content for `kpm config init` (CONFIG.md §2)
}

// Createable reports whether `kpm config init`/`config set` may create this
// file when it is missing: either create=true (seed from empty) or a template is
// declared (seed from the example). Mirrors EffectiveReload's derived-getter style.
func (c ModConfig) Createable() bool { return c.Create || c.Template != "" }

// EffectiveReload returns Reload with the default ("auto") applied.
func (c ModConfig) EffectiveReload() string {
	if c.Reload == "" {
		return ReloadAuto
	}
	return c.Reload
}

// RebootRequired reports whether an edit to this config needs a reboot to take
// effect (reload == "reboot") — feeds the reboot_required JSON field (CONFIG.md §3).
func (c ModConfig) RebootRequired() bool { return c.EffectiveReload() == ReloadReboot }

// IsSensitive reports whether key is listed in sensitive_keys (case-insensitive);
// such values are masked in human output and logs but never in --json (CONFIG.md §2).
func (c ModConfig) IsSensitive(key string) bool {
	for _, k := range c.SensitiveKeys {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// Validate checks a single declaration's format and required fields. Path-policy
// validation lives in internal/uninstall (it needs the denylist), mirroring how
// Uninstall.Validate defers allow_paths policy. Called at parse/sync time and
// before every read/write so a bad block never breaks other commands.
func (c ModConfig) Validate() error {
	if strings.TrimSpace(c.Name) == "" {
		return fmt.Errorf("config declaration requires name")
	}
	// The name doubles as the CLI/UI selector, passed as a bare argv token. A name
	// that parses as an integer would be hijacked by 1-based-index selection (so it
	// could silently resolve to the wrong file), and a name starting with "-" would
	// be eaten by flag parsing — same reasoning as ValidID for package ids. Reject
	// both at declaration time so a def can never carry an unusable selector.
	trimmedName := strings.TrimSpace(c.Name)
	if _, err := strconv.Atoi(trimmedName); err == nil {
		return fmt.Errorf("config name %q must not be a number (it would collide with index selection)", c.Name)
	}
	if strings.HasPrefix(trimmedName, "-") {
		return fmt.Errorf("config name %q must not start with '-'", c.Name)
	}
	if strings.TrimSpace(c.Path) == "" {
		return fmt.Errorf("config %q requires path", c.Name)
	}
	switch c.Format {
	case FormatINI, FormatText:
	default:
		return fmt.Errorf("config %q has invalid format %q (want %q or %q)", c.Name, c.Format, FormatINI, FormatText)
	}
	switch c.Reload {
	case "", ReloadAuto, ReloadReboot:
	default:
		return fmt.Errorf("config %q has invalid reload %q (want %q or %q)", c.Name, c.Reload, ReloadAuto, ReloadReboot)
	}
	// A seed template is bounded and text: an oversized or NUL-bearing template is
	// dropped at parse like a bad format/path, so it can never reach the seed
	// engine (CONFIG.md §2). The 16 KiB cap keeps registry defs small.
	if len(c.Template) > MaxTemplate {
		return fmt.Errorf("config %q template is %d bytes, over the %d-byte limit", c.Name, len(c.Template), MaxTemplate)
	}
	if strings.IndexByte(c.Template, 0) >= 0 {
		return fmt.Errorf("config %q template contains a NUL byte (binary), refusing", c.Name)
	}
	return nil
}

// ValidateConfigs validates every declaration and enforces name uniqueness
// (case-insensitive) across the slice — the name is the CLI/UI selector, so two
// configs sharing a name are ambiguous (CONFIG.md §2).
func ValidateConfigs(cfgs []ModConfig) error {
	seen := map[string]bool{}
	for _, c := range cfgs {
		if err := c.Validate(); err != nil {
			return err
		}
		key := strings.ToLower(strings.TrimSpace(c.Name))
		if seen[key] {
			return fmt.Errorf("duplicate config name %q", c.Name)
		}
		seen[key] = true
	}
	return nil
}

// Package is one packages.d/<id>.toml file.
type Package struct {
	Name     string `toml:"name"`
	Source   string `toml:"source"`   // host/owner/repo
	Forge    string `toml:"forge"`    // "github" | "forgejo"
	Asset    string `toml:"asset"`    // release asset name; glob allowed
	Pin      string `toml:"pin"`      // empty = latest; else exact tag
	Registry string `toml:"registry"` // provenance: source registry name; absent on hand-added
	MinKpm   string `toml:"min_kpm"`  // optional minimum kpm version (REGISTRY.md §2)

	// UpdateCheck opts a package into rolling-release detection: "" (default,
	// meaning "tag") or "rolling" (INTEGRITY.md §3). Read through
	// EffectiveUpdateCheck — the default is never stored.
	UpdateCheck string `toml:"update_check,omitempty"`
	// Conflicts names package ids that cannot be installed alongside this one.
	// The relation is treated as symmetric: kpm checks both directions, so a
	// curator declares it once (INTEGRITY.md §4.2).
	Conflicts []string `toml:"conflicts,omitempty"`
	// Requires names package ids that must be installed for this one to work.
	// The relation is one way: kpm registers and installs each requirement first,
	// and refuses to uninstall a package that an installed package requires
	// (DEPENDENCIES.md).
	Requires []string `toml:"requires,omitempty"`
	// Checksums maps a release tag to the curator-attested lowercase sha256 of
	// that release's asset, verified at download time (INTEGRITY.md §5). An
	// absent tag is simply unverified.
	Checksums map[string]string `toml:"checksums,omitempty"`

	// Install is the optional [install] table (APP-TREE.md §2): how kpm puts this
	// package on the device. NIL means the default tgz shape. The pointer +
	// omitempty is load-bearing — see the type's doc comment.
	Install *Install `toml:"install,omitempty"`

	// Fw6 is the optional [fw6] table: the build for firmware 6.x
	// (QT6-FIRMWARE6.md section 3c). A pointer with omitempty, for the same
	// reason as Install: a def without the table must hash as before.
	Fw6 *Fw6 `toml:"fw6,omitempty"`

	// BuiltinFw6 is set when firmware 6.x has the function of the package built
	// in. The text says what replaces it. On 6.x the package is not available,
	// also with an [fw6] table, and kpm uninstalls it (QT6-FIRMWARE6.md section
	// 3g). A top-level key, so kpm 0.13 and 0.14 ignore it and keep the def.
	BuiltinFw6 string `toml:"builtin_fw6,omitempty"`

	Uninstall Uninstall   `toml:"uninstall"`
	Configs   []ModConfig `toml:"configs,omitempty"` // editable config declarations (CONFIG.md §2)

	// ID is the filename stem; not serialized into the TOML body.
	ID string `toml:"-"`
}

// The firmware lines (QT6-FIRMWARE6.md section 3a). Line 4 is Qt 5, line 6 is
// Qt 6. internal/device detects the line of a device.
const (
	Line4 = 4
	Line6 = 6
)

// Unavailable6 is the reason a package cannot install on firmware 6.x: a tgz
// package with no [fw6] table (QT6-FIRMWARE6.md section 3c rule 4).
const Unavailable6 = "no build for firmware 6.x"

// DefaultAsset6 is the asset `kpm add` writes into the [fw6] table on firmware
// 6.x (QT6-FIRMWARE6.md section 3c rule 6).
const DefaultAsset6 = "Kobo.tgz"

// Fw6 is the [fw6] table of a def: the build of the package for firmware 6.x
// (QT6-FIRMWARE6.md section 3c). Source and Forge default to the base values.
// Asset is required. Checksums apply to this asset only. TestedFw is
// registry-only, like the base tested_fw: it is not hashed and not projected.
type Fw6 struct {
	Source    string            `toml:"source,omitempty"`
	Forge     string            `toml:"forge,omitempty"`
	Asset     string            `toml:"asset"`
	TestedFw  string            `toml:"tested_fw,omitempty"`
	Checksums map[string]string `toml:"checksums,omitempty"`
}

// Clone copies an Fw6 and its checksums map, so a registry def and a local
// package never share them (the Install.Clone rule).
func (f *Fw6) Clone() *Fw6 {
	if f == nil {
		return nil
	}
	out := *f
	if f.Checksums != nil {
		out.Checksums = make(map[string]string, len(f.Checksums))
		for k, v := range f.Checksums {
			out.Checksums[k] = v
		}
	}
	return &out
}

// Validate checks the [fw6] table. A nil table is valid.
func (f *Fw6) Validate() error {
	if f == nil {
		return nil
	}
	if strings.TrimSpace(f.Asset) == "" {
		return fmt.Errorf("fw6 requires asset")
	}
	if f.Source != "" && !SourceConfigured(f.Source) {
		return fmt.Errorf("fw6 source must be host/owner/repo, got %q", f.Source)
	}
	switch f.Forge {
	case "", ForgeGitHub, ForgeForgejo:
	default:
		return fmt.Errorf("fw6 forge %q is not %q or %q", f.Forge, ForgeGitHub, ForgeForgejo)
	}
	if err := ValidateChecksums(f.Checksums); err != nil {
		return fmt.Errorf("fw6 %w", err)
	}
	return nil
}

// ForLine returns the package with the source, forge, asset and checksums of
// the firmware line (QT6-FIRMWARE6.md section 3c rule 3). On line 6 with an
// [fw6] table, the table values replace the base values. Else it returns p as
// it is. The result is for the forge and download path only: never save it.
func (p Package) ForLine(line int) Package {
	if line != Line6 || p.Fw6 == nil {
		return p
	}
	if p.Fw6.Source != "" {
		p.Source = p.Fw6.Source
	}
	if p.Fw6.Forge != "" {
		p.Forge = p.Fw6.Forge
	}
	p.Asset = p.Fw6.Asset
	p.Checksums = p.Fw6.Checksums
	return p
}

// AvailableOn reports whether the package can install on the firmware line. On
// line 6 a tgz package needs an [fw6] table. The app-tree and file methods
// write to the user partition, so they install on both lines. A package that
// firmware 6.x has built in is never available on line 6.
func (p Package) AvailableOn(line int) bool {
	return p.UnavailableReason(line) == ""
}

// UnavailableReason returns why the package cannot install on the firmware
// line, or "" when it can.
func (p Package) UnavailableReason(line int) string {
	switch {
	case line != Line6:
		return ""
	case p.BuiltinFw6 != "":
		return "built into firmware 6.x: " + p.BuiltinFw6
	case p.InstallsLive() || p.Fw6 != nil:
		return ""
	}
	return Unavailable6
}

// MaxBuiltinFw6 caps the builtin_fw6 text. The UI shows it in one row.
const MaxBuiltinFw6 = 120

// ValidateBuiltinFw6 checks the builtin_fw6 text of a registry def: one line
// of at most MaxBuiltinFw6 bytes. An empty text is valid.
func ValidateBuiltinFw6(s string) error {
	if len(s) > MaxBuiltinFw6 {
		return fmt.Errorf("builtin_fw6 is %d bytes, over the %d-byte limit", len(s), MaxBuiltinFw6)
	}
	if strings.ContainsAny(s, "\r\n\x00") {
		return fmt.Errorf("builtin_fw6 must be one line")
	}
	return nil
}

// EffectiveInstallMethod returns the package's install method with the default
// applied. A nil *Install (every def written before 0.11.0) is MethodTgz. The
// default is applied HERE and nowhere else: materializing it into a stored def
// would make every package that omits the table hash differently from its
// registry entry and read as permanently drifted (APP-TREE.md §2.3).
func (p Package) EffectiveInstallMethod() string {
	if p.Install == nil || p.Install.Method == "" {
		return MethodTgz
	}
	return p.Install.Method
}

// IsAppTree reports whether this package installs by tree extraction rather than
// by staging a KoboRoot.tgz. It is the single predicate every call site in
// cmd_update.go / statusreport.go / json.go branches on — a second spelling is
// how the two shapes drift apart (APP-TREE.md §2.3).
func (p Package) IsAppTree() bool { return p.EffectiveInstallMethod() == MethodAppTree }

// InstallsLive reports whether kpm writes this package's files while the command
// runs, instead of staging a KoboRoot.tgz for the next boot. It is the predicate
// for "never staged"; IsAppTree stays the one for tree-only behaviour (launchers,
// the ExcludeSyncFolders advice).
func (p Package) InstallsLive() bool { return p.EffectiveInstallMethod() != MethodTgz }

// EffectiveUpdateCheck returns UpdateCheck with the default ("tag") applied.
// The default is applied HERE and nowhere else: materializing it into a stored
// def would make every package that omits the key hash differently from its
// registry entry and read as permanently drifted (INTEGRITY.md §2.2 hazard 1).
func (p Package) EffectiveUpdateCheck() string {
	if p.UpdateCheck == "" {
		return UpdateCheckTag
	}
	return p.UpdateCheck
}

// ChecksumFor returns the declared lowercase sha256 for a release tag and
// whether one was declared. Lookup is tag-normalized the same way tagsEqual
// normalizes (a single leading "v" is insignificant), so a curator writing
// "0.4.0" against an upstream tag of "v0.4.0" still gets verification.
//
// A declared value that is not a 64-character hex sha256 yields ("", false):
// a fat-fingered local edit disables verification rather than making the
// package permanently un-installable (INTEGRITY.md §9.2). Use
// ChecksumDeclaredFor to tell that case apart from "no attestation".
func (p Package) ChecksumFor(tag string) (string, bool) {
	// A rolling package's asset changes under a permanently-constant tag, so any
	// declared checksum is correct exactly once and then hard-fails every
	// download after — with wording that reads like a security incident. The
	// combination is a parse-time error for a registry def
	// (ValidateDefCombination), but packages.d is user-editable, so enforce it
	// again at use and degrade to unverified, matching §9.2's pattern.
	if p.EffectiveUpdateCheck() == UpdateCheckRolling {
		return "", false
	}
	sum, ok := lookupChecksum(p.Checksums, tag)
	if !ok {
		return "", false
	}
	sum = NormalizeChecksum(sum)
	if !isSHA256Hex(sum) {
		return "", false
	}
	return sum, true
}

// ChecksumDeclaredFor reports whether checksums carries an entry for tag at
// all, valid or not — the signal that a malformed local edit deserves a WARN.
func (p Package) ChecksumDeclaredFor(tag string) bool {
	_, ok := lookupChecksum(p.Checksums, tag)
	return ok
}

// lookupChecksum finds the entry for tag, comparing tags through NormalizeTag.
// An exact key match wins over a normalized one. Keys are trimmed before
// comparison: a stray-whitespace key like " v1.0.0" is accepted by
// ValidateChecksums but could never match, so the release installed unverified
// with no diagnostic at all.
func lookupChecksum(sums map[string]string, tag string) (string, bool) {
	if len(sums) == 0 {
		return "", false
	}
	if v, ok := sums[tag]; ok {
		return v, true
	}
	want := NormalizeTag(strings.TrimSpace(tag))
	for k, v := range sums {
		if NormalizeTag(strings.TrimSpace(k)) == want {
			return v, true
		}
	}
	return "", false
}

// ValidateUpdateCheck checks the update_check enum. Empty is valid (it means
// the default) — see EffectiveUpdateCheck.
func ValidateUpdateCheck(v string) error {
	switch v {
	case "", UpdateCheckTag, UpdateCheckRolling:
		return nil
	}
	return fmt.Errorf("invalid update_check %q (want %q or %q)", v, UpdateCheckTag, UpdateCheckRolling)
}

// ValidateConflicts checks that every entry is a valid package id and that the
// package does not conflict with itself. Duplicates are not an error — they are
// collapsed at use by the consumer's normalization — but a self-reference is,
// because it signals a curator mistake rather than a harmless redundancy.
func ValidateConflicts(id string, conflicts []string) error {
	for _, c := range conflicts {
		if c == id {
			return fmt.Errorf("conflicts must not list the package's own id %q", id)
		}
		if !ValidID(c) {
			return fmt.Errorf("conflicts entry %q is not a valid package id", c)
		}
	}
	return nil
}

// ValidateRequires checks that every entry is a valid package id, that the
// package does not require itself, and that no id is both required and listed
// as a conflict. A package that requires what it conflicts with can never be
// installed, so that is a curator mistake.
func ValidateRequires(id string, requires, conflicts []string) error {
	bad := map[string]bool{}
	for _, c := range conflicts {
		bad[c] = true
	}
	for _, r := range requires {
		if r == id {
			return fmt.Errorf("requires must not list the package's own id %q", id)
		}
		if !ValidID(r) {
			return fmt.Errorf("requires entry %q is not a valid package id", r)
		}
		if bad[r] {
			return fmt.Errorf("requires entry %q is also listed in conflicts", r)
		}
	}
	return nil
}

// ValidateChecksums checks that every key is a non-empty release tag and every
// value is a 64-character hex sha256, after NormalizeChecksum strips an optional
// "sha256:" prefix (the form GitHub publishes and §5.5 points a curator at).
// Keys are visited in sorted order so the reported error is deterministic.
func ValidateChecksums(sums map[string]string) error {
	tags := make([]string, 0, len(sums))
	for tag := range sums {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	for _, tag := range tags {
		if strings.TrimSpace(tag) == "" {
			return fmt.Errorf("checksums has an empty release tag key")
		}
		if !isSHA256Hex(NormalizeChecksum(sums[tag])) {
			return fmt.Errorf("checksums entry for tag %q is not a 64-character hex sha256", tag)
		}
	}
	return nil
}

// ValidateDefCombination rejects field combinations that are individually valid
// but jointly incoherent. A rolling tag's asset changes without any registry
// edit, so a checksum pinned to that permanently-constant tag would be correct
// exactly once and hard-fail every download after (INTEGRITY.md §5.6).
func ValidateDefCombination(p Package) error {
	if p.UpdateCheck == UpdateCheckRolling && (len(p.Checksums) > 0 || (p.Fw6 != nil && len(p.Fw6.Checksums) > 0)) {
		return fmt.Errorf(`update_check = "rolling" cannot be combined with checksums (a rolling tag's asset changes without a def edit)`)
	}
	return nil
}

// Host/Owner/Repo split the "source" field. They delegate to the package-level
// Source* helpers so there is a single split implementation that kpm can also
// apply to an effective (state-resident) source string (SELF-SOURCE §3).
func (p Package) Host() string  { return SourceHost(p.Source) }
func (p Package) Owner() string { return SourceOwner(p.Source) }
func (p Package) Repo() string  { return SourceRepo(p.Source) }

// Configured reports whether the package has a usable host/owner/repo source.
// An empty/partial source marks self-update (or any package) "unconfigured":
// check/update skip it silently instead of erroring (F7).
func (p Package) Configured() bool {
	return SourceConfigured(p.Source)
}

// SourceHost/Owner/Repo split a "host/owner/repo" source string. kpm's own
// source lives in state.json (SELF-SOURCE §1), so the forge call sites split
// the effective source string through these rather than reading p.Source
// directly, which would bypass the state override (SELF-SOURCE §3).
func SourceHost(src string) string  { return field(src, 0) }
func SourceOwner(src string) string { return field(src, 1) }
func SourceRepo(src string) string  { return field(src, 2) }

// SourceConfigured reports whether src has a usable host/owner/repo triple (F7).
func SourceConfigured(src string) bool {
	return SourceHost(src) != "" && SourceOwner(src) != "" && SourceRepo(src) != ""
}

func field(source string, i int) string {
	parts := strings.Split(source, "/")
	if i < len(parts) {
		return parts[i]
	}
	return ""
}

// Ids must start with an alphanumeric so an id can never begin with "-" and
// read as a flag when passed as a bare argv token (defense in depth: callers
// already pass ids list-form, never through a shell).
var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// ValidID reports whether id matches the package-id rule: lowercase
// alphanumerics and dashes, starting with an alphanumeric.
func ValidID(id string) bool { return idRE.MatchString(id) }

// IsSidecar reports whether name is a filesystem sidecar kpm must never treat
// as package data: AppleDouble files (._foo the Kobo's FAT partition collects
// from macOS/Finder), .DS_Store, and any other dotfile. A valid package id is
// [a-z0-9-]+, which can never start with '.', so a dot-prefixed entry is never a
// real def and never a payload file — it is inert metadata to skip or sweep
// (SELF-SOURCE §3a).
func IsSidecar(name string) bool { return strings.HasPrefix(name, ".") }

// Load reads and parses a single package TOML at path, setting ID from filename.
func Load(path, id string) (*Package, error) {
	var p Package
	if _, err := toml.DecodeFile(path, &p); err != nil {
		return nil, err
	}
	p.ID = id
	return &p, nil
}

// Save writes p to path as TOML, preserving any unknown keys already present in
// the file (e.g. future registry/min_kpm fields, unknown [uninstall] keys, or
// unknown tables): it decodes the existing file into a map, overlays the known
// struct fields, and writes the merge (E1). Zero-value [uninstall] fields are
// omitted so a fresh `add` never writes an empty [uninstall] table; pin is kept
// explicit (it ships in the v1 template). Comments are NOT preserved (a TOML
// library limitation).
func Save(path string, p *Package) error {
	m := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		_ = toml.Unmarshal(b, &m) // best-effort: preserve unknown keys
	}
	// Overlay the known top-level fields.
	m["name"] = p.Name
	m["source"] = p.Source
	m["forge"] = p.Forge
	m["asset"] = p.Asset
	m["pin"] = p.Pin // keep pin explicit, even when ""
	// registry/min_kpm are optional provenance: write only when set, so a
	// hand-added package never grows a `registry = ""` noise line (§7.1). An
	// unknown value already in the file is populated onto the struct by Load,
	// so this overlay preserves it too.
	setOptional(m, "registry", p.Registry)
	setOptional(m, "min_kpm", p.MinKpm)
	// The three integrity fields are optional and functional: write them only
	// when set, so a def that does not use them is byte-identical to before
	// 0.10.0 and its HashDef is unchanged (INTEGRITY.md §2.2 hazard 2).
	setOptional(m, "update_check", p.UpdateCheck)
	setOptionalSlice(m, "conflicts", p.Conflicts)
	setOptionalSlice(m, "requires", p.Requires)
	setOptionalMap(m, "checksums", p.Checksums)

	// Merge the [install] table the same way, so a hand-added package never grows
	// an empty [install] and a future unknown key inside it survives (§12.2).
	setInstall(m, p.Install, false)
	if p.Fw6 != nil {
		m["fw6"] = p.Fw6
	}
	setOptional(m, "builtin_fw6", p.BuiltinFw6)

	// Merge the [uninstall] table: overlay only non-zero known fields onto any
	// existing (possibly unknown-key-bearing) table; never inject empty keys.
	uni := asMap(m["uninstall"])
	overlayUninstall(uni, p.Uninstall)
	if len(uni) > 0 {
		m["uninstall"] = uni
	} else {
		delete(m, "uninstall")
	}

	// Config declarations are registry-projected as a whole (never hand-merged
	// like [uninstall]'s unknown keys), so overlay the array or drop the key.
	overlayConfigs(m, p.Configs)

	return encodeTOMLFile(path, m)
}

// knownTopKeys / knownUninstallKeys are the keys SaveReplace treats
// authoritatively: any of them absent from the written Package is deleted from
// the on-disk file. Every other key (unknown top-level tables/fields, unknown
// [uninstall] keys) is preserved (A1).
//
// [install] is treated like [uninstall], NOT like a top-level key: its known
// sub-keys are cleared and re-overlaid so a field the registry dropped disappears
// locally, while an unknown key inside the table survives (APP-TREE.md §12.2).
// Deleting "install" wholesale via knownTopKeys would have destroyed those
// unknown keys.
var (
	knownTopKeys       = []string{"name", "source", "forge", "asset", "pin", "registry", "min_kpm", "configs", "update_check", "conflicts", "requires", "checksums", "fw6", "builtin_fw6"}
	knownUninstallKeys = []string{"method", "extra_paths", "purge_paths", "keep_paths", "allow_paths", "marker_file", "needs_reboot", "run_before", "run_after"}
	knownInstallKeys   = []string{"method", "root", "dest", "launcher"}
)

// SaveReplace writes p with replace-semantics: unknown top-level keys and unknown
// [uninstall] keys are preserved, but every KNOWN key is authoritative — the
// existing known keys are cleared first, then only p's non-zero values are
// overlaid. So a field a registry dropped (e.g. marker_file, needs_reboot,
// run_before) actually disappears locally instead of persisting as a stale
// root-executed hook, and an empty slice / nil needs_reboot removes its key
// (A1). Used by sync apply and install/adopt def writes; add/pin/unpin keep the
// merge-only Save (they edit a def loaded from the same file).
func SaveReplace(path string, p *Package) error {
	m := map[string]any{}
	if b, err := os.ReadFile(path); err == nil {
		_ = toml.Unmarshal(b, &m) // best-effort: preserve unknown keys
	}
	// Clear known top-level keys, then set only non-zero values (a zero-value
	// known field disappears).
	for _, k := range knownTopKeys {
		delete(m, k)
	}
	setOptional(m, "name", p.Name)
	setOptional(m, "source", p.Source)
	setOptional(m, "forge", p.Forge)
	setOptional(m, "asset", p.Asset)
	setOptional(m, "pin", p.Pin)
	setOptional(m, "registry", p.Registry)
	setOptional(m, "min_kpm", p.MinKpm)
	setOptional(m, "update_check", p.UpdateCheck)
	setOptionalSlice(m, "conflicts", p.Conflicts)
	setOptionalSlice(m, "requires", p.Requires)
	setOptionalMap(m, "checksums", p.Checksums)
	if p.Fw6 != nil {
		m["fw6"] = p.Fw6
	}
	setOptional(m, "builtin_fw6", p.BuiltinFw6)

	// Clear known [install] keys, overlay: an [install] block a registry dropped
	// disappears locally, unknown keys inside it survive (§12.2).
	setInstall(m, p.Install, true)

	// Clear known [uninstall] keys (unknown keys in the table survive), overlay.
	uni := asMap(m["uninstall"])
	for _, k := range knownUninstallKeys {
		delete(uni, k)
	}
	overlayUninstall(uni, p.Uninstall)
	if len(uni) > 0 {
		m["uninstall"] = uni
	} else {
		delete(m, "uninstall")
	}

	// configs was cleared by the knownTopKeys loop; re-set it authoritatively so
	// a config the registry dropped disappears locally (A1).
	overlayConfigs(m, p.Configs)

	return encodeTOMLFile(path, m)
}

// overlayConfigs writes p's config declarations as the "configs" array-of-tables
// or removes the key when there are none, so a fresh package never emits an empty
// configs array (E1/A1).
func overlayConfigs(m map[string]any, cfgs []ModConfig) {
	if len(cfgs) > 0 {
		m["configs"] = cfgs
	} else {
		delete(m, "configs")
	}
}

// encodeTOMLFile writes m to path as TOML atomically (encode to a buffer, then
// temp file + fsync + rename + directory fsync). A power loss mid-write on the
// Kobo's FAT32 partition can no longer leave a truncated <id>.toml that LoadAll
// would skip (making the package silently vanish).
func encodeTOMLFile(path string, m map[string]any) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(m); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".kpm-toml-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	if d, derr := os.Open(dir); derr == nil { // best-effort directory fsync
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// setOptional writes key=val when val is non-empty, else removes it, so
// optional provenance fields never appear as empty-string noise (E1/§7.1).
func setOptional(m map[string]any, key, val string) {
	if val != "" {
		m[key] = val
	} else {
		delete(m, key)
	}
}

// setOptionalSlice/setOptionalMap are setOptional for the collection-valued
// optional fields: an empty collection removes the key, so `conflicts = []` or
// `checksums = {}` is never written and never reads as drift (§2.2 hazard 3).
func setOptionalSlice(m map[string]any, key string, val []string) {
	if len(val) > 0 {
		m[key] = val
	} else {
		delete(m, key)
	}
}

func setOptionalMap(m map[string]any, key string, val map[string]string) {
	if len(val) > 0 {
		m[key] = val
	} else {
		delete(m, key)
	}
}

// asMap coerces a decoded TOML table value into a map[string]any (a new empty
// one if absent or the wrong shape).
func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

// overlayUninstall writes only the non-zero fields of u into dst, so a fresh
// package never emits empty marker_file/run_before/run_after or an empty table,
// while unknown keys already in dst survive (E1).
func overlayUninstall(dst map[string]any, u Uninstall) {
	setStr := func(key, val string) {
		if val != "" {
			dst[key] = val
		}
	}
	setSlice := func(key string, val []string) {
		if len(val) > 0 {
			dst[key] = val
		}
	}
	setStr("method", u.Method)
	setSlice("extra_paths", u.ExtraPaths)
	setSlice("purge_paths", u.PurgePaths)
	setSlice("keep_paths", u.KeepPaths)
	setSlice("allow_paths", u.AllowPaths)
	setStr("marker_file", u.MarkerFile)
	if u.NeedsReboot != nil {
		dst["needs_reboot"] = *u.NeedsReboot
	}
	setStr("run_before", u.RunBefore)
	setStr("run_after", u.RunAfter)
}

// setInstall writes the [install] table into m: it takes the existing (possibly
// unknown-key-bearing) table, optionally clears the known keys first (replace
// semantics — SaveReplace), overlays i's non-zero fields, and writes the result
// back or removes the key when nothing is left. A nil *Install therefore removes
// the block under replace semantics and leaves it untouched under merge, exactly
// mirroring [uninstall] (APP-TREE.md §12.2).
func setInstall(m map[string]any, i *Install, replace bool) {
	dst := asMap(m["install"])
	if replace {
		for _, k := range knownInstallKeys {
			delete(dst, k)
		}
	}
	overlayInstall(dst, i)
	if len(dst) > 0 {
		m["install"] = dst
	} else {
		delete(m, "install")
	}
}

// overlayInstall writes only the non-zero fields of i into dst, so a package with
// no launcher never emits an empty [install.launcher] table and unknown keys
// already in dst survive. A nil i writes nothing (E1).
func overlayInstall(dst map[string]any, i *Install) {
	if i == nil {
		return
	}
	setStr := func(key, val string) {
		if val != "" {
			dst[key] = val
		}
	}
	setStr("method", i.Method)
	setStr("root", i.Root)
	setStr("dest", i.Dest)
	if i.Launcher == nil {
		return
	}
	l := asMap(dst["launcher"])
	if i.Launcher.NmFile != "" {
		l["nm_file"] = i.Launcher.NmFile
	}
	if i.Launcher.NmEntry != "" {
		l["nm_entry"] = i.Launcher.NmEntry
	}
	if len(l) > 0 {
		dst["launcher"] = l
	} else {
		delete(dst, "launcher")
	}
}

// SkippedDefs names the packages.d entries LoadAll did not return, SPLIT BY
// CAUSE. The two are not interchangeable and callers must not treat them alike:
//
//   - Unparseable: the stem IS a valid package id, so this file may well be a
//     registered package — kpm simply cannot read what it declares. Anything
//     derived from the whole snapshot (notably the conflict graph) is therefore
//     incomplete in a way kpm cannot bound.
//   - InvalidName: the stem is not a valid package id, so the file was never
//     registered and can declare nothing. Its absence from the snapshot costs
//     nothing; it is inert clutter (a stray `NickelClock.toml`, a `README.toml`).
//
// Conflating them made a stray filename refuse every conflict-gated command
// while protecting against nothing.
type SkippedDefs struct {
	Unparseable []string
	InvalidName []string
}

// All returns every skipped filename — the count and WARN surface, where the
// cause does not matter. InvalidName first, then Unparseable; each is already in
// directory order.
func (s SkippedDefs) All() []string {
	if len(s.Unparseable) == 0 {
		return s.InvalidName
	}
	if len(s.InvalidName) == 0 {
		return s.Unparseable
	}
	out := make([]string, 0, len(s.InvalidName)+len(s.Unparseable))
	out = append(out, s.InvalidName...)
	return append(out, s.Unparseable...)
}

// LoadAll reads every <id>.toml in dir, sorted by id. A file that fails to
// decode, or whose stem is not a valid package id, is skipped and its name
// returned in skipped (the caller WARNs) rather than failing the whole load
// (E2/E3) — one bad def must not make every package invisible. See SkippedDefs
// for why the two causes are reported separately.
func LoadAll(dir string) (pkgs []*Package, skipped SkippedDefs, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, SkippedDefs{}, nil
		}
		return nil, SkippedDefs{}, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") {
			continue
		}
		// AppleDouble sidecars (._foo.toml the Kobo's FAT partition collects from
		// macOS/Finder) and any other dotfile are never package defs — a valid id
		// is [a-z0-9-]+, which can't start with '.'. Skip silently so they don't
		// masquerade as unreadable definitions (SELF-SOURCE §3a).
		if IsSidecar(e.Name()) {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".toml")
		if !ValidID(id) {
			skipped.InvalidName = append(skipped.InvalidName, e.Name())
			continue
		}
		p, lerr := Load(dir+"/"+e.Name(), id)
		if lerr != nil {
			skipped.Unparseable = append(skipped.Unparseable, e.Name())
			continue
		}
		pkgs = append(pkgs, p)
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].ID < pkgs[j].ID })
	return pkgs, skipped, nil
}

// Parse decodes one package TOML from data, setting ID. It is Load without the
// file read.
func Parse(data, id string) (*Package, error) {
	var p Package
	if _, err := toml.Decode(data, &p); err != nil {
		return nil, err
	}
	p.ID = id
	return &p, nil
}
