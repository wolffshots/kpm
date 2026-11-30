package main

import (
	"fmt"

	"kpm/internal/config"
	"kpm/internal/registry"
	"kpm/internal/selfdef"
	"kpm/internal/version"
)

// isShippedSelfDef reports whether p is kpm's def as a release ships it
// (selfdef.Template). A self-update unpacks that file over the registry def,
// so it is not a local edit. The compare uses the canonical def hash, so the
// registry and pin (state-resident for kpm) do not count.
func isShippedSelfDef(p *config.Package) bool {
	if p == nil || p.ID != selfID {
		return false
	}
	tmpl, err := config.Parse(selfdef.Template, selfID)
	if err != nil {
		return false
	}
	got, err1 := registry.HashDef(registry.DefFromPackage(p))
	want, err2 := registry.HashDef(registry.DefFromPackage(tmpl))
	return err1 == nil && err2 == nil && got == want
}

// restoreSelfDef writes the registry def back to kpm.toml after a self-update
// replaced it with the shipped template. Without it, sync reads kpm as locally
// edited, and the next download of kpm (a self-update or the carry-over
// Kobo.tgz) has no checksum to verify against.
//
// It reads only the local registry cache (no network). It does nothing when
// kpm has no registry in state, when kpm.toml is not the shipped template,
// when the cached registry def has another source, or under a "dev" binary.
func (a *App) restoreSelfDef() error {
	if version.Version == "dev" {
		return nil
	}
	ps := a.state.Get(selfID)
	if ps.Registry == "" {
		return nil
	}
	p, err := config.Load(a.paths.PackageFile(selfID), selfID)
	if err != nil || !isShippedSelfDef(p) {
		return nil
	}
	cfg, err := a.loadRegistryConfig()
	if err != nil {
		return nil
	}
	r, ok := cfg.Find(ps.Registry)
	if !ok {
		return nil
	}
	m, err := a.cachedManifest(r)
	if err != nil {
		return nil
	}
	remoteDef, ok := m.Packages[selfID]
	if !ok || remoteDef.Source != a.effectiveSource(p) {
		return nil
	}
	if !registry.MinKpmSatisfied(version.Version, remoteDef.MinKpm) {
		return nil
	}
	remoteHash, err := registry.HashDef(remoteDef)
	if err != nil {
		return nil
	}
	newPkg := remoteDef.ToPackage(selfID, ps.Registry, "")
	a.persistDef(selfID, newPkg, ps)
	if err := config.SaveReplace(a.paths.PackageFile(selfID), newPkg); err != nil {
		return fmt.Errorf("restore self def: %w", err)
	}
	ps.SyncedDefSHA256 = remoteHash
	if err := a.state.Save(); err != nil { // save before logging (B5)
		return fmt.Errorf("restore self def: %w", err)
	}
	a.paths.Log("INFO", fmt.Sprintf("%s  self def restored from registry %s after self-update", selfID, ps.Registry))
	return nil
}
