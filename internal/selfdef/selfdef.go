// Package selfdef holds kpm's own package definition as a release ships it.
//
// The build tool writes Template into KoboRoot.tgz and into the Kobo.tgz seed.
// kpm reads it to tell the shipped file apart from a hand-edited kpm.toml: a
// self-update unpacks Template over the registry def, and kpm then restores
// the registry def.
package selfdef

// Template is kpm.toml as a release ships it. It carries only the
// release-invariant fields: kpm's source, forge, pin and registry live in
// state.json so they survive a self-update that overwrites this file (§10;
// SELF-SOURCE.md). Its presence is what marks kpm registered. The fw6 table
// names the dual Kobo.tgz, the asset a firmware 6.x self-update installs
// (QT6-FIRMWARE6.md section 3d).
const Template = `name = "kpm"
asset = "KoboRoot.tgz"
pin = ""

[fw6]
asset = "Kobo.tgz"
`
