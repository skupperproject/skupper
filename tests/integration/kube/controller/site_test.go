//go:build integration

package kubecontrollertest

import (
	"context"
	"testing"
	"time"

	"github.com/skupperproject/skupper/internal/fixtures"
	"github.com/skupperproject/skupper/internal/kube/site/resources"
	"gotest.tools/v3/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
)

func TestSimpleSite(t *testing.T) {
	tc := setup(t)
	namespace := "simple-site"
	tc.createNamespace(namespace)

	ctx := context.Background()
	_, err := tc.clients.GetSkupperClient().SkupperV2alpha1().Sites(namespace).Create(ctx, fixtures.Site("mysite", namespace), metav1.CreateOptions{})
	assert.NilError(t, err)

	waitFor(t, 30*time.Second, 250*time.Millisecond, func() (bool, error) {
		actual, err := tc.clients.GetSkupperClient().SkupperV2alpha1().Sites(namespace).Get(ctx, "mysite", metav1.GetOptions{})
		if done, err := retryOnNotFound(err); !done {
			return false, err
		}
		configured := meta.FindStatusCondition(actual.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
		if configured == nil || configured.Status != metav1.ConditionTrue {
			return false, nil
		}
		return true, nil
	})

	actualSite, err := tc.clients.GetSkupperClient().SkupperV2alpha1().Sites(namespace).Get(ctx, "mysite", metav1.GetOptions{})
	assert.NilError(t, err)
	verifyStatus(t, fixtures.Status(skupperv2alpha1.StatusPending, "Not Running",
		fixtures.Condition(skupperv2alpha1.CONDITION_TYPE_CONFIGURED, metav1.ConditionTrue, "Ready", "OK")),
		actualSite.Status.Status)

	deployment, err := tc.clients.GetKubeClient().AppsV1().Deployments(namespace).Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, deployment.Labels["skupper.io/component"], "router")
	assert.Equal(t, deployment.Labels["application"], "skupper-router")
	assert.Equal(t, len(deployment.Spec.Template.Spec.Containers), 2)
}

func TestSiteNativeApply(t *testing.T) {
	tc := setup(t)
	tc.createNamespace("native-apply")
	ctx := context.Background()
	services := tc.clients.GetDynamicClient().Resource(schema.GroupVersionResource{Version: "v1", Resource: "services"}).Namespace("native-apply")
	desired := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "listener", "namespace": "native-apply", "annotations": map[string]interface{}{"owned": "original"}},
		"spec":     map[string]interface{}{"selector": map[string]interface{}{"app": "router"}, "ports": []interface{}{map[string]interface{}{"port": int64(8080)}}},
	}}
	apply := func(observed *unstructured.Unstructured) *unstructured.Unstructured {
		t.Helper()
		result, err := resources.ApplyNative(ctx, services, observed, desired, "skupper-controller")
		assert.NilError(t, err)
		return result
	}
	created := apply(nil)
	ip, _, err := unstructured.NestedString(created.Object, "spec", "clusterIP")
	assert.NilError(t, err)
	assert.Assert(t, ip != "")
	settled := apply(created)
	assert.Equal(t, settled.GetResourceVersion(), created.GetResourceVersion())

	edited, err := services.Patch(ctx, "listener", types.MergePatchType, []byte(`{"metadata":{"annotations":{"external":"keep","owned":"changed"}},"spec":{"type":"NodePort"}}`), metav1.PatchOptions{FieldManager: "user"})
	assert.NilError(t, err)
	assert.Assert(t, edited.GetResourceVersion() != created.GetResourceVersion())
	_, err = resources.ApplyNative(ctx, services, created, desired, "skupper-controller")
	assert.Assert(t, apierrors.IsConflict(err), "stale observations must not overwrite newer writes")
	repaired := apply(edited)
	assert.Equal(t, repaired.GetAnnotations()["owned"], "original")
	assert.Equal(t, repaired.GetAnnotations()["external"], "keep")
	serviceType, _, err := unstructured.NestedString(repaired.Object, "spec", "type")
	assert.NilError(t, err)
	assert.Equal(t, serviceType, "NodePort")
	actualIP, _, err := unstructured.NestedString(repaired.Object, "spec", "clusterIP")
	assert.NilError(t, err)
	assert.Equal(t, actualIP, ip)
	desired.SetAnnotations(nil)
	removed := apply(repaired)
	_, owned := removed.GetAnnotations()["owned"]
	assert.Assert(t, !owned, "omitted owned annotation must be removed")
	assert.Equal(t, removed.GetAnnotations()["external"], "keep")

	assert.NilError(t, services.Delete(ctx, "listener", metav1.DeleteOptions{}))
	replacement := apply(nil)
	assert.Assert(t, replacement.GetUID() != removed.GetUID())
	stale := removed.DeepCopy()
	stale.SetResourceVersion(replacement.GetResourceVersion())
	_, err = resources.ApplyNative(ctx, services, stale, desired, "skupper-controller")
	assert.Assert(t, err != nil, "a stale UID must not modify a replacement")
	unchanged, err := services.Get(ctx, "listener", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, unchanged.GetResourceVersion(), replacement.GetResourceVersion())
}
