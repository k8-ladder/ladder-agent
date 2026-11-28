// Package appsecrets writes app env secrets directly into the cluster. It
// accepts neither arbitrary manifests nor reads that return secret values.
package appsecrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/k8-ladder/ladder-agent/internal/kube"
	"github.com/k8-ladder/ladder-agent/internal/platform"
	"github.com/k8-ladder/ladder-agent/protocol"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	appRE     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,51}[a-z0-9])?$`)
	nsRE      = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	versionRE = regexp.MustCompile(`^[a-f0-9]{32}$`)
	keyRE     = regexp.MustCompile(`^[-._A-Za-z0-9]{1,253}$`)
)

// validIdentity checks an app, its namespace and a Secret name
// ladder-<app>-<kind>-<32 hex digits> before anything touches the API.
func validIdentity(app, namespace, name, kind string) bool {
	prefix := "ladder-" + app + "-" + kind + "-"
	return appRE.MatchString(app) && nsRE.MatchString(namespace) &&
		namespace != "ladder" && namespace != "argocd" && !strings.HasPrefix(namespace, "kube-") &&
		strings.HasPrefix(name, prefix) && versionRE.MatchString(strings.TrimPrefix(name, prefix))
}

func Create(ctx context.Context, k *kube.Clients, req protocol.AppSecretsCreate) error {
	if !validIdentity(req.App, req.Namespace, req.Name, "env") {
		return protocol.Errorf(protocol.CodeBadRequest, "Invalid app secret identity")
	}
	if len(req.Values) == 0 || len(req.Values) > 256 {
		return protocol.Errorf(protocol.CodeBadRequest, "Set between 1 and 256 secret keys")
	}
	data, size := make(map[string][]byte, len(req.Values)), 0
	for key, value := range req.Values {
		if !keyRE.MatchString(key) {
			return protocol.Errorf(protocol.CodeBadRequest, "Invalid secret key")
		}
		size += len(key) + len(value)
		data[key] = []byte(value)
	}
	if size > 512<<10 {
		return protocol.Errorf(protocol.CodeBadRequest, "Secret values exceed 512 KiB")
	}
	return write(ctx, k, req.App, req.Namespace, req.Name, corev1.SecretTypeOpaque, data)
}

// registryRE is a registry's host with an optional port, as an image
// reference names it: ghcr.io, registry.gitlab.com, localhost:5000.
var registryRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*(:[0-9]{1,5})?$`)

// CreateRegistry writes the pull Secret of an app's image in a private
// registry: kubernetes.io/dockerconfigjson with one registry, which the app's
// pods name in imagePullSecrets. The password is never returned or logged.
func CreateRegistry(ctx context.Context, k *kube.Clients, req protocol.AppRegistryCreate) error {
	if !validIdentity(req.App, req.Namespace, req.Name, "registry") {
		return protocol.Errorf(protocol.CodeBadRequest, "Invalid registry secret identity")
	}
	if !registryRE.MatchString(req.Server) || len(req.Server) > 253 {
		return protocol.Errorf(protocol.CodeBadRequest, "Use a registry host like ghcr.io")
	}
	if req.Username == "" || len(req.Username) > 256 || strings.ContainsAny(req.Username, ":\n") {
		return protocol.Errorf(protocol.CodeBadRequest, "Use a registry user name without ':'")
	}
	if req.Password == "" || len(req.Password) > 8<<10 {
		return protocol.Errorf(protocol.CodeBadRequest, "Use a password or token of up to 8 KiB")
	}
	server := req.Server
	if server == "docker.io" || server == "index.docker.io" {
		// Docker Hub's credentials go under its old address.
		server = "https://index.docker.io/v1/"
	}
	cfg, err := json.Marshal(map[string]any{"auths": map[string]any{server: map[string]string{
		"username": req.Username,
		"password": req.Password,
		"auth":     base64.StdEncoding.EncodeToString([]byte(req.Username + ":" + req.Password)),
	}}})
	if err != nil {
		return protocol.Errorf(protocol.CodeInternal, "Could not build the registry secret")
	}
	return write(ctx, k, req.App, req.Namespace, req.Name, corev1.SecretTypeDockerConfigJson, map[string][]byte{corev1.DockerConfigJsonKey: cfg})
}

// write creates an immutable Secret of an app in its namespace, making the
// namespace when it is missing. A Secret of the same name and data is this
// request's, sent again after a lost answer.
func write(ctx context.Context, k *kube.Clients, app, namespace, name string, typ corev1.SecretType, data map[string][]byte) error {
	// Typed clients avoid kubectl's last-applied annotation and any echo of
	// submitted values. Kubernetes/admission errors may contain the request:
	// return only fixed messages to the cloud and the link logger.
	// The namespace of an app is one Ladder made, labelled so: apps sync
	// only into those (spec §5.8), and no other namespace gets Secrets.
	ns, err := k.Kube.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = k.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: namespace, Labels: map[string]string{platform.AppsLabel: "true"},
		}}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return protocol.Errorf(protocol.CodeConflict, "The app namespace was just made; try again")
		}
		if err != nil {
			return protocol.Errorf(protocol.CodeInternal, "Could not create the app namespace")
		}
	} else if err != nil {
		return protocol.Errorf(protocol.CodeInternal, "Could not read the app namespace")
	} else if ns.Labels[platform.AppsLabel] != "true" {
		return protocol.Errorf(protocol.CodeFailedPrecondition, "Namespace %s is not one Ladder made for apps (label %s=true)", namespace, platform.AppsLabel)
	}
	immutable := true
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: namespace,
		Labels: map[string]string{"ladder.dev/app-secrets": app},
	}, Type: typ, Immutable: &immutable, Data: data}
	secrets := k.Kube.CoreV1().Secrets(namespace)
	_, err = secrets.Create(ctx, s, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		// Retrying a failed Git write is safe, but a version never changes.
		cur, readErr := secrets.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsForbidden(readErr) {
			// The agent writes Secrets it may not read back. The name is
			// a random version per change: one that exists is this change's,
			// sent again after a lost answer.
			return nil
		}
		if readErr != nil {
			return protocol.Errorf(protocol.CodeInternal, "Could not check the secret version")
		}
		same := cur.Labels["ladder.dev/app-secrets"] == app && cur.Type == typ && cur.Immutable != nil && *cur.Immutable && len(cur.Data) == len(data)
		for key, value := range data {
			old, ok := cur.Data[key]
			same = same && ok && bytes.Equal(old, value)
		}
		if !same {
			return protocol.Errorf(protocol.CodeConflict, "This secret version already exists; edit the value and try again")
		}
		return nil
	}
	if apierrors.IsForbidden(err) && typ == corev1.SecretTypeDockerConfigJson {
		// The platform from before app.registry.create allows only Opaque.
		return protocol.Errorf(protocol.CodeFailedPrecondition, "The cluster does not let the agent write pull Secrets yet: give it setup access once, with the command the Cluster page shows")
	}
	if err != nil {
		return protocol.Errorf(protocol.CodeInternal, "Could not save the app secrets")
	}
	return nil
}
