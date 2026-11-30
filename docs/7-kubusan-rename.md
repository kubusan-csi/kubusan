# 7. Why *KubuSAN* — rename plan and name story

Status: **done — repo sweep (PR #74) and infra rename both executed
2026-11-25** (`docs/6-public-migration.md`, Step -1).  `kubusan.io` is
registered (2026-11-25) with `kubusan-csi@kubusan.io` live as the
maintainer mailbox.  The bare GitHub handle `kubusan` turned out to be
**permanently unregisterable** — GitHub 404s it (never existed) yet
refuses it on rename/signup, the standard typosquat protection for
"Kubernetes".  The GitHub/Quay org is therefore **`kubusan-csi`**; the
product name, domain, API group and CSI driver name stay `KubuSAN` /
`kubusan.io`.  Re-verify container namespaces right before the flip.

## The name

**Kubu** is our mascot: a hippopotamus whose body is a SAN storage
array — sturdy enough to carry your volumes.  The name works on three
levels, and the deepest one is not ours:

- **Bantu languages, real world.** In Setswana the word for
  hippopotamus **is** *kubu* — glossed as "rebellion / rebelliousness"
  and, via *kubuga*, "sudden awakening"; related forms carry the same
  animal across the region: *mvubu* (isiZulu, isiXhosa, siSwati),
  *mvuvu* (Venda), *kubu* (Lozi), and Afrikaans *seekoei* ("sea cow").
  Sources: [Kruger National Park — African Names of
  Animals](https://www.krugerpark.co.za/krugerpark-times-2-1-animals-name-18978.html),
  [The Turnstone — Awakening a
  monster](https://theturnstone.substack.com/p/awakening-a-monster),
  [Wiktionary: hippopotamus](https://en.wiktionary.org/wiki/hippopotamus),
  [WikiFundi content page](https://en.wikipedia.org/wiki/Wikipedia:WikiProject_WikiFundi_Content/Hippopotamus),
  [DSAE: seekoei](https://dsae.co.za/entry/zeekoe/e08005) (EN);
  historical natural-history entry
  [MKL 1888: Flußpferd](https://de.wikisource.org/wiki/MKL1888:Flu%C3%9Fpferd)
  (DE).
- **Greek, via Kubernetes.** *Kubernetes* is Ancient Greek
  κυβερνήτης (*kubernḗtēs*, helmsman); the project's community mascot
  lineage is the kudu.  *Kubu* sits in that naming family the way a
  hippo sits in a river: deliberately, and much more heavily than it
  looks — [Kubernetes (Wikipedia)](https://en.wikipedia.org/wiki/Kubernetes),
  [GeekWire: the inside story of the name](https://www.geekwire.com/2016/ever-come-kooky-kubernetes-name-heptio/),
  [IBM: history of Kubernetes](https://www.ibm.com/think/topics/kubernetes-history).
- **Our own layer.** *Kube* + *SAN* → *KubuSAN*: a *kubu* (hippo) that
  is the storage.  It also retires the "KubeSAN" trademark-shadow risk
  flagged in the project assessment — after the rename we own the whole
  name.

Namesakes checked (none is a product conflict): the Kubuqi Desert
(Inner Mongolia; Mongolian *kubu* = "bowstring" — travel content only,
[reference](https://www.chinadiscovery.com/inner-mongolia/ordos/kubuqi-desert.html));
no established "Kubu" bear/panda found (Berlin Zoo's pandas are Meng
Meng / Jiao Qing).

## The rename sprint (one sweep, then freeze)

Rules: single big-bang series on a dedicated branch, no feature work in
parallel; immutable image tags and full unit gates as usual; lab
clusters are rebuilt, never migrated (there are no external users yet —
this is the last moment the breaking layer below is free).

1. **Branding/text** (mechanical): README, docs, comments, display
   names (~450 hits).
2. **Go module** `kubesan.io/kubesan` → `kubusan.io/kubusan`
   (`go.mod` + imports).
3. **Kubernetes object names** (mechanical): namespace
   `kubesan-system` → `kubusan-system`, RBAC `kubesan-csi-*`, operator
   bundle `kubesan-operator` → `kubusan-operator`, labels,
   StorageClass parameters, deploy/test scripts, both lab clusters.
4. **Breaking layer** (only free *before* the public flip): CRD API
   group `kubesan.io` → `kubusan.io` (all CRDs, annotations
   `volumes.kubesan.io/*`, finalizers, RBAC apiGroups) **and** the CSI
   driver name (PVs, VolumeAttachments, kubelet plugin paths).
5. **Infra**: **rename in place** rather than creating a new org —
   rename the GitHub org `kubesan-csi` → `kubusan-csi` (Settings →
   Danger zone → Rename organization; the bare `kubusan` is blocked by
   GitHub, see header) and the repo `kubesan` → `kubusan`
   (`gh repo rename kubusan-csi/kubusan`).  GitHub then *automatically*:
   redirects every old clone/PR/issue URL, transfers the ghcr.io
   container images to the new namespace (`ghcr.io/kubesan-csi/kubesan`
   → `ghcr.io/kubusan-csi/kubusan`), and keeps the package version
   history.  Caveats: (a) old URLs redirect for a transition window but
   GitHub retires the *full former name* of any public image with >5000
   downloads, so re-point CI + docs promptly; (b) `git remote set-url`
   is needed on every clone; (c) the blob purge (`docs/6` Step 1) is
   independent and still a force-push.  Then: Quay org `kubusan-csi` +
   `quay.io/kubusan-csi/*` repos (bare `kubusan` is free on Quay but
   the handles are kept uniform) — **done 2026-11-25**: org, the two
   dependency repos (`nbd-client-i:3.26.92`, `kubusan-tools:latest`,
   rebuilt from `deps/Containerfile` as linux/amd64+arm64) and a
   `+pusher` robot account are live; the `FROM` lines moved off the
   GitLab-era `quay.io/kubesan` namespace.  CSV maintainers/support
   `kubusan-csi@kubusan.io` (already live).
6. **Docs**: mascot section gains the name story above;
   `docs/6-public-migration.md` is executed against the new names
   (its Kubu social-preview step is unaffected — the icon stays).  No
   pointer repo is needed (the rename redirect covers it).

Estimated effort: ~1 day repo sweep + gates, ~0.5 day infra, ~1 day
lab rebuilds and docs polish.

## Author

Maintained by Joachim von Thadden — `kubusan-csi@kubusan.io`.  Mascot
artwork `hack/kubu.svg` is original to this project (Apache-2.0); the
name-story sources above belong to their authors and are linked, not
copied.
