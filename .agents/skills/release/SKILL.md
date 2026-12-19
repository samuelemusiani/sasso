---
name: release
description: Release a new Sasso version - pick the version number, merge develop into main, tag, push and publish the GitHub release notes. Use when asked to release, tag or publish a version of Sasso.
---

# Release

The version is not stored in any file: the binaries take it from
`git describe` at build time, so a release is a merge and a tag.

## Steps

1. **Check the state.** `develop` is clean and pushed, CI (`Build and tests`
   and `Lint`) passes on its last commit, and `main` has no commit missing from
   `develop`. List the changes with `git log --oneline <last tag>..develop`.
2. **Pick the version.** Before 1.0, bump the minor version (`0.X.0`) for
   breaking changes, new features or manual upgrade steps, and the patch
   version (`0.x.Y`) when there are only fixes and compatible changes.
   Breaking changes include renamed or removed Prometheus metrics and labels,
   new required configuration, schema changes that need manual steps, and
   changes to the internal API between server, router and VPN.
3. **Merge and tag** (the tag is GPG-signed and annotated):
   ```sh
   git switch main
   git merge --no-ff develop -m "Merge branch 'develop'"
   git tag -s vX.Y.Z -m "version vX.Y.Z"
   ```
4. **Push** `main` and the tag: `git push origin main vX.Y.Z`.
5. **Publish** the release notes, titled `vX.Y.Z`:
   `gh release create vX.Y.Z --title vX.Y.Z --notes-file <notes>`.
   Attach upgrade instructions, if any, as an extra argument.

## Release notes

- Start with `# Sasso vX.Y.Z` and one paragraph that sums up the release.
- Follow with a quote block on upgrading: whether the database, the
  configuration or Proxmox need changes, and whether server, router and VPN
  must be upgraded together. Manual steps go in an attached
  `UPGRADE-from-vA.B.C.md`, numbered in the order they must be done.
- Use only the sections that apply, in this order: `## Breaking changes`,
  `## Features`, `## Bug fixes`, `## Internal`, `## Dependencies`.
- Each entry says what changed for whoever runs Sasso and ends with the short
  hashes of its commits in parentheses, e.g. `(946be41, d920d75)`. Write the
  hashes as plain text: GitHub does not link them inside backticks.
- End with
  `**Full Changelog**: https://github.com/samuelemusiani/sasso/compare/vA.B.C...vX.Y.Z`.
