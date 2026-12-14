package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/csaupgrade"
	"k8s.io/utils/ptr"
)

// NativeOwnershipHandoff migrates this writer's legacy Update entries to Apply.
// Callers must establish exclusive current-Site ownership before planning it.
func NativeOwnershipHandoff(observed *unstructured.Unstructured, manager string) ([]byte, error) {
	if observed == nil {
		return nil, nil
	}
	if !slices.ContainsFunc(observed.GetManagedFields(), func(entry metav1.ManagedFieldsEntry) bool {
		return entry.Subresource == "" && entry.Operation == metav1.ManagedFieldsOperationUpdate &&
			(entry.Manager == "controller" || entry.Manager == manager)
	}) {
		return nil, nil
	}
	patch, err := csaupgrade.UpgradeManagedFieldsPatch(observed, sets.New("controller", manager), manager)
	if err != nil || len(patch) == 0 {
		return patch, err
	}
	if observed.GetUID() == "" || observed.GetResourceVersion() == "" {
		return nil, fmt.Errorf("native ownership handoff requires observed UID and resourceVersion")
	}
	var operations []map[string]interface{}
	if err := json.Unmarshal(patch, &operations); err != nil {
		return nil, err
	}
	operations = append([]map[string]interface{}{{"op": "test", "path": "/metadata/uid", "value": observed.GetUID()}}, operations...)
	return json.Marshal(operations)
}

// ApplyNative force-applies Site-authored fields. Updates are guarded against
// stale observations and replacement; an absent observation cannot prevent
// same-name adoption between snapshot and execution.
func ApplyNative(ctx context.Context, client dynamic.ResourceInterface, observed, desired *unstructured.Unstructured, manager string) (*unstructured.Unstructured, error) {
	if desired == nil || manager == "" {
		return nil, fmt.Errorf("native Site intent and field manager are required")
	}
	object := desired.DeepCopy()
	if observed != nil {
		if observed.GetUID() == "" || observed.GetResourceVersion() == "" ||
			observed.GroupVersionKind() != desired.GroupVersionKind() || observed.GetName() != desired.GetName() || observed.GetNamespace() != desired.GetNamespace() {
			return nil, fmt.Errorf("guarded native Site update requires matching observed identity, UID and resourceVersion")
		}
		object.SetUID(observed.GetUID())
		object.SetResourceVersion(observed.GetResourceVersion())
	}
	data, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	return client.Patch(ctx, object.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: manager, Force: ptr.To(true)})
}
