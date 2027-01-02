package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// newFakeClient Returns a fresh fake client-go clientset.
func newFakeClient() *fake.Clientset { return fake.NewClientset() }

// makeDep Creates the config's backend resources against the fake client via ensureResources.
func makeDep(cfg *serveConfig, client *fake.Clientset) (*serveConfig, error) {
	_, err := ensureResources(client, cfg)
	return cfg, err
}

// TestKubeswap_EnsureResourcesCreates Verifies a missing backend gets its Deployment and Service created.
func TestKubeswap_EnsureResourcesCreates(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	res, err := ensureResources(client, cfg)
	if err != nil {
		t.Fatalf("ensureResources: %v", err)
	}
	if res.Adopted {
		t.Error("fresh namespace should not be adopted")
	}
	created := map[string]bool{}
	for _, c := range res.Created {
		created[c] = true
	}
	for _, want := range []string{"pvc/llama-swap-models", "deployment/" + cfg.DepName, "service/" + cfg.SvcName} {
		if !created[want] {
			t.Errorf("expected %q to be created, got %v", want, res.Created)
		}
	}

	// Objects exist with the right labels.
	dep, err := client.AppsV1().Deployments("llama-swap").Get(context.Background(), cfg.DepName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("deployment: %v", err)
	}
	if dep.Labels[labelModel] != "author-model-tag" {
		t.Errorf("labels: %v", dep.Labels)
	}
	if _, err := client.CoreV1().Services("llama-swap").Get(context.Background(), cfg.SvcName, metav1.GetOptions{}); err != nil {
		t.Errorf("service: %v", err)
	}
	if _, err := client.CoreV1().PersistentVolumeClaims("llama-swap").Get(context.Background(), "llama-swap-models", metav1.GetOptions{}); err != nil {
		t.Errorf("pvc: %v", err)
	}
}

// TestKubeswap_EnsureResourcesAdopts Verifies an existing Deployment is adopted, not replaced.
func TestKubeswap_EnsureResourcesAdopts(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}
	// Second invocation adopts instead of failing on AlreadyExists.
	res, err := ensureResources(client, cfg)
	if err != nil {
		t.Fatalf("second ensureResources: %v", err)
	}
	if !res.Adopted {
		t.Error("second invocation should adopt")
	}
	if len(res.Created) != 0 {
		t.Errorf("second invocation should create nothing, got %v", res.Created)
	}
}

// TestKubeswap_EnsureResourcesStrictReplace Verifies --strict deletes and recreates a drifted Deployment.
func TestKubeswap_EnsureResourcesStrictReplace(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}

	// Simulate drift: someone changed the image.
	ctx := context.Background()
	dep, _ := client.AppsV1().Deployments("llama-swap").Get(ctx, cfg.DepName, metav1.GetOptions{})
	dep.Spec.Template.Spec.Containers[0].Image = "someone-else:latest"
	if _, err := client.AppsV1().Deployments("llama-swap").Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Non-strict: adopt as-is.
	res, err := ensureResources(client, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Adopted {
		t.Error("non-strict should adopt drifted deployment")
	}

	// Strict: replace.
	cfg.Strict = true
	res, err = ensureResources(client, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.Adopted {
		t.Error("strict should replace drifted deployment")
	}
	got, err := client.AppsV1().Deployments("llama-swap").Get(ctx, cfg.DepName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Template.Spec.Containers[0].Image != cfg.Image {
		t.Errorf("image after replace: %s", got.Spec.Template.Spec.Containers[0].Image)
	}
}

// TestKubeswap_EnsureResourcesUpdatesDriftedService Verifies a Service whose
// selector or ports drifted (a changed --port or --service-port) is updated
// in place, keeping its identity, while an unchanged Service is left alone.
func TestKubeswap_EnsureResourcesUpdatesDriftedService(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	svc, err := client.CoreV1().Services(cfg.Namespace).Get(ctx, cfg.SvcName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	uid := svc.UID
	sameVersion := svc.ResourceVersion

	// Unchanged Service: no update (resourceVersion stays).
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}
	svc, _ = client.CoreV1().Services(cfg.Namespace).Get(ctx, cfg.SvcName, metav1.GetOptions{})
	if svc.ResourceVersion != sameVersion {
		t.Error("unchanged service should not be updated")
	}

	// Simulate a changed --port: the old Service still points at the old
	// port/selector. ensureResources must adopt the desired spec.
	cfg.Port = 9090
	svc.Spec.Ports = []corev1.ServicePort{{Name: "http", Port: 8080, TargetPort: intstr.FromInt32(8080)}}
	if _, err := client.CoreV1().Services(cfg.Namespace).Update(ctx, svc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}

	res, err := ensureResources(client, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Adopted || len(res.Created) != 0 {
		t.Errorf("drifted service should be updated in place, not recreated: %+v", res)
	}

	svc, _ = client.CoreV1().Services(cfg.Namespace).Get(ctx, cfg.SvcName, metav1.GetOptions{})
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 9090 || svc.Spec.Ports[0].TargetPort.IntValue() != 9090 {
		t.Errorf("ports after update: %v", svc.Spec.Ports)
	}
	if svc.UID != uid {
		t.Error("update must keep the Service UID")
	}
	if svc.Annotations[annotationModelID] != cfg.Model {
		t.Errorf("annotations after update: %v", svc.Annotations)
	}
}

// TestKubeswap_EnsureResourcesAdoptsExistingPVC Verifies an existing PVC is adopted rather than recreated.
func TestKubeswap_EnsureResourcesAdoptsExistingPVC(t *testing.T) {
	client := newFakeClient()
	// Pre-create the PVC without kubeswap labels (user-managed shared cache).
	userPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "llama-swap-models", Namespace: "llama-swap"},
	}
	if _, err := client.CoreV1().PersistentVolumeClaims("llama-swap").Create(context.Background(), userPVC, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatalf("ensureResources: %v", err)
	}
	// The user's PVC must not be relabeled or replaced.
	pvc, err := client.CoreV1().PersistentVolumeClaims("llama-swap").Get(context.Background(), "llama-swap-models", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pvc.Labels[labelModel]; ok {
		t.Errorf("user PVC must not be relabeled: %v", pvc.Labels)
	}
}

// TestKubeswap_EnsureResourcesRejectsReadOnlyPVCForWritableMount verifies
// that adoption checks the PVC access modes against the mount.
func TestKubeswap_EnsureResourcesRejectsReadOnlyPVCForWritableMount(t *testing.T) {
	client := newFakeClient()
	roPVC := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "llama-swap"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany},
		},
	}
	if _, err := client.CoreV1().PersistentVolumeClaims("llama-swap").Create(context.Background(), roPVC, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Read-write mount on a read-only PVC: must fail with a clear error.
	cfg := testConfig()
	cfg.Volumes = []volumeSpec{{Kind: volPVC, Name: "cache", Path: "/models"}}
	if _, err := ensureResources(client, cfg); err == nil {
		t.Fatal("expected error for a read-write mount on a read-only PVC")
	} else if !strings.Contains(err.Error(), "read-only") {
		t.Errorf("error should explain the access mode mismatch: %v", err)
	}

	// The same PVC is fine with a :ro mount.
	cfg.Volumes = []volumeSpec{{Kind: volPVC, Name: "cache", Path: "/models", ReadOnly: true}}
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatalf("read-only mount on a read-only PVC should be fine: %v", err)
	}

	// A read-write PVC serves a read-write mount.
	for _, mode := range []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce, corev1.ReadWriteOncePod, corev1.ReadWriteMany} {
		client2 := newFakeClient()
		rwPVC := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "llama-swap"},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{mode},
			},
		}
		if _, err := client2.CoreV1().PersistentVolumeClaims("llama-swap").Create(context.Background(), rwPVC, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		cfg2 := testConfig()
		cfg2.Volumes = []volumeSpec{{Kind: volPVC, Name: "cache", Path: "/models"}}
		if _, err := ensureResources(client2, cfg2); err != nil {
			t.Fatalf("read-write mount on a %v PVC should be fine: %v", mode, err)
		}
	}
}

// TestKubeswap_DeleteModel Verifies delete tears down the model's Deployment and Service.
func TestKubeswap_DeleteModel(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}

	if err := deleteModel(context.Background(), client, "llama-swap", "author/model:tag", true, 0); err != nil {
		t.Fatalf("deleteModel: %v", err)
	}
	ctx := context.Background()
	if _, err := client.AppsV1().Deployments("llama-swap").Get(ctx, cfg.DepName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("deployment should be gone, err=%v", err)
	}
	if _, err := client.CoreV1().Services("llama-swap").Get(ctx, cfg.SvcName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("service should be gone, err=%v", err)
	}
	if _, err := client.CoreV1().PersistentVolumeClaims("llama-swap").Get(ctx, "llama-swap-models", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("kubeswap-created PVC should be gone, err=%v", err)
	}

	// Idempotent: deleting again is not an error.
	if err := deleteModel(context.Background(), client, "llama-swap", "author/model:tag", true, 0); err != nil {
		t.Errorf("second deleteModel: %v", err)
	}
}

// TestKubeswap_DeleteModelKeepsUserPVC Verifies delete leaves unowned PVCs alone.
func TestKubeswap_DeleteModelKeepsUserPVC(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	// A user-managed PVC with a name NOT referenced by the config survives;
	// also one referenced but pre-existing (unlabeled) must survive.
	preExisting := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "llama-swap-models", Namespace: "llama-swap"},
	}
	if _, err := client.CoreV1().PersistentVolumeClaims("llama-swap").Create(context.Background(), preExisting, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}
	if err := deleteModel(context.Background(), client, "llama-swap", "author/model:tag", true, 0); err != nil {
		t.Fatalf("deleteModel: %v", err)
	}
	if _, err := client.CoreV1().PersistentVolumeClaims("llama-swap").Get(context.Background(), "llama-swap-models", metav1.GetOptions{}); err != nil {
		t.Errorf("pre-existing PVC must survive deletion: %v", err)
	}
}

// TestKubeswap_EnsureResourcesRejectsForeignModel Verifies a Deployment owned by another model is refused, not adopted.
func TestKubeswap_EnsureResourcesRejectsForeignModel(t *testing.T) {
	client := newFakeClient()
	ctx := context.Background()
	cfg := testConfig()

	// A deployment exists under this model's name but belongs to a
	// different model (a name collision).
	foreign := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cfg.DepName,
			Namespace:   cfg.Namespace,
			Labels:      managedLabels(cfg.Sanitized),
			Annotations: map[string]string{annotationModelID: "other-model"},
		},
	}
	if _, err := client.AppsV1().Deployments(cfg.Namespace).Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if _, err := ensureResources(client, cfg); err == nil {
		t.Fatal("expected adoption to be refused for a foreign model")
	} else if !strings.Contains(err.Error(), "belongs to model \"other-model\"") {
		t.Errorf("unexpected error: %v", err)
	}

	// The foreign deployment is untouched.
	dep, err := client.AppsV1().Deployments(cfg.Namespace).Get(ctx, cfg.DepName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("foreign deployment should still exist: %v", err)
	}
	if dep.Annotations[annotationModelID] != "other-model" {
		t.Errorf("foreign deployment was modified: %v", dep.Annotations)
	}
}

// TestKubeswap_DeleteModelRefusesForeignModel Verifies delete refuses to tear down another model's Deployment.
func TestKubeswap_DeleteModelRefusesForeignModel(t *testing.T) {
	client := newFakeClient()
	ctx := context.Background()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}

	// A differently-cased ID sanitizes to the same model label; deleting
	// it must not touch this model's backend.
	if err := deleteModel(context.Background(), client, cfg.Namespace, "AUTHOR/MODEL:TAG", true, 0); err == nil {
		t.Fatal("expected deletion to be refused for a different model ID")
	} else if !strings.Contains(err.Error(), "belongs to model") {
		t.Errorf("unexpected error: %v", err)
	}
	if _, err := client.AppsV1().Deployments(cfg.Namespace).Get(ctx, cfg.DepName, metav1.GetOptions{}); err != nil {
		t.Errorf("deployment should survive a foreign delete: %v", err)
	}
	if _, err := client.CoreV1().Services(cfg.Namespace).Get(ctx, cfg.SvcName, metav1.GetOptions{}); err != nil {
		t.Errorf("service should survive a foreign delete: %v", err)
	}

	// Deleting with the exact model ID works.
	if err := deleteModel(context.Background(), client, cfg.Namespace, cfg.Model, true, 0); err != nil {
		t.Fatalf("delete with the correct model ID: %v", err)
	}
	if _, err := client.AppsV1().Deployments(cfg.Namespace).Get(ctx, cfg.DepName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("deployment should be gone: %v", err)
	}
}

// collidingConfigs returns two configs whose model IDs sanitize to the
// same label (the reviewer's Model_A / model-a case).
func collidingConfigs() (*serveConfig, *serveConfig) {
	a := testConfig()
	a.Model = "Model_A"
	a.Sanitized = "model-a"
	a.DepName, _ = deploymentName(a.Model)
	a.SvcName, _ = serviceName(a.Model)
	b := testConfig()
	b.Model = "model-a"
	b.Sanitized = "model-a"
	b.DepName, _ = deploymentName(b.Model)
	b.SvcName, _ = serviceName(b.Model)
	return a, b
}

// TestKubeswap_PodSelectionIsModelUnique Verifies pod lookups are scoped to one deployment via its unique label.
func TestKubeswap_PodSelectionIsModelUnique(t *testing.T) {
	client := newFakeClient()
	ctx := context.Background()
	cfgA, cfgB := collidingConfigs()
	if _, err := ensureResources(client, cfgA); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureResources(client, cfgB); err != nil {
		t.Fatal(err)
	}

	// Only model B has a pod, and it is ready; model A's pod is not
	// (up) yet. Model A's wrapper must not see B's pod.
	podB := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cfgB.DepName + "-pod",
			Namespace: cfgB.Namespace,
			Labels:    podLabels(cfgB.Sanitized, cfgB.DepName),
		},
		Status: corev1.PodStatus{
			PodIP: "10.0.0.9",
			Conditions: []corev1.PodCondition{{
				Type: corev1.PodReady, Status: corev1.ConditionTrue,
			}},
		},
	}
	if _, err := client.CoreV1().Pods(cfgB.Namespace).Create(ctx, podB, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	depA, err := client.AppsV1().Deployments(cfgA.Namespace).Get(ctx, cfgA.DepName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	srvA := newServer(cfgA, client, "", false, time.Second, 300*time.Second)
	if st := srvA.findPod(ctx, depA); st.pod != nil {
		t.Fatalf("findPod for %q must not return sibling pod %q", cfgA.Model, st.pod.Name)
	}

	// Model A's Service selector must not match model B's pod.
	selA := labels.SelectorFromSet(podSelectorLabels(cfgA.Sanitized, cfgA.DepName))
	if selA.Matches(labels.Set(podB.Labels)) {
		t.Errorf("service selector for %q matches sibling pod labels %v", cfgA.Model, podB.Labels)
	}
	selB := labels.SelectorFromSet(podSelectorLabels(cfgB.Sanitized, cfgB.DepName))
	if !selB.Matches(labels.Set(podB.Labels)) {
		t.Errorf("service selector for %q must match its own pod", cfgB.Model)
	}

	// Deleting model A (with wait) must succeed immediately despite the
	// sibling pod still running, and must not touch model B.
	if err := deleteModel(context.Background(), client, cfgA.Namespace, cfgA.Model, false, 5*time.Second); err != nil {
		t.Fatalf("deleteModel: %v", err)
	}
	if _, err := client.CoreV1().Pods(cfgB.Namespace).Get(ctx, podB.Name, metav1.GetOptions{}); err != nil {
		t.Errorf("sibling pod must survive deleting model A: %v", err)
	}
}

// TestKubeswap_WaitForDeploymentGone Verifies delete waits for the Deployment and its pods to actually terminate.
func TestKubeswap_WaitForDeploymentGone(t *testing.T) {
	client := newFakeClient()
	ctx := context.Background()

	// Absent: returns immediately.
	if err := waitForDeploymentGone(ctx, client, "llama-swap", "nope", time.Second); err != nil {
		t.Fatalf("absent: %v", err)
	}

	// Present and never deleted: times out.
	stuck := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "stuck", Namespace: "llama-swap"}}
	if _, err := client.AppsV1().Deployments("llama-swap").Create(ctx, stuck, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := waitForDeploymentGone(ctx, client, "llama-swap", "stuck", 700*time.Millisecond); err == nil {
		t.Fatal("expected timeout for a deployment that is never deleted")
	}

	// Deleted: the wait completes.
	if err := client.AppsV1().Deployments("llama-swap").Delete(ctx, "stuck", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := waitForDeploymentGone(ctx, client, "llama-swap", "stuck", time.Second); err != nil {
		t.Fatalf("deleted: %v", err)
	}
}

// TestKubeswap_WaitForPodsGone verifies delete --wait holds until the pod
// objects disappear, not just until they start terminating.
func TestKubeswap_WaitForPodsGone(t *testing.T) {
	client := newFakeClient()
	ctx := context.Background()
	sanitized := "m"
	depName := "kubeswap-m-abcd1234"

	// Absent: returns immediately.
	if err := waitForPodsGone(ctx, client, "llama-swap", sanitized, depName, time.Second); err != nil {
		t.Fatalf("absent: %v", err)
	}

	// Terminating (deletion timestamp set, object still listed): the pod
	// may still hold the GPU, so the wait must time out rather than
	// return. (The real API sets the timestamp on delete; the fake
	// client stores the object as given, so we set it ourselves.)
	now := metav1.Now()
	terminating := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:              "p1",
		Namespace:         "llama-swap",
		Labels:            podSelectorLabels(sanitized, depName),
		DeletionTimestamp: &now,
	}}
	if _, err := client.CoreV1().Pods("llama-swap").Create(ctx, terminating, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := waitForPodsGone(ctx, client, "llama-swap", sanitized, depName, 700*time.Millisecond); err == nil {
		t.Fatal("expected timeout for a pod that is only terminating, not gone")
	}

	// Object removed: the wait completes.
	if err := client.CoreV1().Pods("llama-swap").Delete(ctx, "p1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := waitForPodsGone(ctx, client, "llama-swap", sanitized, depName, time.Second); err != nil {
		t.Fatalf("removed: %v", err)
	}
}

// reserveNameReactor makes deployment creates fail with AlreadyExists
// until the given count is exhausted, simulating a name still reserved
// by a deletion in progress.
func reserveNameReactor(client *fake.Clientset, name string, fails int) {
	client.PrependReactor("create", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create := action.(k8stesting.CreateActionImpl)
		if len(create.GetCreateOptions().DryRun) != 0 {
			return false, nil, nil
		}
		if action.GetResource().Resource == "deployments" && fails > 0 {
			fails--
			return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Group: "apps", Resource: "deployments"}, name)
		}
		return false, nil, nil
	})
}

// TestKubeswap_CreateMissingRetriesReservedName Verifies creation retries while the old Deployment's name is still reserved.
func TestKubeswap_CreateMissingRetriesReservedName(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	reserveNameReactor(client, cfg.DepName, 2) // two failed attempts, then success
	old := createRetryInterval
	createRetryInterval = 10 * time.Millisecond
	defer func() { createRetryInterval = old }()

	created, err := createMissing(context.Background(), client, cfg)
	if err != nil {
		t.Fatalf("createMissing: %v", err)
	}
	found := false
	for _, c := range created {
		if c == "deployment/"+cfg.DepName {
			found = true
		}
	}
	if !found {
		t.Errorf("expected deployment in created list: %v", created)
	}
	if _, err := client.AppsV1().Deployments(cfg.Namespace).Get(context.Background(), cfg.DepName, metav1.GetOptions{}); err != nil {
		t.Errorf("deployment should exist after retries: %v", err)
	}
}

// TestKubeswap_CreateMissingFailsOnPersistentReservation Verifies creation fails with a clear error when the name stays reserved.
func TestKubeswap_CreateMissingFailsOnPersistentReservation(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	reserveNameReactor(client, cfg.DepName, 1000)
	old := createRetryInterval
	createRetryInterval = 10 * time.Millisecond
	defer func() { createRetryInterval = old }()

	if _, err := createMissing(context.Background(), client, cfg); err == nil {
		t.Fatal("expected an error when the name stays reserved")
	} else if !strings.Contains(err.Error(), "still reserved") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestKubeswap_CreateMissingHonorsContext verifies the retry wait is
// interruptible: with the name held forever and the context canceled
// mid-retry, createMissing returns the context error instead of burning
// all maxCreateAttempts (a stalled API must not pin serve before it
// opens its listener).
func TestKubeswap_CreateMissingHonorsContext(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	reserveNameReactor(client, cfg.DepName, 1000) // never frees up
	old := createRetryInterval
	createRetryInterval = 10 * time.Millisecond
	defer func() { createRetryInterval = old }()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { _, err := createMissing(ctx, client, cfg); errCh <- err }()
	time.Sleep(50 * time.Millisecond) // a few retry rounds
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("expected context.Canceled, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("createMissing did not return on context cancel")
	}
}

// TestKubeswap_StrictReplaceRetriesReservedName Verifies a strict replacement retries creation while the name is still reserved.
func TestKubeswap_StrictReplaceRetriesReservedName(t *testing.T) {
	client := newFakeClient()
	ctx := context.Background()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}

	// Drift the image, then make the first create after the delete hit a
	// name still reserved (the reported race).
	dep, _ := client.AppsV1().Deployments(cfg.Namespace).Get(ctx, cfg.DepName, metav1.GetOptions{})
	dep.Spec.Template.Spec.Containers[0].Image = "someone-else:latest"
	if _, err := client.AppsV1().Deployments(cfg.Namespace).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	reserveNameReactor(client, cfg.DepName, 1)
	old := createRetryInterval
	createRetryInterval = 10 * time.Millisecond
	defer func() { createRetryInterval = old }()

	cfg.Strict = true
	res, err := ensureResources(client, cfg)
	if err != nil {
		t.Fatalf("strict replace: %v", err)
	}
	if res.Adopted {
		t.Error("drifted deployment should be replaced")
	}

	// The regression: the replacement must actually exist with the new
	// spec (old code accepted AlreadyExists, then the name disappeared
	// with the old object and serve shut down).
	got, err := client.AppsV1().Deployments(cfg.Namespace).Get(ctx, cfg.DepName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("replacement deployment missing: %v", err)
	}
	if got.Spec.Template.Spec.Containers[0].Image != cfg.Image {
		t.Errorf("replacement image: %s", got.Spec.Template.Spec.Containers[0].Image)
	}
}

// TestKubeswap_DeleteIgnoresSiblingDeployment Verifies delete leaves a sibling model's Deployment untouched.
func TestKubeswap_DeleteIgnoresSiblingDeployment(t *testing.T) {
	client := newFakeClient()
	ctx := context.Background()
	cfgA, cfgB := collidingConfigs()
	// Model B (a sanitizing sibling) is loaded; model A is not. Deleting
	// A must be a clean no-op, not an ownership error on B's resources.
	if _, err := ensureResources(client, cfgB); err != nil {
		t.Fatal(err)
	}
	if err := deleteModel(context.Background(), client, cfgA.Namespace, cfgA.Model, false, 0); err != nil {
		t.Fatalf("deleteModel: %v", err)
	}
	if _, err := client.AppsV1().Deployments(cfgB.Namespace).Get(ctx, cfgB.DepName, metav1.GetOptions{}); err != nil {
		t.Errorf("sibling deployment must survive: %v", err)
	}
}

// TestKubeswap_GCAllowedModels Verifies --models parsing, including comma-separated entries.
func TestKubeswap_GCAllowedModels(t *testing.T) {
	allowed, err := gcAllowedModels([]string{"a", "b"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !allowed["a"] || !allowed["b"] || allowed["c"] {
		t.Errorf("allowed: %v", allowed)
	}

	// The documented comma-separated form must produce separate entries,
	// not one literal "a,b" key (which would GC both models).
	allowed, err = gcAllowedModels([]string{"a,b"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !allowed["a"] || !allowed["b"] || allowed["a,b"] {
		t.Errorf("comma-separated allowed: %v", allowed)
	}

	// Repeatable and comma-separated forms compose; whitespace is trimmed.
	allowed, err = gcAllowedModels([]string{"a,b", " c ,"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !allowed["a"] || !allowed["b"] || !allowed["c"] || len(allowed) != 3 {
		t.Errorf("mixed allowed: %v", allowed)
	}
	if _, err := gcAllowedModels(nil, ""); err == nil {
		t.Error("expected error with no models and no config")
	}
}

// TestKubeswap_GCAllowedModelsFromConfig Verifies gc derives the allowed model set from a llama-swap config file.
func TestKubeswap_GCAllowedModelsFromConfig(t *testing.T) {
	cfgFile := t.TempDir() + "/config.yaml"
	data := []byte("models:\n  model-a:\n    cmd: sleep 1\n  model-b:\n    cmd: sleep 2\n")
	if err := os.WriteFile(cfgFile, data, 0o644); err != nil {
		t.Fatal(err)
	}
	allowed, err := gcAllowedModels(nil, cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if !allowed["model-a"] || !allowed["model-b"] {
		t.Errorf("allowed: %v", allowed)
	}
}

// TestKubeswap_GCCollectsStaleWorkloads Verifies gc collects the workloads of models no longer allowed.
func TestKubeswap_GCCollectsStaleWorkloads(t *testing.T) {
	client := newFakeClient()
	cfgA := testConfig()
	cfgA.Model = "model-a"
	cfgA.Sanitized = "model-a"
	cfgA.DepName, _ = deploymentName(cfgA.Model)
	cfgA.SvcName, _ = serviceName(cfgA.Model)
	cfgB := testConfig()
	cfgB.Model = "model-b"
	cfgB.Sanitized = "model-b"
	cfgB.DepName, _ = deploymentName(cfgB.Model)
	cfgB.SvcName, _ = serviceName(cfgB.Model)
	if _, err := ensureResources(client, cfgA); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureResources(client, cfgB); err != nil {
		t.Fatal(err)
	}

	// model-b was removed from config: only model-a survives.
	allowed := map[string]bool{"model-a": true}
	ctx := context.Background()
	deleted, err := gcCollect(client, "llama-swap", allowed, false, false)
	if err != nil {
		t.Fatalf("gcCollect: %v", err)
	}
	if len(deleted) != 1 || deleted[0] != "model-b" {
		t.Errorf("deleted: %v", deleted)
	}
	if _, err := client.AppsV1().Deployments("llama-swap").Get(ctx, cfgA.DepName, metav1.GetOptions{}); err != nil {
		t.Errorf("model-a should survive: %v", err)
	}
	if _, err := client.AppsV1().Deployments("llama-swap").Get(ctx, cfgB.DepName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("model-b should be collected, err=%v", err)
	}
	if _, err := client.CoreV1().Services("llama-swap").Get(ctx, cfgB.SvcName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("model-b service should be collected, err=%v", err)
	}

	// A managed object without the model-id annotation cannot be matched
	// against the config (the allowed set holds original IDs) nor deleted
	// by name: gc must skip it, not claim it.
	stale, _ := cfgA.renderDeployment()
	stale.Name = "stale-no-annotation"
	stale.Annotations = map[string]string{}
	stale.Labels = map[string]string{labelManagedBy: managedByValue, labelModel: "stale"}
	if _, err := client.AppsV1().Deployments("llama-swap").Create(ctx, stale, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deleted, err = gcCollect(client, "llama-swap", allowed, false, false)
	if err != nil {
		t.Fatalf("gcCollect (second pass): %v", err)
	}
	if len(deleted) != 0 {
		t.Errorf("second pass should collect nothing, got %v", deleted)
	}
	if _, err := client.AppsV1().Deployments("llama-swap").Get(ctx, "stale-no-annotation", metav1.GetOptions{}); err != nil {
		t.Errorf("unannotated deployment should be skipped, not deleted: %v", err)
	}
}

// TestKubeswap_FindPod Verifies pod lookup by the deployment's unique label.
func TestKubeswap_FindPod(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	s := newServer(cfg, client, "", true, time.Millisecond, 300*time.Second)
	ctx := context.Background()

	// No pods at all.
	dep, _ := cfg.renderDeployment()
	st := s.findPod(ctx, dep)
	if st.ready || st.pod != nil {
		t.Errorf("expected not ready with no pod, got %+v", st)
	}

	// Pending pod.
	pending := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "p1", Namespace: "llama-swap",
			Labels: podLabels(cfg.Sanitized, cfg.DepName),
			UID:    types.UID("u1"),
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	if _, err := client.CoreV1().Pods("llama-swap").Create(ctx, pending, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	st = s.findPod(ctx, dep)
	if st.ready {
		t.Error("pending pod should not be ready")
	}

	// Ready pod with an IP.
	ready := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "p1", Namespace: "llama-swap",
			Labels: podLabels(cfg.Sanitized, cfg.DepName),
			UID:    types.UID("u1"),
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: "10.0.0.5",
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
	if _, err := client.CoreV1().Pods("llama-swap").Update(ctx, ready, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	st = s.findPod(ctx, dep)
	if !st.ready || st.pod == nil || st.pod.Status.PodIP != "10.0.0.5" {
		t.Errorf("expected ready pod with IP, got %+v", st)
	}
}

// TestKubeswap_PodUpstream checks the proxy target after pod discovery.
func TestKubeswap_PodUpstream(t *testing.T) {
	for _, tt := range []struct{ name, ip, override, want string }{
		{"IPv4", "10.0.0.5", "", "http://10.0.0.5:8080"},
		{"IPv6", "2001:db8::5", "", "http://[2001:db8::5]:8080"},
		{"override", "2001:db8::5", "http://localhost:9000", "http://localhost:9000"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			s := newTestServer(cfg, tt.override)
			if _, err := ensureResources(s.client, cfg); err != nil {
				t.Fatal(err)
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: cfg.Namespace, Labels: podLabels(cfg.Sanitized, cfg.DepName)},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning, PodIP: tt.ip,
					Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				},
			}
			if _, err := s.client.CoreV1().Pods(cfg.Namespace).Create(t.Context(), pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			s.pollOnce(t.Context())
			if got := s.backend.Load().upstream; got != tt.want {
				t.Errorf("upstream = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestKubeswap_PollOnceRequestsStopOnDeletion Verifies the poll loop stops the wrapper when its Deployment is deleted.
// TestKubeswap_PollOnceBoundedByContext verifies a failing API call
// (what a hung control plane produces once the per-call timeout fires)
// surfaces as a not-ready reason instead of stalling the poller. The
// fake client ignores context deadlines, so the failure is simulated
// with a reactor returning a server error on the deployment Get.
func TestKubeswap_PollOnceBoundedByContext(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}
	old := apiCallTimeout
	apiCallTimeout = 50 * time.Millisecond
	defer func() { apiCallTimeout = old }()
	client.PrependReactor("get", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewGenericServerResponse(
			http.StatusInternalServerError, "get", schema.GroupResource{Resource: "deployments"}, "", "boom", 0, false)
	})
	s := newServer(cfg, client, "", true, time.Millisecond, 300*time.Second)
	start := time.Now()
	s.pollOnce(context.Background())
	if time.Since(start) > 5*time.Second {
		t.Error("pollOnce should not block long on an API failure")
	}
	if s.backend.Load().ready {
		t.Fatal("expected not ready")
	}
	reason := s.backend.Load().reason
	if !strings.Contains(reason, "error getting deployment") {
		t.Errorf("reason should report the API failure, got %q", reason)
	}
}

func TestKubeswap_PollOnceRequestsStopOnDeletion(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}
	s := newServer(cfg, client, "", true, time.Millisecond, 300*time.Second)
	ctx := context.Background()

	// Deployment exists: no stop requested, not-ready (no pod) reported.
	s.pollOnce(ctx)
	select {
	case <-s.stopCh:
		t.Fatal("stop requested while deployment exists")
	default:
	}
	if s.backend.Load().ready {
		t.Error("should not be ready without a pod")
	}
	if reason := s.backend.Load().reason; reason == "" {
		t.Error("expected a not-ready reason")
	}

	// Delete the deployment: serve must request a stop.
	if err := client.AppsV1().Deployments("llama-swap").Delete(ctx, cfg.DepName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	s.pollOnce(ctx)
	select {
	case <-s.stopCh:
	default:
		t.Fatal("stop not requested after deployment deletion")
	}
}

// TestKubeswap_PodReason verifies the status REASON column summarizes the
// common not-ready causes.
func TestKubeswap_PodReason(t *testing.T) {
	// Ready: no reason.
	ready := &corev1.Pod{}
	ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if got := podReason(ready); got != "" {
		t.Errorf("ready pod: got %q, want empty", got)
	}

	// Unscheduled: the scheduler's verdict, e.g. no GPU capacity.
	pending := &corev1.Pod{}
	pending.Status.Phase = corev1.PodPending
	pending.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
		Message: "0/9 nodes are available: 9 Insufficient amd.com/gpu",
	}}
	if got := podReason(pending); !strings.Contains(got, "Insufficient amd.com/gpu") {
		t.Errorf("pending pod: got %q, want the scheduler message", got)
	}

	// CrashLoopBackOff: the container waiting state.
	crashed := &corev1.Pod{}
	crashed.Status.ContainerStatuses = []corev1.ContainerStatus{{
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason: "CrashLoopBackOff", Message: "back-off 5m0s restarting failed container=server",
		}},
	}}
	if got := podReason(crashed); !strings.Contains(got, "CrashLoopBackOff") {
		t.Errorf("crashlooping pod: got %q, want CrashLoopBackOff", got)
	}

	// Just crashed: Terminated with a reason and exit code, reported
	// before the waiting state (which only appears once the backoff
	// starts) and before the starting fallback.
	justCrashed := &corev1.Pod{}
	justCrashed.Status.ContainerStatuses = []corev1.ContainerStatus{{
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: 1, Reason: "Error",
		}},
	}}
	if got := podReason(justCrashed); got != "Error (exit code 1)" {
		t.Errorf("terminated pod: got %q, want %q", got, "Error (exit code 1)")
	}
	oom := &corev1.Pod{}
	oom.Status.ContainerStatuses = []corev1.ContainerStatus{{
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: 137, Reason: "OOMKilled",
		}},
	}}
	if got := podReason(oom); got != "OOMKilled (exit code 137)" {
		t.Errorf("OOM-killed pod: got %q, want %q", got, "OOMKilled (exit code 137)")
	}

	// Running but not ready: probes still passing.
	starting := &corev1.Pod{}
	starting.Status.ContainerStatuses = []corev1.ContainerStatus{{
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
	if got := podReason(starting); got != "starting" {
		t.Errorf("running pod: got %q, want starting", got)
	}

	// Running but not ready, container started recently: still a normal
	// model load, not "stuck".
	loading := &corev1.Pod{}
	loading.Status.ContainerStatuses = []corev1.ContainerStatus{{
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
			StartedAt: metav1.NewTime(time.Now().Add(-time.Minute)),
		}},
	}}
	if got := podReason(loading); got != "starting" {
		t.Errorf("recently started running pod: got %q, want starting", got)
	}

	// Running but not ready for a long time: the probe cannot be passing
	// (the classic cause is a backend bound to loopback); say so. No
	// startup probe in the spec, so the fallback window applies.
	stuck := &corev1.Pod{}
	stuck.Status.ContainerStatuses = []corev1.ContainerStatus{{
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
			StartedAt: metav1.NewTime(time.Now().Add(-10 * time.Minute)),
		}},
	}}
	if got := podReason(stuck); !strings.Contains(got, "still not ready") {
		t.Errorf("long-running not-ready pod: got %q, want a stuck reason", got)
	}

	// Running beyond the generic window but INSIDE a configured startup
	// window (the spec's startup probe allows ten minutes): a slow model
	// load is still normal, not stuck.
	slowLoad := &corev1.Pod{}
	slowLoad.Spec.Containers = []corev1.Container{{
		Name: "server",
		StartupProbe: &corev1.Probe{
			PeriodSeconds:    5,
			FailureThreshold: 120, // 120 × 5s = 10m startup window
		},
	}}
	slowLoad.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "server",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
			StartedAt: metav1.NewTime(time.Now().Add(-7 * time.Minute)),
		}},
	}}
	if got := podReason(slowLoad); got != "starting" {
		t.Errorf("slow load inside its startup window: got %q, want starting", got)
	}

	// ... and the same pod past the window is stuck again.
	slowLoad.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(time.Now().Add(-11 * time.Minute))
	if got := podReason(slowLoad); !strings.Contains(got, "still not ready") {
		t.Errorf("load past its startup window: got %q, want a stuck reason", got)
	}
}

// TestKubeswap_PodNotReadyReason verifies the wrapper's readiness reason
// describes a running container neutrally inside the startup window and
// only offers the loopback diagnosis once the window has elapsed.
func TestKubeswap_PodNotReadyReason(t *testing.T) {
	window := 10 * time.Minute

	pod := &corev1.Pod{}
	pod.Name = "smollm2-abc"
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "server",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
			StartedAt: metav1.NewTime(time.Now().Add(-time.Minute)),
		}},
	}}
	if got := podNotReadyReason(pod, window); strings.Contains(got, "probes not passing") {
		t.Errorf("running pod inside the startup window: got %q, want no stuck diagnosis", got)
	}

	// Past the window: the loopback diagnosis is the point of the hint.
	pod.Status.ContainerStatuses[0].State.Running.StartedAt = metav1.NewTime(time.Now().Add(-11 * time.Minute))
	got := podNotReadyReason(pod, window)
	if !strings.Contains(got, "server running but probes not passing") || !strings.Contains(got, "0.0.0.0") {
		t.Errorf("running pod past the startup window: got %q, want the probe/loopback hint", got)
	}
}

// TestKubeswap_RunLogs verifies log tailing: a model with no pod gets a
// clean error, a model with a pod streams, and a sibling model's pod
// (same sanitized label, different deployment) is out of reach.
func TestKubeswap_RunLogs(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}

	if err := runLogs(context.Background(), client, "llama-swap", cfg.Model, 10, false); err == nil || !strings.Contains(err.Error(), "no pod") {
		t.Fatalf("expected a no-pod error, got %v", err)
	}

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "m1", Namespace: "llama-swap",
		Labels: podSelectorLabels(cfg.Sanitized, cfg.DepName),
	}}
	if _, err := client.CoreV1().Pods("llama-swap").Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := runLogs(context.Background(), client, "llama-swap", cfg.Model, 10, false); err != nil {
		t.Fatalf("runLogs with a pod: %v", err)
	}

	// A pod carrying only the coarse model label for a DIFFERENT deployment
	// must not be picked up.
	sibling := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "m2", Namespace: "llama-swap",
		Labels: podSelectorLabels(cfg.Sanitized, "some-other-deployment"),
	}}
	if _, err := client.CoreV1().Pods("llama-swap").Create(context.Background(), sibling, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	found, err := findModelPod(context.Background(), client, "llama-swap", cfg.Sanitized, cfg.DepName)
	if err != nil || found == nil || found.Name != "m1" {
		t.Fatalf("findModelPod: got %v, err %v; want pod m1", found, err)
	}

	// A canceled context in follow mode is a normal stop (the Ctrl+C
	// path): it must not surface as an error.
	fctx, fcancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		fcancel()
	}()
	if err := runLogs(fctx, client, "llama-swap", cfg.Model, 10, true); err != nil {
		t.Errorf("canceled follow should exit quietly, got %v", err)
	}
	fcancel()
}

// TestKubeswap_GCDryRunKeepsWorkloads verifies --dry-run reports the
// collection plan without deleting anything.
func TestKubeswap_GCDryRunKeepsWorkloads(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{} // the model is not allowed: gc would collect it
	ctx := context.Background()

	got, err := gcCollect(client, "llama-swap", allowed, false, true)
	if err != nil {
		t.Fatalf("gcCollect dry-run: %v", err)
	}
	if len(got) != 1 || got[0] != cfg.Model {
		t.Errorf("dry-run should report the model, got %v", got)
	}
	if _, err := client.AppsV1().Deployments("llama-swap").Get(ctx, cfg.DepName, metav1.GetOptions{}); err != nil {
		t.Fatalf("dry-run must not delete the deployment: %v", err)
	}
	if _, err := client.CoreV1().Services("llama-swap").Get(ctx, cfg.SvcName, metav1.GetOptions{}); err != nil {
		t.Fatalf("dry-run must not delete the service: %v", err)
	}

	got, err = gcCollect(client, "llama-swap", allowed, false, false)
	if err != nil {
		t.Fatalf("gcCollect: %v", err)
	}
	if len(got) != 1 || got[0] != cfg.Model {
		t.Errorf("collect should report the model, got %v", got)
	}
	if _, err := client.AppsV1().Deployments("llama-swap").Get(ctx, cfg.DepName, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("the real run should delete the deployment, err=%v", err)
	}
}

// TestKubeswap_StatusWatchSurvivesTransientError verifies the watch loop
// prints a tick error instead of dying: the second API call fails, the
// loop keeps going, and ctx cancellation stops it cleanly.
func TestKubeswap_StatusWatchSurvivesTransientError(t *testing.T) {
	client := newFakeClient()
	cfg := testConfig()
	if _, err := ensureResources(client, cfg); err != nil {
		t.Fatal(err)
	}
	calls := 0
	client.PrependReactor("list", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		if calls == 2 {
			return true, nil, errors.New("boom")
		}
		return false, nil, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runStatusWithClient(ctx, client, "llama-swap", true, 10*time.Millisecond)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("watch should survive the transient error and stop on ctx cancel, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch did not stop on ctx cancel")
	}
	if calls < 2 {
		t.Errorf("expected at least 2 list calls, got %d", calls)
	}
}
