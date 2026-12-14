package watchers

import (
	"reflect"

	"k8s.io/apimachinery/pkg/runtime"
)

// Inventory is a union of disjoint informer collections. Registration and
// lifetime belong to the EventProcessor; readers require every branch to sync.
type Inventory[T runtime.Object] []*ResourceWatcher[T]

func (w Inventory[T]) HasSynced() func() bool {
	return func() bool {
		if len(w) == 0 {
			return false
		}
		for _, branch := range w {
			if !branch.HasSynced()() {
				return false
			}
		}
		return true
	}
}

func (w Inventory[T]) IsStopped() bool {
	for _, branch := range w {
		if branch.IsStopped() {
			return true
		}
	}
	return false
}

func (w Inventory[T]) List() []T {
	var result []T
	for _, branch := range w {
		result = append(result, branch.List()...)
	}
	return result
}

func (w Inventory[T]) ListNamespace(namespace string) ([]T, error) {
	var result []T
	for _, branch := range w {
		objects, err := branch.ListNamespace(namespace)
		if err != nil {
			return nil, err
		}
		result = append(result, objects...)
	}
	return result, nil
}

func (w Inventory[T]) Get(key string) (T, error) {
	var zero T
	for _, branch := range w {
		object, err := branch.Get(key)
		if err != nil || !reflect.ValueOf(object).IsNil() {
			return object, err
		}
	}
	return zero, nil
}
