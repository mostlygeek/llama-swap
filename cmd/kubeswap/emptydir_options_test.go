package main

import (
	"context"
	"flag"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func emptyDirConfig(t *testing.T, volume string) *serveConfig {
	t.Helper()
	var flags serveFlags
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	addServeFlags(fs, &flags)
	err := fs.Parse([]string{"--model", "example", "--image", "example.com/server:v1", "--strict", "--volume", volume})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := flags.toConfig()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestKubeswap_EmptyDirOptions(t *testing.T) {
	for _, tt := range []struct {
		name, volume, limit string
		medium              corev1.StorageMedium
		readOnly            bool
	}{
		{name: "default", volume: "emptydir:tmp:/tmp"},
		{name: "disk limit", volume: "emptydir:tmp:/tmp:size=128Mi", limit: "128Mi"},
		{name: "memory", volume: "emptydir:shm:/dev/shm:medium=Memory:size=8Gi", medium: corev1.StorageMediumMemory, limit: "8Gi"},
		{name: "memory without limit", volume: "emptydir:shm:/dev/shm:medium=Memory", medium: corev1.StorageMediumMemory},
		{name: "read only", volume: "emptydir:tmp:/tmp:ro:size=1G:medium=Memory", medium: corev1.StorageMediumMemory, limit: "1G", readOnly: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := emptyDirConfig(t, tt.volume)
			client := newFakeClient()
			_, err := ensureResources(client, cfg)
			if err != nil {
				t.Fatal(err)
			}
			dep, err := client.AppsV1().Deployments(cfg.Namespace).Get(context.Background(), cfg.DepName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			volume := dep.Spec.Template.Spec.Volumes[0].EmptyDir
			if volume == nil || volume.Medium != tt.medium {
				t.Fatalf("emptyDir: %#v", volume)
			}
			if tt.limit == "" {
				if volume.SizeLimit != nil {
					t.Fatalf("unexpected size limit: %s", volume.SizeLimit)
				}
			} else {
				want := resource.MustParse(tt.limit)
				if volume.SizeLimit == nil || !volume.SizeLimit.Equal(want) {
					t.Fatalf("size limit: %v, want %s", volume.SizeLimit, tt.limit)
				}
			}
			if dep.Spec.Template.Spec.Containers[0].VolumeMounts[0].ReadOnly != tt.readOnly {
				t.Fatal("mount access mode changed")
			}
			first, err := cfg.renderDeployment()
			if err != nil {
				t.Fatal(err)
			}
			if tt.limit != "" {
				first.Spec.Template.Spec.Volumes[0].EmptyDir.SizeLimit.Set(1)
			}
			again, err := cfg.renderDeployment()
			if err != nil {
				t.Fatal(err)
			}
			if tt.limit != "" {
				want := resource.MustParse(tt.limit)
				if !again.Spec.Template.Spec.Volumes[0].EmptyDir.SizeLimit.Equal(want) {
					t.Fatal("rendered quantity aliases an earlier result")
				}
			}
			res, err := ensureResources(client, cfg)
			if err != nil || !res.Adopted {
				t.Fatalf("unchanged backend was not adopted: %#v, %v", res, err)
			}
		})
	}
}

func TestKubeswap_EmptyDirStrictReplacement(t *testing.T) {
	client := newFakeClient()
	original := emptyDirConfig(t, "emptydir:tmp:/tmp:size=128Mi")
	_, err := ensureResources(client, original)
	if err != nil {
		t.Fatal(err)
	}
	want := emptyDirConfig(t, "emptydir:tmp:/tmp:medium=Memory:size=256Mi")
	result, err := ensureResources(client, want)
	if err != nil {
		t.Fatal(err)
	}
	if result.Adopted {
		t.Fatal("changed emptyDir settings were adopted instead of replaced")
	}
	got, err := client.AppsV1().Deployments(want.Namespace).Get(context.Background(), want.DepName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	volume := got.Spec.Template.Spec.Volumes[0].EmptyDir
	limit := resource.MustParse("256Mi")
	if volume.Medium != corev1.StorageMediumMemory || volume.SizeLimit == nil || !volume.SizeLimit.Equal(limit) {
		t.Fatalf("replacement emptyDir: %#v", volume)
	}
	result, err = ensureResources(client, want)
	if err != nil || !result.Adopted {
		t.Fatalf("unchanged replacement was not adopted: %#v, %v", result, err)
	}
}

func TestKubeswap_EmptyDirEquivalentQuantities(t *testing.T) {
	want, err := emptyDirConfig(t, "emptydir:shm:/dev/shm:size=1Gi").renderDeployment()
	if err != nil {
		t.Fatal(err)
	}
	for _, equivalent := range []string{"1024Mi", "1073741824", "1.073741824G"} {
		t.Run(equivalent, func(t *testing.T) {
			have := want.DeepCopy()
			limit := resource.MustParse(equivalent)
			have.Spec.Template.Spec.Volumes[0].EmptyDir.SizeLimit = &limit
			if !deploymentSpecMatches(have, want) {
				t.Fatal("equivalent size limits were treated as drift")
			}
		})
	}
}

func TestKubeswap_EmptyDirOptionsRefuseInvalid(t *testing.T) {
	for _, entry := range []string{
		"emptydir:tmp:/tmp:size=0", "emptydir:tmp:/tmp:size=-1Mi",
		"emptydir:tmp:/tmp:size=oops", "emptydir:tmp:/tmp:size=",
		"emptydir:tmp:/tmp:medium=Disk", "emptydir:tmp:/tmp:medium=",
		"emptydir:tmp:/tmp:medium=Memory:medium=Memory",
		"emptydir:tmp:/tmp:size=1Mi:size=2Mi", "emptydir:tmp:/tmp:ro:ro",
		"emptydir:tmp:/tmp:limit=1Mi", "emptydir:tmp:/tmp:",
		"pvc:claim:/data:size=1Gi", "hostpath:/data:/data:medium=Memory",
		"nfs:example.com/export:/data:size=1Gi",
	} {
		t.Run(entry, func(t *testing.T) {
			_, err := parseVolumes([]string{entry})
			if err == nil {
				t.Fatal("invalid volume was accepted")
			}
		})
	}
}

func TestKubeswap_EmptyDirStrictDrift(t *testing.T) {
	cfg := emptyDirConfig(t, "emptydir:tmp:/tmp")
	want, err := cfg.renderDeployment()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name   string
		change func(*corev1.EmptyDirVolumeSource)
	}{
		{name: "medium", change: func(v *corev1.EmptyDirVolumeSource) { v.Medium = corev1.StorageMediumMemory }},
		{name: "limit", change: func(v *corev1.EmptyDirVolumeSource) { q := resource.MustParse("128Mi"); v.SizeLimit = &q }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			have := want.DeepCopy()
			tt.change(have.Spec.Template.Spec.Volumes[0].EmptyDir)
			if deploymentSpecMatches(have, want) {
				t.Fatal("strict adoption ignored emptyDir drift")
			}
		})
	}
}
