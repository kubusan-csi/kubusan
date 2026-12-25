#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Generator invariants for the OLM bundle CSV (issues #506 and #551).

The v0.25.0 acceptance round proved the hard way what a generated CSV
without the operand-image channel does: the operand re-renders its node
DaemonSets from the manifests embedded in its image, so every node pod
pulled the tag baked in at build time - for the v0.25.0-rc1 bundle that
was a release tag that never existed on ghcr - while OLM happily
reported the CSV Succeeded.  The channel that gets --image onto the
nodes is the RELATED_IMAGE_KUBUSAN environment variable the generator
writes EXPLICITLY onto the reading container (the cluster controller
manager, internal/operator/operands/imageoverride.go): OLM does NOT
inject RELATED_IMAGE_* variables from spec.relatedImages, which is
catalog metadata for mirroring/discovery tooling only (issue #551 -
until the fix, even the "green" #506 tests passed while the committed
CSV carried no env entry anywhere).  Both the relatedImages entry and
the explicit env entry must therefore be emitted for EVERY generated
bundle, final or prerelease, and must name the same reference as the
pinned deployment containers and the containerImage annotation.

These tests run the real generator over a synthetic render once as a
final and once as a prerelease cut and pin that invariant.  The
committed bundle's own copy of the pin lives in
internal/operator/csvpolicy/relatedimages_test.go.

Run: python3 hack/test_generate_bundle.py
"""

import json
import os
import re
import subprocess
import sys
import tempfile
import unittest

import yaml

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import generate_bundle  # noqa: E402  (parse_image, shared with the generator)

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
GENERATOR = os.path.join(REPO_ROOT, "hack", "generate_bundle.py")

DRIVER_REPO = "ghcr.io/kubusan-csi/kubusan"
SIDECAR = "registry.k8s.io/sig-storage/csi-provisioner:v5.4.0"
# DaemonSet-only sidecar: no CSV-deployment container runs it, so the
# relatedImages coverage test below can only pass if the generator
# scans the extras DaemonSets too (issue #552 - disconnected installs
# mirror the full list).
NODE_SIDECAR = "registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.8.0"

# The smallest render the split_objects/build_csv pipeline accepts: one
# Deployment with a driver-built and a sidecar container, one node
# DaemonSet.  The ':latest' pins stand in for whatever
# deploy/kubernetes points at - the generator must overwrite them with
# --image, which is exactly what these tests check.
RENDERED = """
apiVersion: apps/v1
kind: Deployment
metadata:
  name: cluster-controller-manager
  namespace: kubusan-system
spec:
  selector:
    matchLabels: {app: cluster-controller-manager}
  template:
    metadata:
      labels: {app: cluster-controller-manager}
    spec:
      serviceAccountName: manager
      containers:
      - name: manager
        image: ghcr.io/kubusan-csi/kubusan:latest
      - name: csi-provisioner
        image: registry.k8s.io/sig-storage/csi-provisioner:v5.4.0
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: node-controller-manager
  namespace: kubusan-system
spec:
  selector:
    matchLabels: {app: node-controller-manager}
  template:
    metadata:
      labels: {app: node-controller-manager}
    spec:
      serviceAccountName: csi-node-plugin
      containers:
      - name: manager
        image: ghcr.io/kubusan-csi/kubusan:latest
      - name: node-driver-registrar
        image: registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.8.0
"""

# One final and one prerelease cut; the prerelease row is the issue-
# #506 regression (before the fix was understood, rc builds in the lab
# shipped CSVs without relatedImages).
CUTS = {
    "final": ("0.99.0", f"{DRIVER_REPO}:v0.99.0"),
    "prerelease": ("0.99.0-rc1", f"{DRIVER_REPO}:v0.99.0-rc1"),
}


def extras_dir_for(bundle_dir):
    """Sibling of bundle_dir - the generator rejects nested output
    roots (issue #553)."""
    parent = os.path.dirname(bundle_dir) or "."
    return os.path.join(parent, os.path.basename(bundle_dir) + ".extras")


def generate(bundle_dir, version, image, text=None, check=True):
    """Run the real generator over the fixture; return the parsed CSV
    (or the raw CompletedProcess when check=False).

    text defaults to RENDERED; check=False lets negative tests collect
    a failing run instead of raising."""
    # rendered lives next to the output tree, not inside it: the
    # output reconciliation (issue #553) owns the whole tree.
    parent = os.path.dirname(bundle_dir) or "."
    rendered = os.path.join(parent, os.path.basename(bundle_dir) + ".rendered.yaml")
    os.makedirs(bundle_dir, exist_ok=True)
    with open(rendered, "w") as fh:
        fh.write(text if text is not None else RENDERED)
    proc = subprocess.run(
        [sys.executable, GENERATOR,
         "--rendered", rendered,
         "--bundle-dir", bundle_dir,
         "--extras-dir", extras_dir_for(bundle_dir),
         "--version", version,
         "--image", image,
         # Pinned so a rerun is deterministic; irrelevant to the asserts.
         "--created-at", "2026-12-18T00:00:00Z"],
        check=check, capture_output=True, text=True)
    if not check:
        return proc
    csv_path = os.path.join(bundle_dir, "manifests",
                            "kubusan-operator.clusterserviceversion.yaml")
    with open(csv_path) as fh:
        return yaml.safe_load(fh)


class RelatedImagesTest(unittest.TestCase):
    """Every generated CSV carries a kubusan relatedImages entry equal
    to the deployment container images - final and prerelease cuts."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.dirs = {
            label: os.path.join(cls.tmp.name, label) for label in CUTS
        }
        cls.csvs = {
            label: generate(cls.dirs[label], version, image)
            for label, (version, image) in CUTS.items()
        }

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def driver_images(self, csv_obj):
        """Container images in the CSV's install deployments that come
        from the driver's own repository (the operand containers)."""
        images = []
        deployments = csv_obj["spec"]["install"]["spec"]["deployments"]
        self.assertTrue(deployments, "the fixture CSV carries no deployments")
        for dep in deployments:
            pod = dep["spec"]["template"]["spec"]
            for key in ("containers", "initContainers"):
                for c in pod.get(key) or []:
                    if generate_bundle.parse_image(c["image"])[0] == DRIVER_REPO:
                        images.append(c["image"])
        return images

    def all_pod_images(self, csv_obj, bundle_dir):
        """Every container image the rendered install actually runs:
        the CSV install-strategy deployments plus the node DaemonSets
        shipped in the extras directory."""
        images = set()
        for dep in csv_obj["spec"]["install"]["spec"]["deployments"]:
            pod = dep["spec"]["template"]["spec"]
            for key in ("containers", "initContainers"):
                images.update(c["image"] for c in pod.get(key) or [])
        with open(os.path.join(extras_dir_for(bundle_dir),
                               "daemonsets.yaml")) as fh:
            for doc in yaml.safe_load_all(fh):
                if not doc or doc["kind"] != "DaemonSet":
                    continue
                pod = doc["spec"]["template"]["spec"]
                for key in ("containers", "initContainers"):
                    images.update(c["image"] for c in pod.get(key) or [])
        return images

    def test_relatedimages_carries_the_image_and_the_sidecars(self):
        # Issue #552: the list is the disconnected-install inventory -
        # the driver entry plus one per distinct sidecar, the
        # DaemonSet-only registrar included.
        for label, (_, image) in CUTS.items():
            with self.subTest(cut=label):
                self.assertEqual(
                    self.csvs[label]["spec"].get("relatedImages"),
                    [
                        {"name": "kubusan", "image": image},
                        {"name": "CSI_PROVISIONER", "image": SIDECAR},
                        {"name": "CSI_NODE_DRIVER_REGISTRAR",
                         "image": NODE_SIDECAR},
                    ],
                    "relatedImages must carry the --image reference "
                    "under the name kubusan plus every sidecar")

    def test_relatedimages_covers_every_runtime_image(self):
        # The effective catalog image list equals the effective runtime
        # image set (issue #552 acceptance, one disconnected fixture):
        # nothing the install runs is missing from the list, and the
        # list invents no image nothing runs.
        for label in CUTS:
            with self.subTest(cut=label):
                related = {e["image"]
                           for e in self.csvs[label]["spec"]["relatedImages"]}
                self.assertEqual(
                    related,
                    self.all_pod_images(self.csvs[label], self.dirs[label]),
                    "the CSV relatedImages list and the images the "
                    "install runs must be the same set")

    def container_env(self, csv_obj, deployment, container):
        """Env entries of one install-strategy container; fails if the
        deployment or container is not in the CSV at all."""
        for dep in csv_obj["spec"]["install"]["spec"]["deployments"]:
            if dep["name"] != deployment:
                continue
            for c in dep["spec"]["template"]["spec"]["containers"]:
                if c["name"] == container:
                    return c.get("env") or []
        self.fail(f"{deployment}/{container} missing from the generated CSV")

    def test_relatedimages_entry_name_stays_kubusan(self):
        # relatedImages is catalog metadata (mirroring/discovery), and
        # "kubusan" is the name the mirroring convention and the
        # explicit RELATED_IMAGE_KUBUSAN env entry line up with; the
        # operand reconciler reads exactly that env name (the Go-side
        # pin is operands.OperandImageOverrideEnv in the csvpolicy
        # test).
        for label, csv_obj in self.csvs.items():
            with self.subTest(cut=label):
                names = [e["name"] for e in csv_obj["spec"]["relatedImages"]]
                self.assertEqual(names.count("kubusan"), 1)

    def test_operand_image_env_on_consuming_container(self):
        # The actual delivery channel (issue #551): OLM never injects
        # RELATED_IMAGE_* from relatedImages, so the generator must
        # write RELATED_IMAGE_KUBUSAN explicitly onto every container
        # that reads it - the cluster controller manager's "manager"
        # container (operands.SetUpOperandReconciler registers only in
        # the cluster-controller-manager flavor).  A generator
        # regression dropping the entry strands node workloads on the
        # embedded tag while the CSV reports Succeeded (issue #506).
        for label, (_, image) in CUTS.items():
            with self.subTest(cut=label):
                entries = [e for e in self.container_env(
                               self.csvs[label],
                               "cluster-controller-manager", "manager")
                           if e.get("name") == "RELATED_IMAGE_KUBUSAN"]
                self.assertEqual(
                    entries,
                    [{"name": "RELATED_IMAGE_KUBUSAN", "value": image}],
                    "the consuming container must carry exactly one "
                    "RELATED_IMAGE_KUBUSAN equal to the --image "
                    "reference the CSV pins")

    def test_non_reading_containers_stay_free_of_the_env(self):
        # One entry per READER, no spraying (issue #551 acceptance):
        # containers that do not read the override must not carry it,
        # or a future consumer's absence would hide in the noise.
        for label, csv_obj in self.csvs.items():
            with self.subTest(cut=label):
                env = self.container_env(csv_obj, "cluster-controller-manager",
                                         "csi-provisioner")
                self.assertNotIn("RELATED_IMAGE_KUBUSAN",
                                 [e.get("name") for e in env])

    def test_annotation_matches_the_related_image(self):
        # docs/6 operand-mirror rule: the containerImage annotation and
        # the relatedImages entry name the same reference.
        for label, csv_obj in self.csvs.items():
            with self.subTest(cut=label):
                related = csv_obj["spec"]["relatedImages"][0]["image"]
                annotation = csv_obj["metadata"]["annotations"]["containerImage"]
                self.assertEqual(annotation, related)

    def test_pinned_deployment_images_match_the_related_image(self):
        # The invariant from the issue, on generated bundles: the
        # kubusan relatedImages entry, the explicit env entry and the
        # deployment container images name the same reference, so the
        # operand redirect can never contradict what the install
        # Deployments run.
        for label, (_, image) in CUTS.items():
            with self.subTest(cut=label):
                images = self.driver_images(self.csvs[label])
                self.assertTrue(images, "no driver container in the fixture")
                for got in images:
                    self.assertEqual(got, image)

    def test_sidecar_images_stay_untouched(self):
        # The pin rewrites only the driver's own repository (issue #226
        # override semantics); a guard nobody adds may silently widen it.
        for label, csv_obj in self.csvs.items():
            with self.subTest(cut=label):
                dep = csv_obj["spec"]["install"]["spec"]["deployments"][0]
                containers = dep["spec"]["template"]["spec"]["containers"]
                sidecars = [c["image"] for c in containers
                            if c["name"] == "csi-provisioner"]
                self.assertEqual(sidecars, [SIDECAR])


class ImageReferenceTest(unittest.TestCase):
    """Issue #552: the pin/check pipeline identifies driver containers by
    the repository parsed with OCI reference semantics, so mirror
    destinations with a registry port and digest-pinned references are
    accepted, a driver in a different repository keeps working, and CSI
    sidecars are never rewritten.  Each case runs the real generator
    over a live render whose driver images already point at the mirror
    (that is what a mirroring workflow feeds the release cut)."""

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()

    @classmethod
    def tearDownClass(cls):
        cls.tmp.cleanup()

    def run_cut(self, label, repo, image):
        bundle_dir = os.path.join(self.tmp.name, label)
        text = RENDERED.replace(DRIVER_REPO, repo)
        self.assertNotEqual(text, RENDERED, "fixture must exercise a new repo")
        csv_obj = generate(bundle_dir, "0.99.0", image, text=text)
        return bundle_dir, csv_obj

    def assert_pod(self, bundle_dir, csv_obj, repo, image):
        """Driver containers (deployments and node DaemonSets) all carry
        the release reference; foreign-repository sidecars survived."""
        pods = []
        for dep in csv_obj["spec"]["install"]["spec"]["deployments"]:
            pods.append((f"csv/{dep['name']}", dep["spec"]["template"]["spec"]))
        with open(os.path.join(extras_dir_for(bundle_dir),
                               "daemonsets.yaml")) as fh:
            for doc in yaml.safe_load_all(fh):
                if doc and doc["kind"] == "DaemonSet":
                    pods.append((f"extras/{doc['metadata']['name']}",
                                 doc["spec"]["template"]["spec"]))
        self.assertTrue(pods)
        driver_seen = sidecar_seen = 0
        for where, pod in pods:
            for key in ("containers", "initContainers"):
                for c in pod.get(key) or []:
                    image_repo, _, _ = generate_bundle.parse_image(c["image"])
                    if image_repo == repo:
                        self.assertEqual(
                            c["image"], image,
                            f"{where}/{c['name']}: driver container not "
                            "pinned to the release reference")
                        driver_seen += 1
                    else:
                        self.assertTrue(
                            image_repo.startswith("registry.k8s.io/sig-storage/"),
                            f"{where}/{c['name']}: unexpected image {c['image']}")
                        sidecar_seen += 1
        self.assertGreaterEqual(driver_seen, 2, "deployment AND DaemonSet must be checked")
        self.assertEqual(sidecar_seen, 2, "both CSI sidecars must survive untouched")

    def test_registry_port_mirror(self):
        repo = "mirror.local:5000/kubusan-csi/kubusan"
        image = f"{repo}:v0.99.0"
        bundle_dir, csv_obj = self.run_cut("port", repo, image)
        self.assert_pod(bundle_dir, csv_obj, repo, image)
        related = {e["name"]: e["image"]
                   for e in csv_obj["spec"]["relatedImages"]}
        self.assertEqual(related["kubusan"], image)
        self.assertEqual(related["CSI_PROVISIONER"], SIDECAR)

    def test_digest_pinned_release(self):
        # The regression: rsplit(":", 1) turned the destination
        # "repo@sha256:abc" into "repo@sha256", so check_images rejected
        # every digest-pinned cut.
        repo = "mirror.local:5000/kubusan-csi/kubusan"
        image = f"{repo}@sha256:{'ab' * 32}"
        bundle_dir, csv_obj = self.run_cut("digest", repo, image)
        self.assert_pod(bundle_dir, csv_obj, repo, image)
        related = {e["name"]: e["image"]
                   for e in csv_obj["spec"]["relatedImages"]}
        self.assertEqual(related["kubusan"], image)

    def test_different_repository(self):
        repo = "quay.example.org/team/kubusan"
        image = f"{repo}:v0.99.0"
        bundle_dir, csv_obj = self.run_cut("other-repo", repo, image)
        self.assert_pod(bundle_dir, csv_obj, repo, image)

    def test_unrelated_image_is_rejected(self):
        # Pinning never rewrites a repository the render does not ship:
        # --image from a stranger repo must fail loudly in check_images,
        # not silently leave the render's driver images unpinned.
        proc = generate(
            os.path.join(self.tmp.name, "stranger"), "0.99.0",
            "other.example.com/team/kubusan:v0.99.0", check=False)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("unexpected container image", proc.stderr)

    def test_parse_image_semantics(self):
        # Unit pin of the parser the pin/check pipeline and (as
        # operands.RepoOf) the Go runtime share (issue #552); the
        # table mirrors TestRepoOf in imageoverride_test.go.
        cases = [
            ("ghcr.io/kubusan-csi/kubusan:v0.99.0",
             ("ghcr.io/kubusan-csi/kubusan", "v0.99.0", None)),
            ("registry:5000/team/repo:v1",
             ("registry:5000/team/repo", "v1", None)),
            ("registry:5000/team/repo",
             ("registry:5000/team/repo", None, None)),
            ("repo@sha256:" + "0" * 64, ("repo", None, "sha256:" + "0" * 64)),
            ("reg.io/team/repo:tag@sha256:" + "0" * 64,
             ("reg.io/team/repo", "tag", "sha256:" + "0" * 64)),
            ("kubusan:latest", ("kubusan", "latest", None)),
            ("bare", ("bare", None, None)),
        ]
        for ref, want in cases:
            with self.subTest(ref=ref):
                self.assertEqual(generate_bundle.parse_image(ref), want)


class RegenerationInventoryTest(unittest.TestCase):
    """Issue #553: regeneration reconciles the whole output inventory,
    not just the files it overwrites.  Removals from the render must
    disappear from the committed tree (the reassessment reproduced a
    stale PrometheusRule surviving in extras the same way new CRDs
    appeared untracked where CI's git diff cannot see them), duplicate
    output paths must be rejected before anything is written, and the
    explicitly handwritten files must survive every rerun."""

    CRD = """
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: {plural}.kubusan.io
spec:
  group: kubusan.io
  names:
    kind: {kind}
    listKind: {kind}List
    plural: {plural}
    singular: {plural}
  scope: Namespaced
  versions:
  - name: v1alpha1
    served: true
    storage: true
    schema:
      openAPIV3Schema:
        type: object
        properties:
          spec:
            type: object
            properties:
              demo:
                type: string
                description: A demo field.
"""

    PROM_RULE = """
---
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: {name}
  namespace: kubusan-system
spec:
  groups: []
"""

    PRIORITY_CLASS = """
---
apiVersion: scheduling.k8s.io/v1
kind: PriorityClass
metadata:
  name: {name}
value: 1000000
globalDefault: false
description: duplicated on purpose for the collision test
"""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.bundle = os.path.join(self.tmp.name, "bundle")
        self.extras = os.path.join(self.tmp.name, "extras")

    def run_gen(self, check=True):
        return subprocess.run(
            [sys.executable, GENERATOR,
             "--rendered", os.path.join(self.tmp.name, "rendered.yaml"),
             "--bundle-dir", self.bundle,
             "--extras-dir", self.extras,
             "--version", "0.99.0",
             "--image", f"{DRIVER_REPO}:v0.99.0",
             "--created-at", "2026-12-18T00:00:00Z"],
            check=check, capture_output=True, text=True)

    def write_rendered(self, text):
        with open(os.path.join(self.tmp.name, "rendered.yaml"), "w") as fh:
            fh.write(text)

    @staticmethod
    def tree(root):
        found = set()
        for dirpath, _, filenames in os.walk(root):
            for fn in filenames:
                found.add(os.path.relpath(os.path.join(dirpath, fn), root))
        return found

    def test_crd_add_remove_rename(self):
        # Add.
        self.write_rendered(RENDERED + self.CRD.format(plural="alphas", kind="Alpha"))
        self.run_gen()
        self.assertIn("manifests/kubusan.io_alphas.yaml", self.tree(self.bundle))
        # Replace by a different CRD: the old file must be gone, the
        # CSV/annotations and the extras remain.
        self.write_rendered(RENDERED + self.CRD.format(plural="betas", kind="Beta"))
        self.run_gen()
        self.assertEqual(self.tree(self.bundle),
                         {"manifests/kubusan.io_betas.yaml",
                          "manifests/kubusan-operator.clusterserviceversion.yaml",
                          "metadata/annotations.yaml"},
                         "a replaced CRD must leave no stale manifest behind")
        # Remove entirely: the renamed-away CRD disappears too.
        self.write_rendered(RENDERED)
        self.run_gen()
        self.assertNotIn("manifests/kubusan.io_betas.yaml", self.tree(self.bundle))

    def test_extra_add_remove(self):
        # The exact reassessment reproduction: drop a PrometheusRule
        # from the render and regenerate - the old generated rule file
        # used to survive in extras.
        self.write_rendered(RENDERED + self.PROM_RULE.format(name="kubusan-disk"))
        self.run_gen()
        self.assertIn("kubusan-disk.prometheusrule.yaml", self.tree(self.extras))
        self.write_rendered(RENDERED)
        self.run_gen()
        self.assertNotIn("kubusan-disk.prometheusrule.yaml", self.tree(self.extras))
        # ... and an added extra appears next to the untouched ones.
        self.write_rendered(RENDERED + self.PROM_RULE.format(name="kubusan-pool"))
        self.run_gen()
        self.assertIn("kubusan-pool.prometheusrule.yaml", self.tree(self.extras))
        self.assertIn("daemonsets.yaml", self.tree(self.extras))

    def test_handwritten_files_survive(self):
        # scorecard config and the extras README are handwritten and
        # committed inside the generated trees; the reconciliation must
        # neither delete nor rewrite them.
        cfg = os.path.join(self.bundle, "tests", "scorecard", "config.yaml")
        readme = os.path.join(self.extras, "README.md")
        os.makedirs(os.path.dirname(cfg))
        os.makedirs(self.extras)
        with open(cfg, "w") as fh:
            fh.write("handwritten-scorecard-config\n")
        with open(readme, "w") as fh:
            fh.write("handwritten extras README\n")
        self.write_rendered(RENDERED)
        self.run_gen()
        with open(cfg) as fh:
            self.assertEqual(fh.read(), "handwritten-scorecard-config\n")
        with open(readme) as fh:
            self.assertEqual(fh.read(), "handwritten extras README\n")
        self.run_gen()  # rerun over published output
        with open(cfg) as fh:
            self.assertEqual(fh.read(), "handwritten-scorecard-config\n")
        with open(readme) as fh:
            self.assertEqual(fh.read(), "handwritten extras README\n")

    def test_duplicate_output_paths_rejected(self):
        # Two PriorityClasses that map to the same extras filename:
        # publishing one tree from an ambiguous inventory is refused
        # before anything is written.
        self.write_rendered(RENDERED
                            + self.PRIORITY_CLASS.format(name="dup")
                            + self.PRIORITY_CLASS.format(name="dup"))
        proc = self.run_gen(check=False)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("duplicate path", proc.stderr)
        self.assertFalse(os.path.exists(os.path.join(self.bundle, "manifests",
                                                     "kubusan-operator.clusterserviceversion.yaml")),
                         "nothing may be published when validation fails")
        self.assertFalse(os.path.exists(self.extras),
                         "nothing may be published when validation fails")


class RbacSplitterTest(unittest.TestCase):
    """Issue #554: the splitter must keep binding semantics intact -
    namespaced identity for Roles, exact subject identity, every Role
    referenced by an emitted binding preserved, installation-local
    subjects rebased (and only those), and every binding kind either
    supported or explicitly rejected before files are written."""

    RBAC = """
---
# Role referenced by BOTH a CSV-expressible and a foreign binding:
# the CSV takes the local grant, the extras must carry the Role so
# the foreign binding resolves.
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: shared
  namespace: kubusan-system
rules:
- apiGroups: [""]
  verbs: [get]
  resources: [pods]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: shared-local
  namespace: kubusan-system
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: shared}
subjects:
- {kind: ServiceAccount, name: manager}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: shared-foreign
  namespace: kubusan-system
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: shared}
subjects:
- {kind: ServiceAccount, name: prometheus-k8s, namespace: openshift-monitoring}
---
# Mixed subjects: one local SA with an EXPLICIT namespace, one
# foreign SA.  The whole binding rides the extras; the local subject
# must be rebased (namespace dropped), the foreign one must keep it.
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: mixed-role
  namespace: kubusan-system
rules:
- apiGroups: [""]
  verbs: [list]
  resources: [events]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: mixed-binding
  namespace: kubusan-system
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: mixed-role}
subjects:
- {kind: ServiceAccount, name: manager, namespace: kubusan-system}
- {kind: ServiceAccount, name: prometheus-k8s, namespace: openshift-monitoring}
---
# Foreign ClusterRoleBinding: classifiable AND emittable.
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: ext-view
rules:
- apiGroups: [""]
  verbs: [watch]
  resources: [configmaps]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: ext-binding
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: ext-view}
subjects:
- {kind: ServiceAccount, name: collector, namespace: monitoring}
---
# ClusterRole referenced by a local AND a foreign ClusterRoleBinding:
# CSV clusterPermissions plus extras copy, so ext-crb resolves.
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: shared-crole
rules:
- apiGroups: [""]
  verbs: [get]
  resources: [nodes]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: shared-crole-local
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: shared-crole}
subjects:
- {kind: ServiceAccount, name: manager, namespace: kubusan-system}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: ext-crb
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: shared-crole}
subjects:
- {kind: ServiceAccount, name: collector, namespace: monitoring}
---
# Equal Role names in different namespaces: distinct identities, and
# the tenant-a Role is only referenced by a foreign-subject binding.
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: dupe
  namespace: kubusan-system
rules:
- apiGroups: [""]
  verbs: [get]
  resources: [secrets]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: dupe-local
  namespace: kubusan-system
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: dupe}
subjects:
- {kind: ServiceAccount, name: manager}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: dupe
  namespace: tenant-a
rules:
- apiGroups: [""]
  verbs: [list]
  resources: [configmaps]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: dupe-tenant-a
  namespace: tenant-a
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: dupe}
subjects:
- {kind: ServiceAccount, name: app, namespace: tenant-a}
"""

    # Conceptual install namespace for the comparison below: extras
    # carry no namespace and CSV permissions follow the subscription,
    # so the effective assignment must be independent of it.
    INSTALL_NS = "weird-ns"

    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.TemporaryDirectory()
        cls.addClassCleanup(cls.tmp.cleanup)
        cls.bundle = os.path.join(cls.tmp.name, "bundle")
        cls.extras = extras_dir_for(cls.bundle)
        cls.csv = generate(cls.bundle, "0.99.0", f"{DRIVER_REPO}:v0.99.0",
                           text=RENDERED + cls.RBAC)
        cls.extra_objs = []
        for fn in sorted(os.listdir(cls.extras)):
            with open(os.path.join(cls.extras, fn)) as fh:
                cls.extra_objs += [d for d in yaml.safe_load_all(fh) if d]

    def extras_of(self, kind, name=None):
        return [o for o in self.extra_objs
                if o["kind"] == kind and (name is None or o["metadata"]["name"] == name)]

    def csv_sa_rules(self, section, sa):
        for entry in self.csv["spec"]["install"]["spec"][section]:
            if entry["serviceAccountName"] == sa:
                return entry["rules"]
        return []

    def test_shared_role_in_csv_and_extras(self):
        # The reproduced defect: a Role referenced by a local AND a
        # foreign binding left the extras binding pointing at a Role
        # absent from extras.
        self.assertTrue(self.extras_of("Role", "shared"),
                        "shared Role must ride the extras")
        binding = self.extras_of("RoleBinding", "shared-foreign")
        self.assertEqual(len(binding), 1)
        self.assertEqual(binding[0]["roleRef"]["name"], "shared")
        # The local grant still reaches the CSV.
        self.assertIn({"apiGroups": [""], "verbs": ["get"], "resources": ["pods"]},
                      self.csv_sa_rules("permissions", "manager"))

    def test_mixed_subjects_rebase_only_local(self):
        binding = self.extras_of("RoleBinding", "mixed-binding")
        self.assertEqual(len(binding), 1)
        self.assertNotIn("namespace", binding[0]["metadata"],
                         "binding metadata must be rebased")
        subjects = {s["name"]: s for s in binding[0]["subjects"]}
        self.assertNotIn("namespace", subjects["manager"],
                         "installation-local subject must lose the render "
                         "namespace so it resolves in the install namespace")
        self.assertEqual(subjects["prometheus-k8s"]["namespace"],
                         "openshift-monitoring",
                         "foreign subject keeps its explicit namespace")
        # mixed-role is referenced by an extras binding -> extras.
        self.assertTrue(self.extras_of("Role", "mixed-role"))

    def test_foreign_clusterrolebinding_emitted(self):
        crb = self.extras_of("ClusterRoleBinding", "ext-binding")
        self.assertEqual(len(crb), 1,
                         "a foreign ClusterRoleBinding must be emittable")
        self.assertEqual(crb[0]["subjects"],
                         [{"kind": "ServiceAccount", "name": "collector",
                           "namespace": "monitoring"}])
        self.assertTrue(self.extras_of("ClusterRole", "ext-view"))

    def test_shared_clusterrole_in_both(self):
        self.assertIn({"apiGroups": [""], "verbs": ["get"], "resources": ["nodes"]},
                      self.csv_sa_rules("clusterPermissions", "manager"))
        self.assertTrue(self.extras_of("ClusterRole", "shared-crole"),
                        "extras ext-crb must find its ClusterRole")

    def test_equal_names_across_namespaces(self):
        # The kubusan-system "dupe" goes to the CSV with ITS rules;
        # the tenant-a "dupe" rides the extras with ITS rules - no
        # name-keyed collision may swap or drop either.
        self.assertIn({"apiGroups": [""], "verbs": ["get"], "resources": ["secrets"]},
                      self.csv_sa_rules("permissions", "manager"))
        self.assertNotIn({"apiGroups": [""], "verbs": ["list"], "resources": ["configmaps"]},
                         self.csv_sa_rules("permissions", "manager"))
        dupe = self.extras_of("Role", "dupe")
        self.assertEqual(len(dupe), 1)
        self.assertEqual(dupe[0]["rules"],
                         [{"apiGroups": [""], "verbs": ["list"],
                           "resources": ["configmaps"]}])

    @staticmethod
    def _subject_key(subject, default_ns):
        if subject.get("namespace") in (None, "", "kubusan-system"):
            return (default_ns, subject["name"])
        return (subject["namespace"], subject["name"])

    @staticmethod
    def _grant_keys(rules):
        """Effective grants as atomic tuples (issue #557).

        The comparison switched from whole-rule json to rule_atoms()
        when the CSV projection started merging demonstrably equivalent
        overlap (dedupe_rules): the CSV's rule SHAPES may then differ
        from the render while every atomic (group, resource, verb,
        resourceNames) grant must survive exactly.  Comparing atoms is
        strictly stronger than comparing rule dicts - it catches
        widening the render never granted, not just reshaping.
        """
        atoms = set()
        for r in rules or []:
            atoms |= generate_bundle.rule_atoms(r)
        return sorted(json.dumps(a) for a in atoms)

    def _rendered_assignment(self):
        """subject identity -> effective grant keys straight from the render."""
        docs = [d for d in yaml.safe_load_all(RENDERED + self.RBAC) if d]
        roles = {(d["metadata"].get("namespace"), d["metadata"]["name"]): d
                 for d in docs if d["kind"] == "Role"}
        croles = {d["metadata"]["name"]: d for d in docs if d["kind"] == "ClusterRole"}
        assignment = {}

        def add(subject, rules, default_ns):
            key = self._subject_key(subject, default_ns)
            assignment.setdefault(key, set()).update(self._grant_keys(rules))

        for d in docs:
            if d["kind"] == "RoleBinding":
                role = roles[(d["metadata"].get("namespace"), d["roleRef"]["name"])]
                for s in d.get("subjects") or []:
                    add(s, role["rules"], self.INSTALL_NS)
            elif d["kind"] == "ClusterRoleBinding":
                role = croles[d["roleRef"]["name"]]
                for s in d.get("subjects") or []:
                    add(s, role["rules"], self.INSTALL_NS)
        return assignment

    def _published_assignment(self):
        """The same map rebuilt from CSV + extras as they would apply
        into INSTALL_NS - the rebasing proof (issue #554)."""
        assignment = {}

        def add(key, rules):
            assignment.setdefault(key, set()).update(self._grant_keys(rules))

        for entry in self.csv["spec"]["install"]["spec"]["permissions"]:
            add((self.INSTALL_NS, entry["serviceAccountName"]), entry["rules"])
        for entry in self.csv["spec"]["install"]["spec"]["clusterPermissions"]:
            add((self.INSTALL_NS, entry["serviceAccountName"]), entry["rules"])
        roles = {o["metadata"]["name"]: o for o in self.extra_objs if o["kind"] == "Role"}
        croles = {o["metadata"]["name"]: o for o in self.extra_objs
                  if o["kind"] == "ClusterRole"}
        for o in self.extra_objs:
            if o["kind"] == "RoleBinding":
                role = roles[o["roleRef"]["name"]]
                for s in o.get("subjects") or []:
                    ns = s.get("namespace") or self.INSTALL_NS
                    add((ns, s["name"]), role["rules"])
            elif o["kind"] == "ClusterRoleBinding":
                role = croles[o["roleRef"]["name"]]
                for s in o.get("subjects") or []:
                    ns = s.get("namespace") or self.INSTALL_NS
                    add((ns, s["name"]), role["rules"])
        return assignment

    def test_effective_rules_survive_rebasing(self):
        self.assertEqual(self._rendered_assignment(),
                         self._published_assignment(),
                         "rule assignments rendered vs. CSV+extras after "
                         "rebasing to a different install namespace must match")

    def test_unsupported_binding_shapes_rejected_before_writing(self):
        for label, doc, needle in [
            ("RoleBinding to a ClusterRole",
             """
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: sneaky
rules: []
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: sneaky-binding
  namespace: kubusan-system
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: sneaky}
subjects:
- {kind: ServiceAccount, name: manager}
""", "roleRef.kind"),
            ("dangling roleRef",
             """
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: dangling
  namespace: kubusan-system
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: nowhere}
subjects:
- {kind: ServiceAccount, name: manager}
""", "does not contain"),
        ]:
            with self.subTest(shape=label):
                other = os.path.join(self.tmp.name, f"reject-{label}")
                proc = generate(other, "0.99.0", f"{DRIVER_REPO}:v0.99.0",
                                text=RENDERED + doc, check=False)
                self.assertNotEqual(proc.returncode, 0)
                self.assertIn(needle, proc.stderr)
                # Rejected BEFORE writing: no published output.
                self.assertFalse(os.path.exists(os.path.join(other, "manifests")))


class RbacDedupeTest(unittest.TestCase):
    """Issue #557: the CSV projection merges the Roles/ClusterRoles of
    one ServiceAccount into a single rule list; merge_rules only
    removed identical WHOLE rules, so rules overlapping atomically
    (identical group/resource/verb/resourceNames tuples inside
    differently shaped rules) shipped as demonstrably equivalent
    duplicates - 8 in the operator's namespaced block, 13 in the CSI
    controller's cluster block of the committed CSV.  dedupe_rules
    must remove exactly the overlap: every atomic grant survives, no
    grant is ever added."""

    def test_atom_expansion_covers_every_field(self):
        atoms = generate_bundle.rule_atoms({
            "apiGroups": ["", "apps"],
            "resources": ["deployments"],
            "verbs": ["get", "list"],
            "resourceNames": ["b", "a"],
        })
        self.assertEqual(atoms, {
            ("resource", g, "deployments", v, ("a", "b"))
            for g in ("", "apps") for v in ("get", "list")})
        # nonResourceURLs keep their apiGroup (the verbs apply to the
        # URLs WITHIN those groups).
        atoms = generate_bundle.rule_atoms({
            "apiGroups": [""],
            "nonResourceURLs": ["/healthz"],
            "verbs": ["get"],
        })
        self.assertEqual(atoms, {("url", "", "/healthz", "get", ())})

    def test_overlap_removed_grants_identical(self):
        rules = [
            {"apiGroups": [""], "resources": ["services"],
             "verbs": ["get", "list", "watch", "create", "update", "patch"]},
            {"apiGroups": [""], "resources": ["services", "endpoints"],
             "verbs": ["get", "list", "watch"]},
        ]
        out = generate_bundle.dedupe_rules(rules, "test")
        # The overlap (core services get/list/watch) is gone...
        self.assertNotIn(rules[1], out)
        # ...but both grants survive atomically, and no atom appeared.
        before = set().union(*(generate_bundle.rule_atoms(r) for r in rules))
        after = set().union(*(generate_bundle.rule_atoms(r) for r in out))
        self.assertEqual(before, after)
        # The untouched first rule keeps its exact shape.
        self.assertEqual(out[0], rules[0])
        # The residue names only what the first rule did not grant.
        self.assertEqual(out[1], {"apiGroups": [""],
                                  "resources": ["endpoints"],
                                  "verbs": ["get", "list", "watch"]})

    def test_name_pinned_rules_never_merge_into_open_ones(self):
        # Same group/resource/verbs, one rule name-pinned: the pinned
        # atoms are DIFFERENT grants (the API server checks
        # resourceNames); merging them into the open rule would widen
        # the grant to every pod in the namespace.
        pinned = {"apiGroups": [""], "resources": ["secrets"],
                  "verbs": ["get"], "resourceNames": ["kubusan-nbd-tls"]}
        open_rule = {"apiGroups": [""], "resources": ["secrets"],
                     "verbs": ["create"]}
        out = generate_bundle.dedupe_rules([pinned, open_rule], "test")
        self.assertEqual(out, [pinned, open_rule])
        # The pinned rule first, then one fully covered by it: dropped
        # only because the atoms are identical, not because of shape.
        out = generate_bundle.dedupe_rules(
            [pinned, dict(pinned)], "test")
        self.assertEqual(out, [pinned])

    def test_whole_duplicates_and_empty_residue(self):
        rules = [
            {"apiGroups": [""], "resources": ["events"], "verbs": ["create"]},
            {"apiGroups": [""], "resources": ["events"], "verbs": ["create"]},
        ]
        self.assertEqual(generate_bundle.dedupe_rules(rules, "test"),
                         [rules[0]])

    def test_simplification_guard_fails_closed(self):
        # The before/after effective-grant comparison must catch a
        # broken rebuild instead of shipping a widened (or narrowed)
        # CSV: sabotage _subtract_grants and expect a hard exit.
        original = generate_bundle._subtract_grants
        generate_bundle._subtract_grants = lambda rule, remaining: [
            {"apiGroups": [""], "resources": ["pods"], "verbs": ["delete"]}]
        try:
            with self.assertRaises(SystemExit):
                generate_bundle.dedupe_rules(
                    [{"apiGroups": [""], "resources": ["events"],
                      "verbs": ["get"]}], "test/fixture")
        finally:
            generate_bundle._subtract_grants = original

    def test_generator_output_grants_equal_render(self):
        # End-to-end: for the RBAC fixture above, the CSV's merged
        # per-SA blocks carry exactly the atoms the render assigned
        # (RbacSplitterTest compares the same thing across rebasing).
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        bundle = os.path.join(tmp.name, "bundle")
        csv_obj = generate(bundle, "0.99.0", f"{DRIVER_REPO}:v0.99.0",
                           text=RENDERED + RbacSplitterTest.RBAC)
        # Every CSV rule block must be free of atomic overlap:
        # deduped rules never repeat a tuple across or within rules.
        for section in ("permissions", "clusterPermissions"):
            for entry in csv_obj["spec"]["install"]["spec"][section]:
                seen = set()
                for rule in entry["rules"]:
                    atoms = generate_bundle.rule_atoms(rule)
                    self.assertFalse(seen & atoms,
                                     f"overlap survived in {section}/"
                                     f"{entry['serviceAccountName']}: "
                                     f"{sorted(seen & atoms)}")
                    seen |= atoms


class GatedKindsParityTest(unittest.TestCase):
    """Issue #557: hack/generate_operands.py reports which operand kinds
    the reconciler gates on API presence.  The report table and Go's
    discovery behaviour (internal/operator/operands/reconciler.go
    gatedResources plus the SCC kind handled by ensureNodeSCC) must
    stay one inventory.  The robust enforcement is the go/ast version
    in internal/operator/csvpolicy/gatedkinds_test.go; this side keeps
    the Python suite self-contained - the CI bundle job runs this file
    without a Go toolchain step for it."""

    RECONCILER = os.path.join(REPO_ROOT, "internal", "operator", "operands",
                              "reconciler.go")

    def test_gated_kinds_match_the_reconciler(self):
        import generate_operands
        with open(self.RECONCILER) as fh:
            src = fh.read()
        kinds_block = re.search(
            r"var gatedResources = map\[string\]struct\{[^}]*\}\{(.*?)\n\}",
            src, re.S)
        self.assertIsNotNone(
            kinds_block,
            "gatedResources not found - the reconciler's gate set moved; "
            "update this inventory (issue #557)")
        go_kinds = set()
        for ident in re.findall(r"^\t(\w+Kind):", kinds_block.group(1), re.M):
            const = re.search(
                rf'\b{ident}\s*=\s*"([A-Za-z]+)"', src)
            self.assertIsNotNone(
                const, f"gatedResources key {ident} has no resolvable "
                       f"string constant (issue #557)")
            go_kinds.add(const.group(1))
        # SCC is API-gated by the grant step (ensureNodeSCC), not the
        # generic gated apply loop - the sccKind constant is its named
        # coupling into the inventory.
        scc = re.search(r'\bsccKind\s*=\s*"([A-Za-z]+)"', src)
        self.assertIsNotNone(scc, "sccKind constant not found (issue #557)")
        go_kinds.add(scc.group(1))
        self.assertEqual(go_kinds, set(generate_operands.GATED_KINDS),
                         "GATED_KINDS drifted from the reconciler's gate set "
                         "(issue #557) - fix both sides together")


if __name__ == "__main__":
    unittest.main()
