package site

import (
	"fmt"
	"maps"
	"slices"

	skuppertypes "github.com/skupperproject/skupper/api/types"
	"github.com/skupperproject/skupper/internal/kube/site/labels"
	"github.com/skupperproject/skupper/internal/kube/site/sizing"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// ScopeCaches holds the controller-owned informer inventories used by Site reconciliation.
type ScopeCaches struct {
	Sites             *watchers.SiteWatcher
	Listeners         *watchers.ListenerWatcher
	MultiKeyListeners *watchers.MultiKeyListenerWatcher
	Connectors        *watchers.ConnectorWatcher
	Links             *watchers.LinkWatcher
	RouterAccesses    *watchers.RouterAccessWatcher
	Accesses          *watchers.SecuredAccessWatcher
	Certificates      *watchers.CertificateWatcher
	Attached          *watchers.AttachedConnectorWatcher
	Bindings          *watchers.AttachedConnectorBindingWatcher
	Tokens            *watchers.AccessTokenWatcher
	Services          *watchers.ServiceWatcher
	Secrets           *watchers.SecretWatcher
	ConfigMaps        watchers.Inventory[*corev1.ConfigMap]
	Pods              func(Snapshot) (map[PodSubscription][]*corev1.Pod, error)
	Native            map[schema.GroupVersionResource]watchers.Inventory[*unstructured.Unstructured]
}

var siteNativeResources = []schema.GroupVersionResource{
	{Group: "apps", Version: "v1", Resource: "deployments"},
	{Version: "v1", Resource: "serviceaccounts"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
}

// SnapshotParameters supplies policy and runtime settings for a reconciliation.
type SnapshotParameters struct {
	Controlled             bool
	SourcesControlled      map[string]bool
	AccessTypes            map[string]bool
	Metadata               *labels.LabelsAndAnnotations
	Sizing                 *sizing.Registry
	RouterImage            skuppertypes.ImageDetails
	AdaptorImage           skuppertypes.ImageDetails
	Version                string
	DisableSecurityContext bool
}

// Snapshot contains copied observations from synchronized caches.
type Snapshot struct {
	Namespace string
	SnapshotParameters
	Sites             []*skupperv2alpha1.Site
	Listeners         []*skupperv2alpha1.Listener
	MultiKeyListeners []*skupperv2alpha1.MultiKeyListener
	Connectors        []*skupperv2alpha1.Connector
	Links             []*skupperv2alpha1.Link
	RouterAccesses    []*skupperv2alpha1.RouterAccess
	Accesses          []*skupperv2alpha1.SecuredAccess
	Certificates      []*skupperv2alpha1.Certificate
	Attached          []*skupperv2alpha1.AttachedConnector
	Bindings          []*skupperv2alpha1.AttachedConnectorBinding
	Tokens            []*skupperv2alpha1.AccessToken
	Services          map[string]*corev1.Service
	Secrets           map[string]*corev1.Secret
	ConfigMaps        map[string]*corev1.ConfigMap
	Pods              map[PodSubscription][]*corev1.Pod
	Native            map[schema.GroupVersionResource]map[string]*unstructured.Unstructured
}

// siteIdentity copies definitions and ownership anchors for ActiveSite selection.
func (w *ScopeCaches) siteIdentity(namespace string) (Snapshot, error) {
	s := Snapshot{Namespace: namespace}
	if w == nil || w.Sites == nil || w.Services == nil || w.ConfigMaps == nil {
		return s, fmt.Errorf("Site identity inventories unavailable")
	}
	required := []interface {
		HasSynced() func() bool
		IsStopped() bool
	}{w.Sites, w.Services, w.ConfigMaps}
	for _, gvr := range siteNativeResources {
		cache := w.Native[gvr]
		if cache == nil {
			return s, fmt.Errorf("Site identity inventory unavailable: %s", gvr)
		}
		required = append(required, cache)
	}
	for _, cache := range required {
		if cache.IsStopped() {
			return s, fmt.Errorf("Site identity inventory stopped")
		}
	}
	for _, cache := range required {
		if !cache.HasSynced()() {
			return s, fmt.Errorf("%w: Site identity inventories not synchronized", watchers.ErrObservationPending)
		}
	}
	sites, err := w.Sites.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range sites {
		s.Sites = append(s.Sites, o.DeepCopy())
	}
	s.Services = map[string]*corev1.Service{}
	services, err := w.Services.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range services {
		s.Services[o.Name] = o.DeepCopy()
	}
	s.ConfigMaps = map[string]*corev1.ConfigMap{}
	configs, err := w.ConfigMaps.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range configs {
		s.ConfigMaps[o.Name] = o.DeepCopy()
	}
	s.Native = map[schema.GroupVersionResource]map[string]*unstructured.Unstructured{}
	for _, gvr := range siteNativeResources {
		s.Native[gvr] = map[string]*unstructured.Unstructured{}
		objects, err := w.Native[gvr].ListNamespace(namespace)
		if err != nil {
			return s, err
		}
		for _, o := range objects {
			s.Native[gvr][o.GetName()] = o.DeepCopy()
		}
	}
	return s, nil
}

func (w *ScopeCaches) Snapshot(namespace string, parameters SnapshotParameters) (Snapshot, error) {
	s := Snapshot{Namespace: namespace}
	if w == nil || w.Sites == nil || w.Listeners == nil || w.Connectors == nil ||
		w.Links == nil || w.RouterAccesses == nil || w.Accesses == nil ||
		w.Certificates == nil || w.Attached == nil || w.Bindings == nil ||
		w.Tokens == nil || w.Services == nil || w.Secrets == nil ||
		w.ConfigMaps == nil || w.Pods == nil {
		return s, fmt.Errorf("Site snapshot inventories unavailable")
	}
	required := []interface {
		HasSynced() func() bool
		IsStopped() bool
	}{w.Sites, w.Listeners, w.Connectors, w.Links, w.RouterAccesses,
		w.Accesses, w.Certificates, w.Attached, w.Bindings, w.Tokens,
		w.Services, w.Secrets, w.ConfigMaps}
	// MultiKeyListener watches are registered when the API is available.
	if w.MultiKeyListeners != nil {
		required = append(required, w.MultiKeyListeners)
	}
	for _, gvr := range siteNativeResources {
		cache := w.Native[gvr]
		if cache == nil {
			return s, fmt.Errorf("Site snapshot inventory unavailable: %s", gvr)
		}
		required = append(required, cache)
	}
	for _, cache := range required {
		if cache.IsStopped() {
			return s, fmt.Errorf("Site snapshot inventory stopped")
		}
	}
	for _, cache := range required {
		if !cache.HasSynced()() {
			return s, fmt.Errorf("%w: Site snapshot inventories not synchronized", watchers.ErrObservationPending)
		}
	}
	s, err := w.siteIdentity(namespace)
	if err != nil {
		return s, err
	}
	s.SnapshotParameters = parameters
	s.SourcesControlled = maps.Clone(parameters.SourcesControlled)
	s.AccessTypes = maps.Clone(parameters.AccessTypes)
	if parameters.Metadata != nil {
		s.Metadata = parameters.Metadata.Snapshot(namespace)
	}
	if parameters.Sizing != nil {
		s.Sizing = parameters.Sizing.Snapshot()
	}
	listeners, err := w.Listeners.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range listeners {
		s.Listeners = append(s.Listeners, o.DeepCopy())
	}
	if w.MultiKeyListeners != nil {
		listeners, err := w.MultiKeyListeners.ListNamespace(namespace)
		if err != nil {
			return s, err
		}
		for _, o := range listeners {
			s.MultiKeyListeners = append(s.MultiKeyListeners, o.DeepCopy())
		}
	}
	connectors, err := w.Connectors.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range connectors {
		s.Connectors = append(s.Connectors, o.DeepCopy())
	}
	links, err := w.Links.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range links {
		s.Links = append(s.Links, o.DeepCopy())
	}
	accesses, err := w.RouterAccesses.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range accesses {
		s.RouterAccesses = append(s.RouterAccesses, o.DeepCopy())
	}
	secured, err := w.Accesses.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range secured {
		s.Accesses = append(s.Accesses, o.DeepCopy())
	}
	certificates, err := w.Certificates.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range certificates {
		s.Certificates = append(s.Certificates, o.DeepCopy())
	}
	// AttachedConnector targets cross namespace boundaries; this inventory is global.
	for _, o := range w.Attached.List() {
		if o.Spec.SiteNamespace == namespace {
			s.Attached = append(s.Attached, o.DeepCopy())
		}
	}
	bindings, err := w.Bindings.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range bindings {
		s.Bindings = append(s.Bindings, o.DeepCopy())
	}
	tokens, err := w.Tokens.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range tokens {
		s.Tokens = append(s.Tokens, o.DeepCopy())
	}
	s.Secrets = map[string]*corev1.Secret{}
	secrets, err := w.Secrets.ListNamespace(namespace)
	if err != nil {
		return s, err
	}
	for _, o := range secrets {
		s.Secrets[o.Name] = o.DeepCopy()
	}
	pods, err := w.Pods(s)
	if err != nil {
		return s, err
	}
	s.Pods = map[PodSubscription][]*corev1.Pod{}
	for query, objects := range pods {
		for _, o := range objects {
			s.Pods[query] = append(s.Pods[query], o.DeepCopy())
		}
	}
	// Informer store iteration is unordered. Lexical order also makes conflict
	// arbitration and freshly allocated ports reproducible after restart.
	slices.SortFunc(s.Sites, func(a, b *skupperv2alpha1.Site) int { return compareDefinition(a, b) })
	slices.SortFunc(s.Listeners, func(a, b *skupperv2alpha1.Listener) int { return compareDefinition(a, b) })
	slices.SortFunc(s.MultiKeyListeners, func(a, b *skupperv2alpha1.MultiKeyListener) int { return compareDefinition(a, b) })
	slices.SortFunc(s.Connectors, func(a, b *skupperv2alpha1.Connector) int { return compareDefinition(a, b) })
	slices.SortFunc(s.Links, func(a, b *skupperv2alpha1.Link) int { return compareDefinition(a, b) })
	slices.SortFunc(s.RouterAccesses, func(a, b *skupperv2alpha1.RouterAccess) int { return compareDefinition(a, b) })
	slices.SortFunc(s.Attached, func(a, b *skupperv2alpha1.AttachedConnector) int { return compareDefinition(a, b) })
	slices.SortFunc(s.Bindings, func(a, b *skupperv2alpha1.AttachedConnectorBinding) int { return compareDefinition(a, b) })
	return s, nil
}
