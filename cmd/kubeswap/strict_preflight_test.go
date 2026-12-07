package main

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	k8stesting "k8s.io/client-go/testing"
)

func TestKubeswap_StrictReplacementPreflight(t *testing.T) {
	for _, tt := range []struct {
		name        string
		serverErr   error
		wantErr     bool
		invalidUser bool
	}{
		{name: "name already exists", serverErr: apierrors.NewAlreadyExists(schema.GroupResource{Group: "apps", Resource: "deployments"}, "backend")},
		{name: "dry run succeeds"},
		{name: "invalid security context", serverErr: apierrors.NewInvalid(schema.GroupKind{Group: "apps", Kind: "Deployment"}, "backend", field.ErrorList{
			field.Invalid(field.NewPath("spec", "template", "spec", "securityContext", "runAsUser"), -1, "must be non-negative"),
		}), wantErr: true, invalidUser: true},
		{name: "admission denied", serverErr: apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "backend", errors.New("denied by admission policy")), wantErr: true},
		{name: "unauthorized", serverErr: apierrors.NewUnauthorized("credentials rejected"), wantErr: true},
		{name: "API unavailable", serverErr: apierrors.NewServiceUnavailable("API unavailable"), wantErr: true},
		{name: "network error", serverErr: errors.New("connection reset"), wantErr: true},
		{name: "deadline", serverErr: context.DeadlineExceeded, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Volumes = nil
			original, err := cfg.renderDeployment()
			if err != nil {
				t.Fatal(err)
			}
			original.UID = "original"
			original.ResourceVersion = "7"
			client := newFakeClient()
			if err := client.Tracker().Add(original); err != nil {
				t.Fatal(err)
			}
			if err := client.Tracker().Add(cfg.renderService()); err != nil {
				t.Fatal(err)
			}
			cfg.Strict = true
			cfg.Image = "backend:updated"
			if tt.invalidUser {
				uid := int64(-1)
				cfg.PodSecurityContext = &corev1.PodSecurityContext{RunAsUser: &uid}
			}
			want, err := cfg.renderDeployment()
			if err != nil {
				t.Fatal(err)
			}
			preflights := 0
			client.PrependReactor("create", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
				create := action.(k8stesting.CreateActionImpl)
				opts := create.GetCreateOptions()
				if len(opts.DryRun) == 0 {
					return false, nil, nil
				}
				preflights++
				if !reflect.DeepEqual(opts.DryRun, []string{metav1.DryRunAll}) {
					t.Errorf("dry run options: %v", opts.DryRun)
				}
				candidate := create.GetObject().(*appsv1.Deployment)
				if create.GetNamespace() != cfg.Namespace || !reflect.DeepEqual(candidate, want) {
					t.Error("preflight must create the desired Deployment with its exact identity and spec")
				}
				if candidate.GenerateName != "" || candidate.UID != "" || candidate.ResourceVersion != "" {
					t.Error("preflight must use create metadata, without a generated name or live-object identity")
				}
				return true, candidate.DeepCopy(), tt.serverErr
			})
			res, err := ensureResources(client, cfg)
			if preflights != 1 {
				t.Fatalf("got %d preflights, want one", preflights)
			}
			if tt.wantErr {
				if !errors.Is(err, tt.serverErr) || !strings.Contains(err.Error(), "validating replacement deployment") {
					t.Fatalf("expected contextual preflight error, got %v", err)
				}
				for _, action := range client.Actions() {
					if create, ok := action.(k8stesting.CreateActionImpl); ok && len(create.GetCreateOptions().DryRun) != 0 {
						continue
					}
					if action.GetVerb() != "get" {
						t.Errorf("rejected preflight performed %s %s", action.GetVerb(), action.GetResource().Resource)
					}
				}
				got, getErr := client.AppsV1().Deployments(cfg.Namespace).Get(context.Background(), cfg.DepName, metav1.GetOptions{})
				if getErr != nil || !reflect.DeepEqual(got, original) {
					t.Fatalf("rejected preflight changed the original: %+v, %v", got, getErr)
				}
				return
			}
			if err != nil || res.Adopted {
				t.Fatalf("valid drift was not replaced: %+v, %v", res, err)
			}
			got, err := client.AppsV1().Deployments(cfg.Namespace).Get(context.Background(), cfg.DepName, metav1.GetOptions{})
			if err != nil || !deploymentSpecMatches(got, want) {
				t.Fatalf("replacement does not match desired Deployment: %+v, %v", got, err)
			}
			res, err = ensureResources(client, cfg)
			if err != nil || !res.Adopted || preflights != 1 {
				t.Fatalf("unchanged replacement should adopt without another preflight: %+v, %v", res, err)
			}
		})
	}
}

func TestKubeswap_StrictReplacementPreflightOnlyOnDrift(t *testing.T) {
	for _, tt := range []struct {
		name   string
		strict bool
	}{
		{name: "adopt as-is"},
		{name: "unchanged strict", strict: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.Strict = tt.strict
			dep, err := cfg.renderDeployment()
			if err != nil {
				t.Fatal(err)
			}
			uid := int64(1000)
			dep.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: &uid}
			client := newFakeClient()
			if err := client.Tracker().Add(dep); err != nil {
				t.Fatal(err)
			}
			if err := client.Tracker().Add(cfg.renderService()); err != nil {
				t.Fatal(err)
			}
			client.PrependReactor("create", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
				t.Error("adoption must not preflight")
				return true, nil, errors.New("unexpected create")
			})
			res, err := ensureResources(client, cfg)
			if err != nil || !res.Adopted {
				t.Fatalf("omitted context should adopt without preflight: %+v, %v", res, err)
			}
		})
	}
}
