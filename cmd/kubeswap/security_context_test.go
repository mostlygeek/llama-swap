package main

import (
	"context"
	"flag"
	"io"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func securityContextFlags(t *testing.T, args ...string) (*serveFlags, *flag.FlagSet) {
	t.Helper()
	f := &serveFlags{}
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	addServeFlags(fs, f)
	args = append([]string{"--model", "m", "--image", "backend:v1"}, args...)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return f, fs
}

func TestKubeswap_SecurityContextFlags(t *testing.T) {
	for _, name := range []string{"pod-security-context", "container-security-context"} {
		t.Run(name, func(t *testing.T) {
			for _, tt := range []struct {
				name  string
				value string
				valid bool
			}{
				{"empty object", "{}", true},
				{"typed values", `{"runAsUser":1000,"runAsNonRoot":true,"seccompProfile":{"type":"RuntimeDefault"}}`, true},
				{"explicit false and zero", `{"runAsUser":0,"runAsNonRoot":false}`, true},
				{"empty input", "", false},
				{"null", "null", false},
				{"array", "[]", false},
				{"string", `"context"`, false},
				{"unknown field", `{"runAsUsr":1000}`, false},
				{"unknown nested field", `{"seccompProfile":{"type":"RuntimeDefault","unexpected":true}}`, false},
				{"wrong integer type", `{"runAsUser":"1000"}`, false},
				{"fractional integer", `{"runAsUser":1.5}`, false},
				{"integer overflow", `{"runAsUser":9223372036854775808}`, false},
				{"wrong boolean type", `{"runAsNonRoot":1}`, false},
				{"wrong nested shape", `{"seccompProfile":[]}`, false},
				{"trailing object", `{} {}`, false},
				{"trailing null", `{} null`, false},
				{"trailing garbage", `{} trailing`, false},
			} {
				t.Run(tt.name, func(t *testing.T) {
					var f serveFlags
					fs := flag.NewFlagSet("start", flag.ContinueOnError)
					fs.SetOutput(io.Discard)
					addServeFlags(fs, &f)
					err := fs.Parse([]string{"--" + name, tt.value})
					if (err == nil) != tt.valid {
						t.Fatalf("parse %q: got %v, valid=%v", tt.value, err, tt.valid)
					}
					if err != nil && !strings.Contains(err.Error(), name) {
						t.Errorf("error does not identify flag: %v", err)
					}
				})
			}
		})
	}
}

func TestKubeswap_RenderSecurityContexts(t *testing.T) {
	f, _ := securityContextFlags(t,
		"--pod-security-context", `{"runAsUser":1000,"runAsGroup":1000,"fsGroup":1000,"supplementalGroups":[44,109],"seccompProfile":{"type":"RuntimeDefault"}}`,
		"--container-security-context", `{"runAsNonRoot":true,"readOnlyRootFilesystem":true,"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}}`)
	cfg, err := f.toConfig()
	if err != nil {
		t.Fatal(err)
	}
	dep, err := cfg.renderDeployment()
	if err != nil {
		t.Fatal(err)
	}
	pod := dep.Spec.Template.Spec.SecurityContext
	container := dep.Spec.Template.Spec.Containers[0].SecurityContext
	if pod == nil || pod.RunAsUser == nil || *pod.RunAsUser != 1000 || pod.RunAsGroup == nil || *pod.RunAsGroup != 1000 ||
		pod.FSGroup == nil || *pod.FSGroup != 1000 || !reflect.DeepEqual(pod.SupplementalGroups, []int64{44, 109}) ||
		pod.SeccompProfile == nil || pod.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("pod security context: %+v", pod)
	}
	if container == nil || container.RunAsNonRoot == nil || !*container.RunAsNonRoot ||
		container.ReadOnlyRootFilesystem == nil || !*container.ReadOnlyRootFilesystem ||
		container.AllowPrivilegeEscalation == nil || *container.AllowPrivilegeEscalation ||
		container.Capabilities == nil || !reflect.DeepEqual(container.Capabilities.Drop, []corev1.Capability{"ALL"}) {
		t.Fatalf("container security context: %+v", container)
	}

	*pod.RunAsUser = 2000
	pod.SupplementalGroups[0] = 999
	pod.SeccompProfile.Type = corev1.SeccompProfileTypeUnconfined
	*container.AllowPrivilegeEscalation = true
	container.Capabilities.Drop[0] = "NET_ADMIN"
	again, err := cfg.renderDeployment()
	if err != nil {
		t.Fatal(err)
	}
	if *again.Spec.Template.Spec.SecurityContext.RunAsUser != 1000 ||
		again.Spec.Template.Spec.SecurityContext.SupplementalGroups[0] != 44 ||
		again.Spec.Template.Spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault ||
		*again.Spec.Template.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation ||
		again.Spec.Template.Spec.Containers[0].SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Fatal("rendered security contexts alias the config")
	}
	*f.podSecurityContext.RunAsUser = 3000
	f.containerSecurityContext.Capabilities.Drop[0] = "SYS_ADMIN"
	if *cfg.PodSecurityContext.RunAsUser != 1000 || cfg.ContainerSecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Fatal("config security contexts alias the flags")
	}
	*cfg.PodSecurityContext.RunAsUser = 4000
	cfg.ContainerSecurityContext.Capabilities.Drop[0] = "NET_RAW"
	if *again.Spec.Template.Spec.SecurityContext.RunAsUser != 1000 ||
		again.Spec.Template.Spec.Containers[0].SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Fatal("config security contexts alias a previous render")
	}

	plain, _ := securityContextFlags(t)
	plainCfg, err := plain.toConfig()
	if err != nil {
		t.Fatal(err)
	}
	plainDep, err := plainCfg.renderDeployment()
	if err != nil {
		t.Fatal(err)
	}
	if plainDep.Spec.Template.Spec.SecurityContext != nil || plainDep.Spec.Template.Spec.Containers[0].SecurityContext != nil {
		t.Fatal("omitted security contexts must remain nil")
	}
}

func TestKubeswap_StartSecurityContexts(t *testing.T) {
	f, fs := securityContextFlags(t, "--strict",
		"--pod-security-context", `{"runAsNonRoot":true,"supplementalGroups":[]}`,
		"--container-security-context", `{"allowPrivilegeEscalation":false,"capabilities":{"drop":["ALL"]}}`)
	client := newFakeClient()
	if err := startModel(client, f, fs); err != nil {
		t.Fatal(err)
	}
	cfg, err := f.toConfig()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	dep, err := client.AppsV1().Deployments(cfg.Namespace).Get(ctx, cfg.DepName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if dep.Spec.Template.Spec.SecurityContext == nil || dep.Spec.Template.Spec.Containers[0].SecurityContext == nil {
		t.Fatal("start did not create security contexts")
	}
	// Empty slices disappear during the API JSON round trip.
	dep.Spec.Template.Spec.SecurityContext.SupplementalGroups = nil
	if _, err := client.AppsV1().Deployments(cfg.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	res, err := ensureResources(client, cfg)
	if err != nil || !res.Adopted {
		t.Fatalf("unchanged context should adopt after API serialization: %+v, %v", res, err)
	}
	*dep.Spec.Template.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation = true
	if _, err := client.AppsV1().Deployments(cfg.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	res, err = ensureResources(client, cfg)
	if err != nil || res.Adopted {
		t.Fatalf("container security drift should replace: %+v, %v", res, err)
	}
	res, err = ensureResources(client, cfg)
	if err != nil || !res.Adopted {
		t.Fatalf("replacement should adopt next time: %+v, %v", res, err)
	}
	dep, err = client.AppsV1().Deployments(cfg.Namespace).Get(ctx, cfg.DepName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	*dep.Spec.Template.Spec.SecurityContext.RunAsNonRoot = false
	if _, err := client.AppsV1().Deployments(cfg.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	cfg.Strict = false
	res, err = ensureResources(client, cfg)
	if err != nil || !res.Adopted {
		t.Fatalf("non-strict mode should adopt security drift: %+v, %v", res, err)
	}
	cfg.Strict = true
	res, err = ensureResources(client, cfg)
	if err != nil || res.Adopted {
		t.Fatalf("pod security drift should replace: %+v, %v", res, err)
	}

	plain, _ := securityContextFlags(t, "--strict")
	plainCfg, err := plain.toConfig()
	if err != nil {
		t.Fatal(err)
	}
	res, err = ensureResources(client, plainCfg)
	if err != nil || !res.Adopted {
		t.Fatalf("omitted contexts must allow cluster-injected values: %+v, %v", res, err)
	}
}

func TestKubeswap_SecurityContextEmptyObjects(t *testing.T) {
	f, _ := securityContextFlags(t, "--pod-security-context", "{}", "--container-security-context", "{}")
	cfg, err := f.toConfig()
	if err != nil {
		t.Fatal(err)
	}
	want, err := cfg.renderDeployment()
	if err != nil {
		t.Fatal(err)
	}
	if want.Spec.Template.Spec.SecurityContext == nil || want.Spec.Template.Spec.Containers[0].SecurityContext == nil {
		t.Fatal("explicit empty objects must remain distinct from omitted flags")
	}
	have := want.DeepCopy()
	have.Spec.Template.Spec.SecurityContext = nil
	have.Spec.Template.Spec.Containers[0].SecurityContext = nil
	if !deploymentSpecMatches(have, want) {
		t.Fatal("empty objects should match absent API contexts")
	}
	nonRoot := true
	have.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: &nonRoot}
	if deploymentSpecMatches(have, want) {
		t.Fatal("an explicitly empty context should detect additional fields")
	}
}
