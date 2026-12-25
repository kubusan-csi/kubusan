# KubuSAN console plugin (webpack Module Federation)

OpenShift Console dynamic plugin of the KubuSAN operator (issues #356,
#385).  It replaces the stock YAML create page for `KubuSanStorage`
with a form that offers the fleet's inventorised disks
(`KubuSanDeviceInventory`, docs/1 "Look first") as checkboxes,
mirrors the per-device `allowExistingContent` confirmation rule, and
shows the generated document in a live YAML tab.

## Requirements

* OCP **Console >= 4.22** — the manifest uses the webpack
  Module-Federation registration that console 4.22 requires
  (openshift/console#15778 removed support for non-MFE manifests).
  The build targets the 4.22 shared-module baseline (React 18,
  PatternFly 6, `@openshift-console/dynamic-plugin-sdk` 4.22).
* node >= 22.18 + npm 10 for `node --test` on the TypeScript helper
  modules (native type stripping; the test files need no npm packages).

## Commands

```console
$ npm ci         # install (exact pinned versions, package-lock.json)
$ npm test       # node:test unit tests of the pure helpers (src/lib/)
$ npm run typecheck
$ npm run build  # production build into dist/
$ npm run verify # typecheck + test + build
```

## Version / cache busting (issue #383)

The console loader caches plugin assets per manifest `version`.  A
plain repo build stamps `0.0.0-dev` (the `consolePlugin` metadata in
package.json).  The **container image build** passes the release
version instead:

```console
$ PLUGIN_VERSION=0.23.0 npm run build
```

(Containerfile: `ARG PLUGIN_VERSION` → the node stage exports it.)
Only `plugin-manifest.json`'s `version` field changes with it — the
code chunks are untouched, so `dist/` stays reproducible (the
`[fullhash]` in the federation-entry file name depends on the build
directory, not on `PLUGIN_VERSION`; see the CI gate script for how
that single path-sensitive string is handled).

## What is in dist/ (checked in)

`dist/` is built output **checked into git on purpose**: the Go
binary embeds it (`consoleplugin/embed.go`), so PR CI runs the Go
suite without any node toolchain.  The CI `console-plugin` job
rebuilds it with `npm ci` and fails on any content difference
(supply-chain transparency); the only normalisation is webpack's
`[fullhash]`-derived federation-entry references — the buildHash and
the entry file name derived from its first 20 characters, which
follow the absolute build directory.  The gate normalises ONLY those
known values (read from each compared tree's own manifest; entry
content is otherwise byte-compared, the `version` stamp included) and
validates the manifest's `loadScripts` self-consistency (issue #558);
`make console-plugin-selftest` proves both directions — a harmless
build-location change passes, meaningful module changes, tampered
chunks and a missing stamp difference fail.  The
Containerfile rebuilds the dist again into the image with the release
version stamped in (see above).  Reviewers read
`consoleplugin/web/src/` as the source of truth.

## Security model (unchanged from #356)

The plugin server serves static assets only — no cluster access, no
RBAC, no token proxy.  The form reads the device inventory through
the console's k8s hooks (`useK8sWatchResource`) and creates the
resource with `k8sCreate`, i.e. exclusively through the console proxy
with the **signed-in user's** token; the API server's normal
authn/authz applies.

## npm audit status

`npm audit` reports advisories in the OpenShift SDK packages
themselves (`@openshift-console/dynamic-plugin-sdk*`,
`@openshift/dynamic-plugin-sdk`, upstream-unpatched as of 2026-12,
build-time scope) and in transitive build tooling (`glob`, `uuid`,
`zod`).  None of that code ships: `dist/` contains only this plugin's
source plus PatternFly components, with React and the SDK consumed as
console-provided shared modules (verified by grepping the built
chunks).  Re-check with `npm audit` on every dependency bump.
