// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"bufio"
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

//go:generate ../../../hack/generate-operands.sh

// manifestsYAML is the generated operand set (see hack/generate_operands.py
// and the header inside the file).  Regenerate with
// `hack/generate-operands.sh` or `make operands` after changing
// deploy/kubernetes; the CI bundle job fails on drift.
//
//go:embed manifests.yaml
var manifestsYAML []byte

// Manifests returns the embedded operand objects in file order; Reconcile
// imposes the apply order (see applyOrder).
func Manifests() ([]*unstructured.Unstructured, error) {
	return parseManifests(manifestsYAML)
}

func parseManifests(data []byte) ([]*unstructured.Unstructured, error) {
	var objs []*unstructured.Unstructured
	reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
	for i := 0; ; i++ {
		doc, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("operand manifest document %d: %w", i, err)
		}
		if len(bytes.TrimSpace(doc)) == 0 {
			continue
		}
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal(doc, obj); err != nil {
			return nil, fmt.Errorf("operand manifest document %d: %w", i, err)
		}
		if obj.GetKind() == "" {
			// A comment-only or "null" document; harmless separator.
			continue
		}
		if obj.GetName() == "" {
			return nil, fmt.Errorf("operand manifest document %d (%s) has no name",
				i, obj.GetKind())
		}
		objs = append(objs, obj)
	}
	if len(objs) == 0 {
		return nil, errors.New("embedded operand manifests contain no objects")
	}
	return objs, nil
}
