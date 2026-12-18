#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Generator invariants for the OLM bundle CSV (issue #506).

The v0.25.0 acceptance round proved the hard way what a generated CSV
without relatedImages does: the operand re-renders its node DaemonSets
from the manifests embedded in its image, so every node pod pulled the
tag baked in at build time - for the v0.25.0-rc1 bundle that was a
release tag that never existed on ghcr - while OLM happily reported the
CSV Succeeded.  The only channel that gets --image onto the nodes is
the RELATED_IMAGE_KUBUSAN env OLM injects from the CSV's relatedImages
(internal/operator/operands/imageoverride.go), so relatedImages
emission must be unconditional for EVERY generated bundle, final or
prerelease, and must name the same reference as the pinned deployment
containers and the containerImage annotation.

These tests run the real generator over a synthetic render once as a
final and once as a prerelease cut and pin that invariant.  The
committed bundle's own copy of the pin lives in
internal/operator/csvpolicy/relatedimages_test.go.

Run: python3 hack/test_generate_bundle.py
"""

import os
import subprocess
import sys
import tempfile
import unittest

import yaml

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
GENERATOR = os.path.join(REPO_ROOT, "hack", "generate_bundle.py")

DRIVER_REPO = "ghcr.io/kubusan-csi/kubusan"
SIDECAR = "registry.k8s.io/sig-storage/csi-provisioner:v5.4.0"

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
"""

# One final and one prerelease cut; the prerelease row is the issue-
# #506 regression (before the fix was understood, rc builds in the lab
# shipped CSVs without relatedImages).
CUTS = {
    "final": ("0.99.0", f"{DRIVER_REPO}:v0.99.0"),
    "prerelease": ("0.99.0-rc1", f"{DRIVER_REPO}:v0.99.0-rc1"),
}


def generate(bundle_dir, version, image):
    """Run the real generator over the fixture; return the parsed CSV."""
    rendered = os.path.join(bundle_dir, "rendered.yaml")
    os.makedirs(bundle_dir, exist_ok=True)
    with open(rendered, "w") as fh:
        fh.write(RENDERED)
    subprocess.run(
        [sys.executable, GENERATOR,
         "--rendered", rendered,
         "--bundle-dir", bundle_dir,
         "--extras-dir", os.path.join(bundle_dir, "extras"),
         "--version", version,
         "--image", image,
         # Pinned so a rerun is deterministic; irrelevant to the asserts.
         "--created-at", "2026-12-18T00:00:00Z"],
        check=True, capture_output=True, text=True)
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
        cls.csvs = {
            label: generate(os.path.join(cls.tmp.name, label), version, image)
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
                    if c["image"].split(":")[0] == DRIVER_REPO:
                        images.append(c["image"])
        return images

    def test_relatedimages_carries_exactly_the_image(self):
        for label, (_, image) in CUTS.items():
            with self.subTest(cut=label):
                self.assertEqual(
                    self.csvs[label]["spec"].get("relatedImages"),
                    [{"name": "kubusan", "image": image}],
                    "relatedImages must carry exactly the --image "
                    "reference under the name kubusan")

    def test_entry_name_derives_the_operand_override_env(self):
        # OLM derives the env name as RELATED_IMAGE_<NAME uppercased>;
        # the operand reconciler reads exactly that (the Go-side pin is
        # operands.OperandImageOverrideEnv in the csvpolicy test).
        for label, csv_obj in self.csvs.items():
            with self.subTest(cut=label):
                names = [e["name"] for e in csv_obj["spec"]["relatedImages"]]
                self.assertEqual(
                    ["RELATED_IMAGE_" + n.upper() for n in names],
                    ["RELATED_IMAGE_KUBUSAN"])

    def test_annotation_matches_the_related_image(self):
        # docs/6 operand-mirror rule: the containerImage annotation and
        # the relatedImages entry name the same reference.
        for label, csv_obj in self.csvs.items():
            with self.subTest(cut=label):
                related = csv_obj["spec"]["relatedImages"][0]["image"]
                annotation = csv_obj["metadata"]["annotations"]["containerImage"]
                self.assertEqual(annotation, related)

    def test_pinned_deployment_images_match_the_related_image(self):
        # The invariant from the issue, on generated bundles: the kubusan
        # relatedImages entry equals the deployment container images, so
        # OLM's injected RELATED_IMAGE_KUBUSAN can never contradict what
        # the install Deployments run.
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


if __name__ == "__main__":
    unittest.main()
