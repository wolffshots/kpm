// Package state manages state.json: installed/staged versions, per-package
// manifests, and the reconcile step that promotes staged -> installed after
// the boot-time installer consumes the staged KoboRoot.tgz.
package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"kpm/internal/device"
)

// TimeFormat is the RFC3339 timestamp used throughout state.json.
const TimeFormat = time.RFC3339

// PackageState is the per-package machine state.
type PackageState struct {
	InstalledVersion string   `json:"installed_version,omitempty"`
	InstalledAt      string   `json:"installed_at,omitempty"`
	StagedVersion    string   `json:"staged_version,omitempty"`
	StagedAt         string   `json:"staged_at,omitempty"`
	LatestSeen       string   `json:"latest_seen,omitempty"`
	LastChecked      string   `json:"last_checked,omitempty"`
	Manifest         []string `json:"manifest,omitempty"`
	// StagedManifest holds the member manifest captured at stage time; it is
	// promoted to Manifest by Reconcile so uninstall keeps using the installed
	// (not the pending) manifest until the reboot install actually happens (B2).
	StagedManifest []string `json:"staged_manifest,omitempty"`
	// The fingerprint triple mirrors installed_version/staged_version/latest_seen
	// for a rolling package, whose tag never moves: it records the release
	// fingerprint (published_at + asset size) that each of those versions
	// described, so a rebuilt release is detectable (INTEGRITY.md §3.5). All
	// omitempty — additive, and an old state.json is unaffected.
	//
	// These are populated for EVERY package, rolling or not (check and update
	// record them unconditionally; latest_fingerprint is gated on the pin, not on
	// the mode). What makes them inert for a non-rolling def is the update_check
	// test inside rebuildDetected — never an empty value. Do not build on an
	// assumption that a non-rolling package's fingerprints are empty.
	InstalledFingerprint string `json:"installed_fingerprint,omitempty"`
	StagedFingerprint    string `json:"staged_fingerprint,omitempty"`
	LatestFingerprint    string `json:"latest_fingerprint,omitempty"`
	// Pin holds kpm's own pin, kept here (not in kpm.toml) so it survives
	// self-update overwrite (§10). Other packages pin via their TOML.
	Pin string `json:"pin,omitempty"`
	// Source/Forge hold kpm's own adoption identity, kept here (not in
	// kpm.toml) so they survive self-update overwrite (§10), mirroring Pin.
	// Populated only for kpm; other packages read source/forge from their TOML.
	Source string `json:"source,omitempty"`
	Forge  string `json:"forge,omitempty"`
	// Registry holds the name of the registry kpm was adopted from. It lives
	// here for the same reason as Source/Forge: a self-update unpacks the
	// shipped kpm.toml, which has no registry key. Populated only for kpm.
	Registry string `json:"registry,omitempty"`
	// SyncedDefSHA256 is the SHA-256 of the canonical registry def last written
	// into this package's local TOML by install/sync (excluding pin/registry).
	// It lets sync tell "up to date" from local drift (REGISTRY.md §9.7).
	SyncedDefSHA256 string `json:"synced_def_sha256,omitempty"`
	// VerifiedAt/MissingFiles record post-install manifest verification (A):
	// after a staged->installed promotion kpm Lstats each manifest member and
	// stamps VerifiedAt; MissingFiles lists any that were absent (an rcS failure
	// or foreign tgz that promoted without landing the files). MissingFiles is
	// re-checked on later mutating reconciles and self-clears when the files
	// reappear. Both omitempty — additive; old state.json is unaffected.
	VerifiedAt   string   `json:"verified_at,omitempty"`
	MissingFiles []string `json:"missing_files,omitempty"`
}

// Carryover is the bundle that kpm keeps on firmware 4.x: one Kobo.tgz with the
// 6.x build of each installed package that has one. The 4.x rcK copies it to
// .kobo/Kobo.tgz during the upgrade to 6.x, and the first 6.x boot installs it
// (QT6-FIRMWARE6.md section 3h).
type Carryover struct {
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	BuiltAt string `json:"built_at"`
	// From maps each package id to the key of its 4.x install that the bundle
	// was built for. A different key set means the bundle is out of date.
	From map[string]string `json:"from"`
	// Packages maps each package id to the 6.x build in the bundle.
	Packages map[string]CarriedPackage `json:"packages"`
	// LeftOut maps each installed package that the bundle leaves out, and that
	// firmware 6.x does not keep or replace, to the reason. The upgrade
	// removes these packages.
	LeftOut map[string]string `json:"left_out,omitempty"`
}

// CarryoverWarning is the error and the left-out set of a refresh that left
// no bundle, as kpm logged them.
type CarryoverWarning struct {
	Error   string            `json:"error,omitempty"`
	LeftOut map[string]string `json:"left_out,omitempty"`
}

// CarriedPackage is the 6.x build of one package in the carry-over bundle.
// After the upgrade, kpm records these values as the installed package.
type CarriedPackage struct {
	Version     string   `json:"version"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	SHA256      string   `json:"sha256"`
	Manifest    []string `json:"manifest"`
}

// RegistryState records the cache freshness of one configured registry
// (REGISTRY.md §9.4). LastFetched is an RFC3339 timestamp; Etag is the server's
// ETag if it sent one (used for conditional If-None-Match refresh).
type RegistryState struct {
	LastFetched string `json:"last_fetched,omitempty"`
	Etag        string `json:"etag,omitempty"`
}

// State is the whole state.json document.
type State struct {
	Packages  map[string]*PackageState `json:"packages"`
	LastCheck string                   `json:"last_check,omitempty"`
	// Registries holds per-registry cache metadata (REGISTRY.md §9.4). It is a
	// flexible top-level map; adding it is a non-event for old state.json (§7.4).
	Registries map[string]*RegistryState `json:"registries,omitempty"`
	// StagedSHA256/StagedSize identify the merged KoboRoot.tgz kpm last staged,
	// so the guard can prove a present tgz is ours by content, not by trusting
	// state presence (B4). Cleared on promotion/unstage.
	StagedSHA256 string `json:"staged_sha256,omitempty"`
	StagedSize   int64  `json:"staged_size,omitempty"`
	// StagedCommitted records that the staged tgz was actually moved into the
	// live boot slot. The per-package staged fields are saved BEFORE the tgz
	// goes live (so a crash can't leave installed files unrecorded), then this
	// is set true once the move succeeds. Reconcile promotes staged->installed
	// only when a committed tgz has since disappeared; an uncommitted staging
	// that vanished is rolled back, never promoted (B6).
	StagedCommitted bool `json:"staged_committed,omitempty"`
	// Firmware is the firmware version of the last mutating run. A change starts
	// the firmware-change check (QT6-FIRMWARE6.md section 3f). Empty means not
	// recorded yet, which is not a change.
	Firmware string `json:"firmware,omitempty"`
	// Carryover records the bundle that kpm keeps on firmware 4.x for the
	// upgrade to 6.x (QT6-FIRMWARE6.md section 3h). Nil when there is none.
	Carryover *Carryover `json:"carryover,omitempty"`
	// CarryoverWarned is the carry-over warning that kpm last logged while
	// there was no bundle. kpm logs only what changes. A new bundle clears it.
	CarryoverWarned *CarryoverWarning `json:"carryover_warned,omitempty"`

	path string // where it was loaded from, for Save
	// CorruptBackup is set (not serialized) when Load recovered from an
	// unreadable state.json by renaming it aside; the caller logs a WARN (B3).
	CorruptBackup string `json:"-"`
}

// Load reads state.json at path (returning an empty State if it does not exist).
// A corrupt (unparseable) state.json is not fatal: it is renamed aside to
// state.json.corrupt-<unixts> and Load returns a fresh empty state with
// CorruptBackup set so the caller can WARN (B3). Versions become re-seedable
// via "add --installed" / self-seed.
func Load(path string) (*State, error) {
	s := &State{Packages: map[string]*PackageState{}, path: path}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		backup := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
		fresh := &State{Packages: map[string]*PackageState{}, path: path}
		if rerr := os.Rename(path, backup); rerr == nil {
			fresh.CorruptBackup = backup
		} else if werr := os.WriteFile(backup, b, 0o644); werr == nil {
			// Couldn't rename aside (e.g. cross-link); copy the bytes so the
			// forensic backup survives the fresh state's next Save.
			fresh.CorruptBackup = backup
		} else {
			// Could neither move nor copy the corrupt file. Starting fresh would
			// let the next Save overwrite the only copy, so fail instead of
			// destroying it — the user can inspect/remove state.json by hand.
			return nil, fmt.Errorf("state.json is corrupt and could not be backed up (%v); inspect %s", err, path)
		}
		return fresh, nil
	}
	if s.Packages == nil {
		s.Packages = map[string]*PackageState{}
	}
	// A well-formed but null entry ({"packages":{"x":null}}, e.g. from an
	// out-of-band edit) unmarshals to a nil *PackageState. Get heals it on
	// access, but the many `range Packages` loops dereference the pointer
	// directly and would panic — inside newApp, before the lock's deferred
	// release, wedging every command. Drop nil entries here (they carry no
	// data anyway) so the rest of kpm can assume non-nil values.
	for id, ps := range s.Packages {
		if ps == nil {
			delete(s.Packages, id)
		}
	}
	s.path = path
	return s, nil
}

// Get returns (creating if needed) the state for id.
func (s *State) Get(id string) *PackageState {
	ps := s.Packages[id]
	if ps == nil {
		ps = &PackageState{}
		s.Packages[id] = ps
	}
	return ps
}

// Registry returns (creating if needed) the cache metadata for a registry name.
func (s *State) Registry(name string) *RegistryState {
	if s.Registries == nil {
		s.Registries = map[string]*RegistryState{}
	}
	rs := s.Registries[name]
	if rs == nil {
		rs = &RegistryState{}
		s.Registries[name] = rs
	}
	return rs
}

// Save writes state.json atomically (temp file + rename).
func (s *State) Save() error {
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil { // durable before the rename (B3)
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		os.Remove(tmpName)
		return err
	}
	device.FsyncDir(dir) // durable directory entry on FAT32 (B3)
	return nil
}
