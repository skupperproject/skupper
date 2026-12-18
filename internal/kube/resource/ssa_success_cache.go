package resource

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/lru"
)

// SSASuccessCache remembers the latest successful SSA request per resource and manager.
type SSASuccessCache struct {
	entries *lru.Cache
	manager string
}

func NewSSASuccessCache(capacity int, manager string) *SSASuccessCache {
	return &SSASuccessCache{entries: lru.New(capacity), manager: manager}
}

type ssaResourceKey struct {
	GVK                      schema.GroupVersionKind
	Namespace, Name, Manager string
}

type ssaReceipt struct {
	UID    types.UID
	RV     string
	Intent [sha256.Size]byte
}

func ssaKey(observed, desired *unstructured.Unstructured, manager string) (ssaResourceKey, ssaReceipt, error) {
	if desired == nil || manager == "" {
		return ssaResourceKey{}, ssaReceipt{}, fmt.Errorf("desired and manager are required")
	}
	if observed.GroupVersionKind() != desired.GroupVersionKind() || observed.GetName() != desired.GetName() || observed.GetNamespace() != desired.GetNamespace() {
		return ssaResourceKey{}, ssaReceipt{}, fmt.Errorf("observation identity does not match desired")
	}
	if observed.GetUID() == "" || observed.GetResourceVersion() == "" {
		return ssaResourceKey{}, ssaReceipt{}, fmt.Errorf("observation needs UID and resourceVersion")
	}
	// encoding/json sorts map keys; list ordering is intentionally not normalized.
	raw, err := json.Marshal(desired.Object)
	if err != nil {
		return ssaResourceKey{}, ssaReceipt{}, err
	}
	return ssaResourceKey{desired.GroupVersionKind(), desired.GetNamespace(), desired.GetName(), manager}, ssaReceipt{observed.GetUID(), observed.GetResourceVersion(), sha256.Sum256(raw)}, nil
}

// Applied reports whether desired was already applied and observed is still
// the server’s response to that apply.
func (c *SSASuccessCache) Applied(observed, desired *unstructured.Unstructured) (bool, error) {
	if desired == nil || c.manager == "" {
		return false, fmt.Errorf("desired and manager are required")
	}
	if observed == nil {
		return false, nil
	}
	k, receipt, err := ssaKey(observed, desired, c.manager)
	if err != nil {
		return false, err
	}
	stored, hit := c.entries.Get(k)
	return hit && stored.(ssaReceipt) == receipt, nil
}

// Remember records a successful, non-dry-run apply of desired that returned written.
func (c *SSASuccessCache) Remember(written, desired *unstructured.Unstructured) error {
	if written == nil {
		return fmt.Errorf("successful response required")
	}
	k, receipt, err := ssaKey(written, desired, c.manager)
	if err != nil {
		return err
	}
	c.entries.Add(k, receipt)
	return nil
}
