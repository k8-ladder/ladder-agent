package appsecrets

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/k8-ladder/ladder-agent/internal/kube"
	"github.com/k8-ladder/ladder-agent/internal/platform"
	"github.com/k8-ladder/ladder-agent/protocol"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

const (
	v1 = "0123456789abcdef0123456789abcdef"
	v2 = "fedcba9876543210fedcba9876543210"
)

func fixedClock(t *testing.T) {
	t.Helper()
	at := time.Date(2026, 12, 20, 4, 30, 0, 0, time.UTC)
	now = func() time.Time { at = at.Add(time.Minute); return at }
	t.Cleanup(func() { now = time.Now })
}

func generic(version string, values map[string]string) protocol.ClusterSecretPut {
	return protocol.ClusterSecretPut{Name: "bot-tokens", Type: protocol.ClusterSecretGeneric, Version: version, SetBy: "ann@example.com", Values: values}
}

func registry(version string) protocol.ClusterSecretPut {
	return protocol.ClusterSecretPut{Name: "ghcr", Type: protocol.ClusterSecretRegistry, Version: version, Server: "ghcr.io", Username: "ann", Password: "sentinel-token"}
}

func TestPutAndList(t *testing.T) {
	fixedClock(t)
	kc := fake.NewClientset()
	k, ctx := &kube.Clients{Kube: kc}, context.Background()
	for _, req := range []protocol.ClusterSecretPut{
		generic(v1, map[string]string{"TELEGRAM_TOKEN": "sentinel-one", "API_KEY": "sentinel-two"}),
		generic(v2, map[string]string{"TELEGRAM_TOKEN": "sentinel-three"}),
		registry(v1),
	} {
		for range 2 { // again after a lost answer
			if err := PutCluster(ctx, k, "ladder", req); err != nil {
				t.Fatal(err)
			}
		}
	}
	s, err := kc.CoreV1().Secrets("ladder").Get(ctx, "ladder-cs-bot-tokens-"+v1, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Labels[clusterLabel] != "bot-tokens" || s.Labels[typeLabel] != "generic" || s.Labels[versionLabel] != v1 ||
		s.Annotations[setByKey] != "ann@example.com" || s.Type != corev1.SecretTypeOpaque || string(s.Data["API_KEY"]) != "sentinel-two" {
		t.Fatalf("source Secret: %+v", s)
	}

	list, err := ListCluster(ctx, k, "ladder")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(list)
	if strings.Contains(string(raw), "sentinel") {
		t.Fatalf("list returned a value: %s", raw)
	}
	if len(list.Secrets) != 2 || list.Secrets[0].Name != "bot-tokens" || list.Secrets[1].Name != "ghcr" {
		t.Fatalf("secrets: %s", raw)
	}
	bot := list.Secrets[0]
	if bot.Type != "generic" || len(bot.Versions) != 2 || bot.Versions[0].Version != v1 || bot.Versions[0].Number != 1 || bot.Versions[1].Number != 2 {
		t.Fatalf("bot-tokens versions: %s", raw)
	}
	keys := bot.Versions[0].Keys
	// printf %s sentinel-two | sha256sum
	if len(keys) != 2 || keys[0].Key != "API_KEY" || keys[0].Bytes != 12 || keys[0].SHA256 != "4e58e70a4401" || keys[1].Key != "TELEGRAM_TOKEN" {
		t.Fatalf("keys: %+v", keys)
	}
	if bot.Versions[0].SetBy != "ann@example.com" || !bot.Versions[0].SetAt.Before(bot.Versions[1].SetAt) {
		t.Fatalf("authors and times: %s", raw)
	}
	ghcr := list.Secrets[1].Versions[0]
	if list.Secrets[1].Type != "registry" || ghcr.Server != "ghcr.io" || ghcr.Username != "ann" || len(ghcr.Keys) != 1 || ghcr.Keys[0].Key != "password" {
		t.Fatalf("registry login: %s", raw)
	}
}

func TestPutConflicts(t *testing.T) {
	kc := fake.NewClientset()
	k, ctx := &kube.Clients{Kube: kc}, context.Background()
	if err := PutCluster(ctx, k, "ladder", generic(v1, map[string]string{"A": "sentinel-one"})); err != nil {
		t.Fatal(err)
	}
	err := PutCluster(ctx, k, "ladder", generic(v1, map[string]string{"A": "sentinel-other"}))
	if !isCode(err, protocol.CodeConflict) || strings.Contains(err.Error(), "sentinel") {
		t.Fatalf("same version, other value: %v", err)
	}
	reg := registry(v2)
	reg.Name = "bot-tokens"
	if err := PutCluster(ctx, k, "ladder", reg); !isCode(err, protocol.CodeConflict) || !strings.Contains(err.Error(), "generic secret") {
		t.Fatalf("other type under the same name: %v", err)
	}
}

func TestPutRejectsBeforeWriting(t *testing.T) {
	for _, req := range []protocol.ClusterSecretPut{
		func() protocol.ClusterSecretPut {
			r := generic(v1, map[string]string{"A": "x"})
			r.Name = "Bot"
			return r
		}(),
		func() protocol.ClusterSecretPut {
			r := generic(v1, map[string]string{"A": "x"})
			r.Name = strings.Repeat("a", 41)
			return r
		}(),
		func() protocol.ClusterSecretPut {
			r := generic(v1, map[string]string{"A": "x"})
			r.Version = "1"
			return r
		}(),
		func() protocol.ClusterSecretPut {
			r := generic(v1, map[string]string{"A": "x"})
			r.Type = "tls"
			return r
		}(),
		func() protocol.ClusterSecretPut {
			r := generic(v1, map[string]string{"A": "x"})
			r.SetBy = "a\nb"
			return r
		}(),
		func() protocol.ClusterSecretPut {
			r := generic(v1, map[string]string{"A": "x"})
			r.Password = "x"
			return r
		}(),
		generic(v1, nil),
		generic(v1, map[string]string{"bad/key": "x"}),
		func() protocol.ClusterSecretPut { r := registry(v1); r.Username = "a:b"; return r }(),
		func() protocol.ClusterSecretPut { r := registry(v1); r.Password = ""; return r }(),
		func() protocol.ClusterSecretPut { r := registry(v1); r.Values = map[string]string{"A": "x"}; return r }(),
	} {
		kc := fake.NewClientset()
		if err := PutCluster(context.Background(), &kube.Clients{Kube: kc}, "ladder", req); !isCode(err, protocol.CodeBadRequest) {
			t.Fatalf("%+v accepted: %v", req, err)
		}
		if len(kc.Actions()) != 0 {
			t.Fatal("invalid request touched the cluster")
		}
	}
}

func TestListSkipsOtherSecrets(t *testing.T) {
	// A label on the agent's own token does not make it a cluster secret.
	kc := fake.NewClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ladder-agent", Namespace: "ladder",
		Labels: map[string]string{clusterLabel: "agent", typeLabel: "generic", versionLabel: v1}}, Data: map[string][]byte{"token": []byte("sentinel")}})
	k, ctx := &kube.Clients{Kube: kc}, context.Background()
	list, err := ListCluster(ctx, k, "ladder")
	if err != nil || len(list.Secrets) != 0 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if _, err := UseCluster(ctx, k, "ladder", protocol.ClusterSecretUse{Name: "agent", Version: v1, Namespace: "shop"}); !isCode(err, protocol.CodeFailedPrecondition) {
		t.Fatalf("copied another Secret: %v", err)
	}
}

func TestUseCopiesIntoAppNamespace(t *testing.T) {
	kc := fake.NewClientset()
	k, ctx := &kube.Clients{Kube: kc}, context.Background()
	if err := PutCluster(ctx, k, "ladder", generic(v1, map[string]string{"A": "sentinel-one"})); err != nil {
		t.Fatal(err)
	}
	if err := PutCluster(ctx, k, "ladder", registry(v1)); err != nil {
		t.Fatal(err)
	}
	use := protocol.ClusterSecretUse{Name: "bot-tokens", Version: v1, Namespace: "zuzo"}
	for range 2 {
		used, err := UseCluster(ctx, k, "ladder", use)
		if err != nil || used.Secret != "ladder-cs-bot-tokens-"+v1 {
			t.Fatalf("use = %+v, %v", used, err)
		}
	}
	ns, err := kc.CoreV1().Namespaces().Get(ctx, "zuzo", metav1.GetOptions{})
	if err != nil || ns.Labels[platform.AppsLabel] != "true" {
		t.Fatalf("namespace %+v, %v", ns, err)
	}
	cp, err := kc.CoreV1().Secrets("zuzo").Get(ctx, "ladder-cs-bot-tokens-"+v1, metav1.GetOptions{})
	if err != nil || cp.Immutable == nil || !*cp.Immutable || string(cp.Data["A"]) != "sentinel-one" || cp.Labels[copyLabel] != "bot-tokens" || cp.Type != corev1.SecretTypeOpaque {
		t.Fatalf("copy %+v, %v", cp, err)
	}

	used, err := UseCluster(ctx, k, "ladder", protocol.ClusterSecretUse{Name: "ghcr", Version: v1, Namespace: "zuzo"})
	if err != nil || used.Secret != "ladder-cs-ghcr-registry-"+v1 {
		t.Fatalf("use registry = %+v, %v", used, err)
	}
	pull, _ := kc.CoreV1().Secrets("zuzo").Get(ctx, used.Secret, metav1.GetOptions{})
	var cfg struct {
		Auths map[string]map[string]string `json:"auths"`
	}
	if pull.Type != corev1.SecretTypeDockerConfigJson || json.Unmarshal(pull.Data[corev1.DockerConfigJsonKey], &cfg) != nil ||
		cfg.Auths["ghcr.io"]["password"] != "sentinel-token" || cfg.Auths["ghcr.io"]["username"] != "ann" {
		t.Fatalf("pull Secret %+v", pull)
	}
}

func TestUseRefusesPlatformNamespaces(t *testing.T) {
	for _, ns := range []string{"ladder-system", "ladder", "argocd", "kube-system", "Shop"} {
		kc := fake.NewClientset()
		_, err := UseCluster(context.Background(), &kube.Clients{Kube: kc}, "ladder-system", protocol.ClusterSecretUse{Name: "bot-tokens", Version: v1, Namespace: ns})
		if !isCode(err, protocol.CodeBadRequest) || len(kc.Actions()) != 0 {
			t.Fatalf("namespace %s: %v", ns, err)
		}
	}
	kc := fake.NewClientset()
	if _, err := UseCluster(context.Background(), &kube.Clients{Kube: kc}, "ladder", protocol.ClusterSecretUse{Name: "bot-tokens", Version: v1, Namespace: "shop"}); !isCode(err, protocol.CodeFailedPrecondition) {
		t.Fatalf("missing version: %v", err)
	}
}

func TestUseInForeignNamespace(t *testing.T) {
	kc := fake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	k, ctx := &kube.Clients{Kube: kc}, context.Background()
	if err := PutCluster(ctx, k, "ladder", generic(v1, map[string]string{"A": "x"})); err != nil {
		t.Fatal(err)
	}
	if _, err := UseCluster(ctx, k, "ladder", protocol.ClusterSecretUse{Name: "bot-tokens", Version: v1, Namespace: "default"}); !isCode(err, protocol.CodeFailedPrecondition) {
		t.Fatalf("copied into a namespace Ladder did not make: %v", err)
	}
}

func TestDelete(t *testing.T) {
	for _, forbidden := range []bool{false, true} {
		kc := fake.NewClientset()
		k, ctx := &kube.Clients{Kube: kc}, context.Background()
		for _, v := range []string{v1, v2} {
			if err := PutCluster(ctx, k, "ladder", generic(v, map[string]string{"A": "sentinel-" + v})); err != nil {
				t.Fatal(err)
			}
		}
		if err := PutCluster(ctx, k, "ladder", registry(v1)); err != nil {
			t.Fatal(err)
		}
		if forbidden {
			// The agent's Role in its namespace has no delete.
			kc.PrependReactor("delete", "secrets", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, "x", errors.New("no"))
			})
		}
		for range 2 {
			if err := DeleteCluster(ctx, k, "ladder", protocol.ClusterSecretDelete{Name: "bot-tokens"}); err != nil {
				t.Fatal(err)
			}
		}
		list, err := ListCluster(ctx, k, "ladder")
		if err != nil || len(list.Secrets) != 1 || list.Secrets[0].Name != "ghcr" {
			t.Fatalf("forbidden=%v: list %+v, %v", forbidden, list, err)
		}
		s, err := kc.CoreV1().Secrets("ladder").Get(ctx, "ladder-cs-bot-tokens-"+v1, metav1.GetOptions{})
		switch {
		case !forbidden && !apierrors.IsNotFound(err):
			t.Fatalf("not deleted: %v", err)
		case forbidden && (err != nil || len(s.Data) != 0 || s.Labels[deletedLabel] != "bot-tokens" || s.Labels[clusterLabel] != ""):
			t.Fatalf("not emptied: %+v, %v", s, err)
		}
	}
}

func TestClusterErrorsDoNotLeakValues(t *testing.T) {
	kc := fake.NewClientset()
	kc.PrependReactor("create", "secrets", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("admission error: sentinel-one")
	})
	err := PutCluster(context.Background(), &kube.Clients{Kube: kc}, "ladder", generic(v1, map[string]string{"A": "sentinel-one"}))
	if err == nil || strings.Contains(err.Error(), "sentinel") {
		t.Fatalf("unsafe error: %v", err)
	}
}

func isCode(err error, code string) bool {
	var pe *protocol.Error
	return errors.As(err, &pe) && pe.Code == code
}
