package registry

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"kpm/internal/config"
)

// NamedManifest pairs a registry name with its parsed manifest, in config order.
type NamedManifest struct {
	Name     string
	Manifest *Manifest
}

// Entry is a package available from the merged registry view: its winning
// definition and the registry it came from.
type Entry struct {
	ID       string
	Registry string
	Def      *PackageDef
}

// Conflict records a package id offered by more than one registry: the winner
// (earliest in config order) and the shadowed registries (REGISTRY.md §9.6).
type Conflict struct {
	ID       string
	Winner   string
	Shadowed []string
}

// Merge resolves the merged package view across registries in config order:
// the earliest registry offering an id wins; later ones are shadowed and
// invisible to search/install. Returns the winning entries by id and the
// conflicts (sorted by id) for a WARN-once report.
func Merge(mans []NamedManifest) (map[string]*Entry, []Conflict) {
	entries := map[string]*Entry{}
	shadowed := map[string][]string{}
	for _, nm := range mans {
		if nm.Manifest == nil {
			continue
		}
		for _, id := range nm.Manifest.SortedIDs() {
			def := nm.Manifest.Packages[id]
			if _, ok := entries[id]; ok {
				shadowed[id] = append(shadowed[id], nm.Name)
				continue
			}
			entries[id] = &Entry{ID: id, Registry: nm.Name, Def: def}
		}
	}
	var conflicts []Conflict
	for id, sh := range shadowed {
		conflicts = append(conflicts, Conflict{ID: id, Winner: entries[id].Registry, Shadowed: sh})
	}
	sort.Slice(conflicts, func(i, j int) bool { return conflicts[i].ID < conflicts[j].ID })
	return entries, conflicts
}

// HashDef returns the SHA-256 (hex) of the canonical TOML encoding of a package
// def, excluding pin/registry (which PackageDef does not carry). install/sync
// store this as synced_def_sha256 to detect drift and up-to-date state (§9.7).
//
// Before encoding, every zero-length (non-nil-but-empty) uninstall slice is
// normalized to nil so a registry def's `purge_paths = []` hashes identically to
// a local def that simply omits the key — the reproduced false-drift case (A3).
// needs_reboot is deliberately NOT normalized: nil vs explicit false differ
// semantically for the marker method and round-trip consistently.
func HashDef(def *PackageDef) (string, error) {
	norm := *def
	// Description/Homepage are presentational registry-only metadata (JSON-
	// OUTPUT.md §3), TestedFw is advisory firmware metadata (REGISTRY.md §2), and
	// NhName is doctor's dump-log key (DOCTOR.md): exclude all four from the
	// canonical hash so changing them never looks like a def update or local drift
	// to install/sync.
	norm.Description = ""
	norm.Homepage = ""
	norm.TestedFw = ""
	norm.NhName = ""
	u := norm.Uninstall
	u.ExtraPaths = nilIfEmpty(u.ExtraPaths)
	u.PurgePaths = nilIfEmpty(u.PurgePaths)
	u.KeepPaths = nilIfEmpty(u.KeepPaths)
	u.AllowPaths = nilIfEmpty(u.AllowPaths)
	norm.Uninstall = u
	// Config declarations are functional (edits target them), so include them in
	// the hash like Uninstall (CONFIG.md §2); normalize empty slices to nil so a
	// def's `configs = []` or `sensitive_keys = []` hashes identically to omitting
	// the key (A3).
	norm.Configs = normConfigs(norm.Configs)
	// The integrity fields are functional and therefore INCLUDED (INTEGRITY.md
	// §2.1): update_check must reach devices where the package is already
	// installed, conflicts must be visible to `update` (which reads only
	// packages.d), and a new checksum must propagate to the download path. Empty
	// collections normalize to nil so `conflicts = []` / `checksums = {}` hash
	// identically to omitting the key (§2.2 hazard 3). UpdateCheck needs no
	// normalization: its zero value is "" everywhere and omitempty drops it.
	norm.Conflicts = nilIfEmpty(norm.Conflicts)
	norm.Requires = nilIfEmpty(norm.Requires)
	norm.Checksums = nilIfEmptyMap(norm.Checksums)
	// [install] is functional — it decides where kpm writes files as root — so a
	// registry fix to root/dest MUST propagate to installed devices via sync
	// (APP-TREE.md §12.1). An all-zero table collapses to nil so a bare `[install]`
	// hashes identically to omitting it, mirroring nilIfEmpty (A3).
	norm.Install = normInstall(norm.Install)
	// [fw6] is functional like [install]: it selects the asset of a 6.x device.
	// Its tested_fw is advisory and registry-only, like the base tested_fw
	// (QT6-FIRMWARE6.md section 3c).
	norm.Fw6 = normFw6(norm.Fw6)
	// builtin_fw6 is functional: it removes the package on 6.x, so it must reach
	// the local def through sync. omitempty keeps old hashes.

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(&norm); err != nil {
		return "", err
	}
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:]), nil
}

// nilIfEmpty collapses a zero-length slice to nil so it is omitted from the
// canonical encoding (A3).
func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

// nilIfEmptyMap is nilIfEmpty for the checksums map. BurntSushi's encoder
// already omits a zero-length map under omitempty and sorts map keys
// deterministically, but normalizing explicitly matches the configs/purge_paths
// precedent and keeps the invariant testable (A3/§2.2 hazard 3).
func nilIfEmptyMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return m
}

// normConfigs returns a copy with an empty slice collapsed to nil and each
// entry's sensitive_keys normalized the same way, so a def's config metadata
// hashes stably regardless of empty-vs-omitted spelling (A3).
func normConfigs(cfgs []config.ModConfig) []config.ModConfig {
	if len(cfgs) == 0 {
		return nil
	}
	out := make([]config.ModConfig, len(cfgs))
	for i, c := range cfgs {
		c.SensitiveKeys = nilIfEmpty(c.SensitiveKeys)
		out[i] = c
	}
	return out
}

// normInstall collapses an entirely zero-valued (but non-nil) *Install to nil so
// a registry that writes a bare `[install]` table hashes identically to one that
// omits it — the same false-drift normalization nilIfEmpty performs for the
// uninstall slices (APP-TREE.md §12.1 / A3).
func normInstall(i *config.Install) *config.Install {
	if i.IsZero() {
		return nil
	}
	return i
}

// normFw6 returns a copy of the [fw6] table without its tested_fw and with
// empty checksums collapsed to nil (A3).
func normFw6(f *config.Fw6) *config.Fw6 {
	f = f.Clone()
	if f != nil {
		f.TestedFw = ""
		f.Checksums = nilIfEmptyMap(f.Checksums)
	}
	return f
}

// localFw6 is the [fw6] table as packages.d stores it: a deep copy without the
// registry-only tested_fw.
func localFw6(f *config.Fw6) *config.Fw6 {
	f = f.Clone()
	if f != nil {
		f.TestedFw = ""
	}
	return f
}

// DefFromPackage projects a local package def onto the syncable payload, dropping
// pin/registry/id so its hash can be compared against a registry def (§9.7).
//
// Install is DEEP-COPIED, not aliased: a shared pointer between a registry def
// and a local package would let a mutation on one silently alter the other's hash
// input (APP-TREE.md §12.2).
func DefFromPackage(p *config.Package) *PackageDef {
	return &PackageDef{
		Name:        p.Name,
		Source:      p.Source,
		Forge:       p.Forge,
		Asset:       p.Asset,
		MinKpm:      p.MinKpm,
		UpdateCheck: p.UpdateCheck,
		Conflicts:   p.Conflicts,
		Requires:    p.Requires,
		Checksums:   p.Checksums,
		Install:     p.Install.Clone(),
		Fw6:         localFw6(p.Fw6),
		BuiltinFw6:  p.BuiltinFw6,
		Uninstall:   p.Uninstall,
		Configs:     p.Configs,
	}
}

// ToPackage materializes a registry def into a local package def, stamping the
// registry provenance and carrying over a locally-decided pin (§5).
//
// UpdateCheck is copied VERBATIM, including the empty string. Materializing its
// "tag" default here would make DefFromPackage produce "tag" while the remote
// def carries "" — the two hash differently and every package reads as
// permanently drifted, skipped from every sync. That is the 0.5.0 bug
// (INTEGRITY.md §2.2 hazard 1); the default lives only in
// EffectiveUpdateCheck.
func (d *PackageDef) ToPackage(id, registry, pin string) *config.Package {
	return &config.Package{
		ID:          id,
		Name:        d.Name,
		Source:      d.Source,
		Forge:       d.Forge,
		Asset:       d.Asset,
		MinKpm:      d.MinKpm,
		Registry:    registry,
		Pin:         pin,
		UpdateCheck: d.UpdateCheck,
		Conflicts:   d.Conflicts,
		Requires:    d.Requires,
		Checksums:   d.Checksums,
		Install:     d.Install.Clone(), // deep copy — never share the pointer (§12.2)
		Fw6:         localFw6(d.Fw6),
		BuiltinFw6:  d.BuiltinFw6,
		Uninstall:   d.Uninstall,
		Configs:     d.Configs,
	}
}

// FieldDiffs returns human-readable "field: old -> new" lines for the fields that
// differ between a local def and a registry def, for sync's per-package summary.
func FieldDiffs(local, remote *PackageDef) []string {
	var out []string
	add := func(name, a, b string) {
		if a != b {
			out = append(out, name+": "+quote(a)+" -> "+quote(b))
		}
	}
	add("name", local.Name, remote.Name)
	add("source", local.Source, remote.Source)
	add("forge", local.Forge, remote.Forge)
	add("asset", local.Asset, remote.Asset)
	add("min_kpm", local.MinKpm, remote.MinKpm)
	add("update_check", local.UpdateCheck, remote.UpdateCheck)
	add("conflicts", quoteList(local.Conflicts), quoteList(remote.Conflicts))
	add("requires", quoteList(local.Requires), quoteList(remote.Requires))
	add("builtin_fw6", local.BuiltinFw6, remote.BuiltinFw6)
	lc0, _ := HashDef(&PackageDef{Checksums: local.Checksums})
	rc0, _ := HashDef(&PackageDef{Checksums: remote.Checksums})
	if lc0 != rc0 {
		out = append(out, "checksums: (changed)")
	}
	li, _ := HashDef(&PackageDef{Install: local.Install})
	ri, _ := HashDef(&PackageDef{Install: remote.Install})
	if li != ri {
		out = append(out, "install: (changed)")
	}
	lf, _ := HashDef(&PackageDef{Fw6: local.Fw6})
	rf, _ := HashDef(&PackageDef{Fw6: remote.Fw6})
	if lf != rf {
		out = append(out, "fw6: (changed)")
	}
	lh, _ := HashDef(&PackageDef{Uninstall: local.Uninstall})
	rh, _ := HashDef(&PackageDef{Uninstall: remote.Uninstall})
	if lh != rh {
		out = append(out, "uninstall: (changed)")
	}
	lc, _ := HashDef(&PackageDef{Configs: local.Configs})
	rc, _ := HashDef(&PackageDef{Configs: remote.Configs})
	if lc != rc {
		out = append(out, "configs: (changed)")
	}
	return out
}

func quote(s string) string {
	if s == "" {
		return `""`
	}
	return s
}

// quoteList renders a string slice unambiguously. Joining on ", " made a
// hand-edited ["a, b"] render identically to ["a","b"], so `add` saw equal
// strings and dropped the diff line for a change sync then applied silently.
func quoteList(ss []string) string {
	if len(ss) == 0 {
		return ""
	}
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = strconv.Quote(s)
	}
	return strings.Join(q, ", ")
}

// MinKpmSatisfied reports whether the running kpm version meets a def's min_kpm.
// Empty min_kpm is always satisfied. Comparison is numeric dotted (split on ".",
// missing segments = 0, a single leading "v" stripped) — REGISTRY.md §9.8.
func MinKpmSatisfied(running, required string) bool {
	if strings.TrimSpace(required) == "" {
		return true
	}
	// A pre-release meets the min_kpm of its release: "0.17.0-rc1" has the
	// features of 0.17.0.
	return compareParts(versionParts(running), versionParts(required)) >= 0
}

// CompareVersions compares two dotted-numeric versions (section 9.8): -1, 0
// or 1. A single leading "v" is stripped and a non-numeric segment counts as
// 0. A pre-release suffix after "-" comes before its release, so
// "0.17.2-rc1" is newer than "0.17.1" and older than "0.17.2".
func CompareVersions(a, b string) int {
	if c := compareParts(versionParts(a), versionParts(b)); c != 0 {
		return c
	}
	return comparePre(preRelease(a), preRelease(b))
}

// compareParts compares the numeric segments; a missing segment is 0.
func compareParts(as, bs []int) int {
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		av, bv := 0, 0
		if i < len(as) {
			av = as[i]
		}
		if i < len(bs) {
			bv = bs[i]
		}
		if av != bv {
			if av < bv {
				return -1
			}
			return 1
		}
	}
	return 0
}

// preRelease returns the suffix after the first "-", without build metadata
// after "+". "" means a release.
func preRelease(v string) string {
	v = strings.SplitN(strings.TrimSpace(v), "+", 2)[0]
	if i := strings.Index(v, "-"); i >= 0 {
		return v[i+1:]
	}
	return ""
}

// comparePre compares two pre-release suffixes. A release ("") comes after
// any pre-release. Dot-separated fields compare one by one: the letters
// first, then the trailing number, so "rc10" is after "rc2".
func comparePre(a, b string) int {
	switch {
	case a == b:
		return 0
	case a == "":
		return 1
	case b == "":
		return -1
	}
	af, bf := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(af) && i < len(bf); i++ {
		ap, an := splitTrailingNumber(af[i])
		bp, bn := splitTrailingNumber(bf[i])
		if ap != bp {
			return strings.Compare(ap, bp)
		}
		if an != bn {
			if an < bn {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(af) < len(bf):
		return -1
	case len(af) > len(bf):
		return 1
	}
	return 0
}

// splitTrailingNumber splits "rc12" into "rc" and 12. A field with no
// trailing digits has the number -1.
func splitTrailingNumber(s string) (string, int) {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	if i == len(s) {
		return s, -1
	}
	n, _ := strconv.Atoi(s[i:])
	return s[:i], n
}

// FirmwareUntested reports whether a device running deviceFw is newer — by
// major.minor ONLY — than the firmware a package was last confirmed working on
// (testedFw): the advisory "untested on your firmware" signal (D). The third
// version segment is a per-release build counter and is deliberately ignored;
// comparing it would flip every package to "untested" on any firmware bump.
// Non-numeric segments count as 0 (reusing versionParts, §9.8). A missing
// deviceFw or missing testedFw never warns — firmware compatibility is advisory
// and silence is the safe default.
func FirmwareUntested(deviceFw, testedFw string) bool {
	if strings.TrimSpace(deviceFw) == "" || strings.TrimSpace(testedFw) == "" {
		return false
	}
	dMaj, dMin := majorMinor(deviceFw)
	tMaj, tMin := majorMinor(testedFw)
	if dMaj != tMaj {
		return dMaj > tMaj
	}
	return dMin > tMin
}

// FirmwareAtLeast reports whether deviceFw is at or above major.minor. It exists
// for advisories that apply from a known firmware onward — the ExcludeSyncFolders
// note, which only matters on FW >= 4.17 (APP-TREE.md §10.3). An unknown firmware
// is never "at least" anything: silence is the safe default, exactly as it is for
// FirmwareUntested.
func FirmwareAtLeast(deviceFw string, major, minor int) bool {
	if strings.TrimSpace(deviceFw) == "" {
		return false
	}
	dMaj, dMin := majorMinor(deviceFw)
	if dMaj != major {
		return dMaj > major
	}
	return dMin >= minor
}

// majorMinor returns the first two dotted-numeric segments of v (missing
// segments = 0), the granularity FirmwareUntested compares at.
func majorMinor(v string) (major, minor int) {
	p := versionParts(v)
	if len(p) > 0 {
		major = p[0]
	}
	if len(p) > 1 {
		minor = p[1]
	}
	return major, minor
}

func versionParts(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	v = strings.SplitN(strings.SplitN(v, "+", 2)[0], "-", 2)[0] // drop the pre-release
	if v == "" {
		return nil
	}
	segs := strings.Split(v, ".")
	out := make([]int, len(segs))
	for i, s := range segs {
		n, _ := strconv.Atoi(s) // non-numeric segment counts as 0 (§9.8)
		out[i] = n
	}
	return out
}

// Staleness renders a short cache-age note ("cached 3d ago", "never refreshed")
// for search/registry list output (REGISTRY.md §9.2).
func Staleness(lastFetched string, now time.Time) string {
	if lastFetched == "" {
		return "never refreshed"
	}
	t, err := time.Parse(time.RFC3339, lastFetched)
	if err != nil {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < 0:
		return "cached just now"
	case d < time.Minute:
		return "cached just now"
	case d < time.Hour:
		return "cached " + strconv.Itoa(int(d/time.Minute)) + "m ago"
	case d < 24*time.Hour:
		return "cached " + strconv.Itoa(int(d/time.Hour)) + "h ago"
	default:
		return "cached " + strconv.Itoa(int(d/(24*time.Hour))) + "d ago"
	}
}
