package appsecrets

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/k8-ladder/ladder-agent/internal/kube"
	"github.com/k8-ladder/ladder-agent/protocol"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Cluster secrets are shared by the apps of a cluster. Each version is a
// Secret ladder-cs-<name>-<version> in the agent's namespace, where the agent
// may read Secrets. An app uses a version through an immutable copy in its
// own namespace, since a secretKeyRef cannot reach another namespace. Values
// never leave the cluster: the list gives each value's length and the start
// of its SHA-256.
const (
	clusterLabel = "ladder.dev/cluster-secret"
	typeLabel    = "ladder.dev/cluster-secret-type"
	versionLabel = "ladder.dev/cluster-secret-version"
	deletedLabel = "ladder.dev/deleted-cluster-secret"
	copyLabel    = "ladder.dev/cluster-secret-copy"
	setByKey     = "ladder.dev/set-by"
	setAtKey     = "ladder.dev/set-at"
)

// clusterNameRE leaves room in a copy's name, ladder-cs-<name>-registry-<32
// hex digits>, under the 253 characters of a Secret's name.
var clusterNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,38}[a-z0-9])?$`)

// now is the clock of new versions; tests replace it.
var now = time.Now

func sourceName(name, version string) string { return "ladder-cs-" + name + "-" + version }

// copyName is the Secret a version gets in an app's namespace. A pull
// Secret's name carries -registry-, which the policy ladder-agent-secrets
// asks of every pull Secret the agent writes.
func copyName(typ, name, version string) string {
	if typ == protocol.ClusterSecretRegistry {
		return "ladder-cs-" + name + "-registry-" + version
	}
	return sourceName(name, version)
}

// PutCluster adds a version of a cluster secret in the agent's namespace.
func PutCluster(ctx context.Context, k *kube.Clients, namespace string, req protocol.ClusterSecretPut) error {
	if !clusterNameRE.MatchString(req.Name) {
		return protocol.Errorf(protocol.CodeBadRequest, "Use a name of lowercase letters, digits and '-', up to 40 characters")
	}
	if !versionRE.MatchString(req.Version) {
		return protocol.Errorf(protocol.CodeBadRequest, "Use a random 32-digit hexadecimal version")
	}
	if len(req.SetBy) > 254 || strings.ContainsAny(req.SetBy, "\r\n") {
		return protocol.Errorf(protocol.CodeBadRequest, "Invalid author")
	}
	var data map[string][]byte
	switch req.Type {
	case protocol.ClusterSecretGeneric:
		if req.Server != "" || req.Username != "" || req.Password != "" {
			return protocol.Errorf(protocol.CodeBadRequest, "A generic secret has keys, not a registry login")
		}
		var err error
		if data, err = secretData(req.Values); err != nil {
			return err
		}
	case protocol.ClusterSecretRegistry:
		if len(req.Values) != 0 {
			return protocol.Errorf(protocol.CodeBadRequest, "A registry login has a server, a user and a password, not keys")
		}
		if err := validRegistry(req.Server, req.Username, req.Password); err != nil {
			return err
		}
		data = map[string][]byte{"server": []byte(req.Server), "username": []byte(req.Username), "password": []byte(req.Password)}
	default:
		return protocol.Errorf(protocol.CodeBadRequest, "Use the type generic or registry")
	}
	secrets := k.Kube.CoreV1().Secrets(namespace)
	versions, err := secrets.List(ctx, metav1.ListOptions{LabelSelector: clusterLabel + "=" + req.Name})
	if err != nil {
		return protocol.Errorf(protocol.CodeInternal, "Could not read the cluster secrets")
	}
	for _, s := range versions.Items {
		if typ := s.Labels[typeLabel]; source(&s) && typ != req.Type {
			return protocol.Errorf(protocol.CodeConflict, "Cluster secret %s is a %s: pick another name", req.Name, typeName(typ))
		}
	}
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: sourceName(req.Name, req.Version), Namespace: namespace,
		Labels:      map[string]string{clusterLabel: req.Name, typeLabel: req.Type, versionLabel: req.Version},
		Annotations: map[string]string{setAtKey: now().UTC().Format(time.RFC3339)},
	}, Type: corev1.SecretTypeOpaque, Data: data}
	if req.SetBy != "" {
		s.Annotations[setByKey] = req.SetBy
	}
	// Not immutable: without the right to delete Secrets, the agent deletes a
	// cluster secret by emptying its versions. It changes no value otherwise.
	_, err = secrets.Create(ctx, s, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		cur, readErr := secrets.Get(ctx, s.Name, metav1.GetOptions{})
		if readErr != nil {
			return protocol.Errorf(protocol.CodeInternal, "Could not check the secret version")
		}
		if !sameSecret(cur, s) {
			return protocol.Errorf(protocol.CodeConflict, "This secret version already exists; try again")
		}
		return nil
	}
	if err != nil {
		return protocol.Errorf(protocol.CodeInternal, "Could not save the cluster secret")
	}
	return nil
}

func typeName(typ string) string {
	if typ == protocol.ClusterSecretRegistry {
		return "registry login"
	}
	return "generic secret"
}

// source is whether s is a version of a cluster secret: labels alone could be
// put on any Secret of the namespace, such as the agent's token.
func source(s *corev1.Secret) bool {
	name, version := s.Labels[clusterLabel], s.Labels[versionLabel]
	return clusterNameRE.MatchString(name) && versionRE.MatchString(version) &&
		s.Name == sourceName(name, version) && s.Type == corev1.SecretTypeOpaque &&
		(s.Labels[typeLabel] == protocol.ClusterSecretGeneric || s.Labels[typeLabel] == protocol.ClusterSecretRegistry)
}

// ListCluster lists the cluster secrets in the agent's namespace, by name,
// with their versions oldest first. It returns no value.
func ListCluster(ctx context.Context, k *kube.Clients, namespace string) (*protocol.ClusterSecretsList, error) {
	list, err := k.Kube.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{LabelSelector: clusterLabel})
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeInternal, "Could not read the cluster secrets")
	}
	byName := map[string]*protocol.ClusterSecret{}
	for i := range list.Items {
		s := &list.Items[i]
		if !source(s) {
			continue
		}
		name, typ := s.Labels[clusterLabel], s.Labels[typeLabel]
		cs := byName[name]
		if cs == nil {
			cs = &protocol.ClusterSecret{Name: name, Type: typ}
			byName[name] = cs
		}
		v := protocol.ClusterSecretVersion{Version: s.Labels[versionLabel], SetBy: s.Annotations[setByKey], SetAt: s.CreationTimestamp.UTC()}
		if at, err := time.Parse(time.RFC3339, s.Annotations[setAtKey]); err == nil {
			v.SetAt = at.UTC()
		}
		if typ == protocol.ClusterSecretRegistry {
			v.Server, v.Username = string(s.Data["server"]), string(s.Data["username"])
			v.Keys = []protocol.ClusterSecretKey{describe("password", s.Data["password"])}
		} else {
			for key, value := range s.Data {
				v.Keys = append(v.Keys, describe(key, value))
			}
			slices.SortFunc(v.Keys, func(a, b protocol.ClusterSecretKey) int { return strings.Compare(a.Key, b.Key) })
		}
		cs.Versions = append(cs.Versions, v)
	}
	out := &protocol.ClusterSecretsList{Secrets: []protocol.ClusterSecret{}}
	for _, cs := range byName {
		slices.SortFunc(cs.Versions, func(a, b protocol.ClusterSecretVersion) int {
			return cmp.Or(a.SetAt.Compare(b.SetAt), strings.Compare(a.Version, b.Version))
		})
		for i := range cs.Versions {
			cs.Versions[i].Number = i + 1
		}
		out.Secrets = append(out.Secrets, *cs)
	}
	slices.SortFunc(out.Secrets, func(a, b protocol.ClusterSecret) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// describe tells a value apart without it: its length and the first 12
// hexadecimal digits of its SHA-256, which a person can compare with
// `printf %s "$value" | sha256sum`.
func describe(key string, value []byte) protocol.ClusterSecretKey {
	sum := sha256.Sum256(value)
	return protocol.ClusterSecretKey{Key: key, Bytes: len(value), SHA256: hex.EncodeToString(sum[:])[:12]}
}

// DeleteCluster removes the values of every version of a cluster secret. The
// copies in apps' namespaces stay, like every version of an app's secrets.
// Without the right to delete Secrets the agent empties each version and
// relabels it ladder.dev/deleted-cluster-secret, which the list skips.
func DeleteCluster(ctx context.Context, k *kube.Clients, namespace string, req protocol.ClusterSecretDelete) error {
	if !clusterNameRE.MatchString(req.Name) {
		return protocol.Errorf(protocol.CodeBadRequest, "Invalid cluster secret name")
	}
	secrets := k.Kube.CoreV1().Secrets(namespace)
	list, err := secrets.List(ctx, metav1.ListOptions{LabelSelector: clusterLabel + "=" + req.Name})
	if err != nil {
		return protocol.Errorf(protocol.CodeInternal, "Could not read the cluster secrets")
	}
	for i := range list.Items {
		s := &list.Items[i]
		if !source(s) {
			continue
		}
		err := secrets.Delete(ctx, s.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &s.UID}})
		if err == nil || apierrors.IsNotFound(err) {
			continue
		}
		if !apierrors.IsForbidden(err) {
			return protocol.Errorf(protocol.CodeInternal, "Could not delete the cluster secret")
		}
		s.Data, s.StringData = nil, nil
		delete(s.Labels, clusterLabel)
		s.Labels[deletedLabel] = req.Name
		if _, err := secrets.Update(ctx, s, metav1.UpdateOptions{}); apierrors.IsConflict(err) {
			return protocol.Errorf(protocol.CodeConflict, "The cluster secret changed; try again")
		} else if err != nil && !apierrors.IsNotFound(err) {
			return protocol.Errorf(protocol.CodeInternal, "Could not delete the cluster secret")
		}
	}
	return nil
}

// UseCluster copies a version of a cluster secret into an app's namespace as
// an immutable Secret, which the app's references name: Opaque with the same
// keys, or the pull Secret of a registry login.
func UseCluster(ctx context.Context, k *kube.Clients, agentNamespace string, req protocol.ClusterSecretUse) (*protocol.ClusterSecretUsed, error) {
	if !clusterNameRE.MatchString(req.Name) || !versionRE.MatchString(req.Version) {
		return nil, protocol.Errorf(protocol.CodeBadRequest, "Invalid cluster secret version")
	}
	ns := req.Namespace
	if !nsRE.MatchString(ns) || ns == agentNamespace || ns == "ladder" || ns == "argocd" || strings.HasPrefix(ns, "kube-") {
		return nil, protocol.Errorf(protocol.CodeBadRequest, "Use an app namespace outside the platform namespaces")
	}
	src, err := k.Kube.CoreV1().Secrets(agentNamespace).Get(ctx, sourceName(req.Name, req.Version), metav1.GetOptions{})
	if apierrors.IsNotFound(err) || err == nil && (!source(src) || src.Labels[clusterLabel] != req.Name || src.Labels[versionLabel] != req.Version) {
		return nil, protocol.Errorf(protocol.CodeFailedPrecondition, "Cluster secret %s has no such version any more: reload the page", req.Name)
	}
	if err != nil {
		return nil, protocol.Errorf(protocol.CodeInternal, "Could not read the cluster secret")
	}
	typ := src.Labels[typeLabel]
	dst := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: copyName(typ, req.Name, req.Version), Namespace: ns,
		Labels: map[string]string{copyLabel: req.Name, versionLabel: req.Version},
	}, Type: corev1.SecretTypeOpaque, Data: src.Data}
	if typ == protocol.ClusterSecretRegistry {
		cfg, err := dockerConfig(string(src.Data["server"]), string(src.Data["username"]), string(src.Data["password"]))
		if err != nil {
			return nil, err
		}
		dst.Type, dst.Data = corev1.SecretTypeDockerConfigJson, map[string][]byte{corev1.DockerConfigJsonKey: cfg}
	}
	if err := create(ctx, k, dst); err != nil {
		return nil, err
	}
	return &protocol.ClusterSecretUsed{Secret: dst.Name}, nil
}
