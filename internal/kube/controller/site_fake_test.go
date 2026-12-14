package controller

import (
	"github.com/google/uuid"
	internalclient "github.com/skupperproject/skupper/internal/kube/client"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	skupperfake "github.com/skupperproject/skupper/pkg/generated/client/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubejson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	testing "k8s.io/client-go/testing"
)

// Share Service values between typed and dynamic clients and seed identities.
func prepareSiteFake(clients internalclient.Clients) {
	kube := clients.GetKubeClient().(*kubefake.Clientset)
	dynamic := clients.GetDynamicClient().(*dynamicfake.FakeDynamicClient)
	skupper := clients.GetSkupperClient().(*skupperfake.Clientset)
	seed := func(fake *testing.Fake, tracker testing.ObjectTracker, kinds []schema.GroupVersionKind) {
		identity := func(object runtime.Object) {
			if object, err := meta.Accessor(object); err == nil {
				if object.GetUID() == "" {
					object.SetUID(types.UID(uuid.NewString()))
				}
				if object.GetResourceVersion() == "" {
					object.SetResourceVersion("1")
				}
			}
		}
		for _, kind := range kinds {
			resource, _ := meta.UnsafeGuessKindToResource(kind)
			list, err := tracker.List(resource, kind, "")
			if err != nil {
				panic(err)
			}
			objects, err := meta.ExtractList(list)
			if err != nil {
				panic(err)
			}
			for _, object := range objects {
				identity(object)
				metadata, _ := meta.Accessor(object)
				if err := tracker.Update(resource, object, metadata.GetNamespace()); err != nil {
					panic(err)
				}
			}
		}
		fake.PrependReactor("create", "*", func(action testing.Action) (bool, runtime.Object, error) {
			identity(action.(testing.CreateAction).GetObject())
			return false, nil, nil
		})
	}
	var kinds []schema.GroupVersionKind
	for _, kind := range []string{"Site", "Listener", "MultiKeyListener", "Connector", "Link", "RouterAccess", "SecuredAccess", "Certificate", "AttachedConnector", "AttachedConnectorBinding", "AccessToken", "AccessGrant"} {
		kinds = append(kinds, skupperv2alpha1.SchemeGroupVersion.WithKind(kind))
	}
	seed(&skupper.Fake, skupper.Tracker(), kinds)
	kinds = nil
	for _, kind := range []string{"Service", "Secret", "ConfigMap"} {
		kinds = append(kinds, corev1.SchemeGroupVersion.WithKind(kind))
	}
	seed(&kube.Fake, kube.Tracker(), kinds)
	seed(&dynamic.Fake, dynamic.Tracker(), []schema.GroupVersionKind{{Group: "apps", Version: "v1", Kind: "Deployment"}})
	serviceResult := func(object runtime.Object, err error) (bool, runtime.Object, error) {
		if err != nil || object == nil {
			return true, nil, err
		}
		data, err := runtime.DefaultUnstructuredConverter.ToUnstructured(object)
		return true, &unstructured.Unstructured{Object: data}, err
	}
	dynamic.PrependReactor("*", "services", func(action testing.Action) (bool, runtime.Object, error) {
		// Use the typed fake's Service storage, watch stream and reactors.
		switch a := action.(type) {
		case testing.PatchAction:
			if a.GetPatchType() == types.ApplyPatchType {
				_, object, err := mergeFakeApply(func(action testing.Action) (bool, runtime.Object, error) {
					object, err := kube.Invokes(action, &corev1.Service{})
					return true, object, err
				}, a, &corev1.Service{})
				return serviceResult(object, err)
			}
		case testing.CreateAction:
			o := &corev1.Service{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(a.GetObject().(*unstructured.Unstructured).Object, o); err != nil {
				return true, nil, err
			}
			action = testing.NewCreateAction(action.GetResource(), action.GetNamespace(), o)
		case testing.UpdateAction:
			o := &corev1.Service{}
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(a.GetObject().(*unstructured.Unstructured).Object, o); err != nil {
				return true, nil, err
			}
			action = testing.NewUpdateAction(action.GetResource(), action.GetNamespace(), o)
		}
		object, err := kube.Invokes(action, &corev1.Service{})
		return serviceResult(object, err)
	})
	dynamic.PrependWatchReactor("services", func(action testing.Action) (bool, watch.Interface, error) {
		stream, err := kube.InvokesWatch(action)
		return true, stream, err
	})
}

// Scope tests merge authored values; SSA semantics are tested against envtest.
func mergeFakeApply(react testing.ReactionFunc, action testing.PatchAction, object runtime.Object) (bool, runtime.Object, error) {
	resource, namespace, name := action.GetResource(), action.GetNamespace(), action.GetName()
	_, observed, err := react(testing.NewGetAction(resource, namespace, name))
	if apierrors.IsNotFound(err) {
		if err := kubejson.Unmarshal(action.GetPatch(), object); err != nil {
			return true, nil, err
		}
		metadata, err := meta.Accessor(object)
		if err != nil {
			return true, nil, err
		}
		metadata.SetNamespace(namespace)
		metadata.SetUID(types.UID(uuid.NewString()))
		metadata.SetResourceVersion("1")
		return react(testing.NewCreateAction(resource, namespace, object))
	}
	if err != nil {
		return true, nil, err
	}
	actual, err := runtime.DefaultUnstructuredConverter.ToUnstructured(observed)
	if err != nil {
		return true, nil, err
	}
	var wanted map[string]interface{}
	if err := kubejson.Unmarshal(action.GetPatch(), &wanted); err != nil {
		return true, nil, err
	}
	if match(wanted, actual) == nil {
		return true, observed, nil
	}
	return react(testing.NewPatchAction(resource, namespace, name, types.MergePatchType, action.GetPatch()))
}
