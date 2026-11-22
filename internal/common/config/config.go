// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"os"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"gitlab.com/kubesan/kubesan/api/v1alpha1"
)

const (
	// + Don't forget to update deploy/kubernetes/kustomization.yaml
	// + when bumping this version string for a release.
	Version         = "v0.12.1"
	AppNameLabel    = "app.kubernetes.io/name"
	AppVersionLabel = "app.kubernetes.io/version"

	CsiSocketPath = "/run/csi/socket"

	LvmProfileName = "kubesan"
	LvmProfile     = "" +
		"# This file is part of the KubeSAN CSI plugin and may be automatically\n" +
		"# updated. Do not edit!\n" +
		"\n" +
		"activation {\n" +
		"        thin_pool_autoextend_threshold=95\n" +
		"        thin_pool_autoextend_percent=20\n" +
		"}\n"
)

var (
	Domain              = v1alpha1.Group
	Finalizer           = Domain + "/finalizer"
	CloneSourceLabel    = Domain + "/cloneSourcePool"
	PopulationNodeLabel = Domain + "/populationNode"

	CommonLabels = map[string]string{
		AppNameLabel:    "kubesan",
		AppVersionLabel: Version,
	}

	LocalNodeName = os.Getenv("NODE_NAME")
	PodName       = os.Getenv("POD_NAME")
	PodIP         = os.Getenv("POD_IP")

	Namespace string

	// NamespaceErr records why Namespace could not be determined during
	// package initialization.  Binaries must fail fast when it is set
	// (see cmd/main.go); importing code — most importantly tests — must
	// not panic, so init() never does.
	NamespaceErr error

	Scheme = runtime.NewScheme()

	MaxConcurrentReconciles int

	ErrCannotDetermineNamespace = errors.New("could not determine namespace from service account or WATCH_NAMESPACE env var")
)

func init() {
	Namespace, NamespaceErr = getNamespace()

	utilruntime.Must(clientgoscheme.AddToScheme(Scheme))

	utilruntime.Must(v1alpha1.AddToScheme(Scheme))
	// +kubebuilder:scaffold:scheme
}

// serviceAccountNamespaceFile is a variable so tests can point it at a
// temporary file.
var serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

func getNamespace() (string, error) {
	namespace, present := os.LookupEnv("WATCH_NAMESPACE")
	if present {
		return namespace, nil
	}

	data, err := os.ReadFile(serviceAccountNamespaceFile)
	if err != nil {
		return "", errors.Join(ErrCannotDetermineNamespace, err)
	}

	return string(data), nil
}
