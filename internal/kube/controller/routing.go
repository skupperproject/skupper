package controller

import (
	"errors"

	routev1 "github.com/openshift/api/route/v1"
	"github.com/skupperproject/skupper/internal/kube/grants"
	"github.com/skupperproject/skupper/internal/kube/securedaccess"
	"github.com/skupperproject/skupper/internal/kube/site"
	"github.com/skupperproject/skupper/internal/kube/site/sizing"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"
)

func (c *Controller) registerRouting(config *Config) {
	p := c.eventProcessor
	namespace := config.WatchNamespace
	s := &site.ScopeCaches{Native: map[schema.GroupVersionResource]watchers.Inventory[*unstructured.Unstructured]{}}
	c.pods.controller = c
	c.pods.watches = map[site.PodSubscription]*podObservation{}
	s.Pods = c.snapshotPods
	c.siteCaches, c.siteScope.Caches = s, s
	s.Sites = p.WatchSites(namespace, routeSite[*skupperv2alpha1.Site](c))
	s.Listeners = p.WatchListeners(namespace, routeSite[*skupperv2alpha1.Listener](c))
	s.MultiKeyListeners = p.WatchMultiKeyListeners(namespace, routeSite[*skupperv2alpha1.MultiKeyListener](c))
	s.Connectors = p.WatchConnectors(namespace, routeSite[*skupperv2alpha1.Connector](c))
	s.RouterAccesses = p.WatchRouterAccesses(namespace, routeSite[*skupperv2alpha1.RouterAccess](c))
	s.Attached = p.WatchAttachedConnectors(namespace, func(string, *skupperv2alpha1.AttachedConnector) error {
		// Queue the Pods handler because AttachedConnector selectors define source-namespace watches.
		c.eventProcessor.Enqueue(&c.pods, "")
		c.enqueueAllSites()
		return nil
	})
	s.Bindings = p.WatchAttachedConnectorBindings(namespace, routeSite[*skupperv2alpha1.AttachedConnectorBinding](c))
	s.Links = p.WatchLinks(namespace, routeSite[*skupperv2alpha1.Link](c))
	for _, name := range []string{"skupper-router", "skupper-router-2", "skupper-network-status"} {
		s.ConfigMaps = append(s.ConfigMaps, p.WatchConfigMaps(func(o *metav1.ListOptions) {
			o.FieldSelector = "metadata.name=" + name
		}, namespace, routeSite[*corev1.ConfigMap](c)))
	}
	s.ConfigMaps = append(s.ConfigMaps, p.WatchConfigMaps(func(o *metav1.ListOptions) {
		o.LabelSelector = "internal.skupper.io/router-config"
		o.FieldSelector = "metadata.name!=skupper-router,metadata.name!=skupper-router-2,metadata.name!=skupper-network-status"
	}, namespace, routeSite[*corev1.ConfigMap](c)))
	s.Tokens = p.WatchAccessTokens(namespace, func(key string, token *skupperv2alpha1.AccessToken) error {
		if err := c.siteResourceChanged(key); err != nil {
			return err
		}
		return c.checkAccessToken(key, token)
	})
	for _, gvr := range []schema.GroupVersionResource{
		{Group: "apps", Version: "v1", Resource: "deployments"},
		{Version: "v1", Resource: "serviceaccounts"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
	} {
		names := []string{"skupper-router"}
		if gvr.Resource == "deployments" {
			names = append(names, "skupper-router-2")
		}
		for _, name := range names {
			s.Native[gvr] = append(s.Native[gvr], p.WatchDynamic(gvr, func(o *metav1.ListOptions) {
				o.FieldSelector = "metadata.name=" + name
			}, namespace, routeSite[*unstructured.Unstructured](c)))
		}
	}
	c.siteSizingWatcher = p.WatchConfigMaps(func(o *metav1.ListOptions) { o.LabelSelector = sizing.SiteSizingLabel }, config.Namespace, func(key string, cm *corev1.ConfigMap) error {
		if err := c.siteSizing.Update(key, cm); err != nil {
			return err
		}
		c.enqueueAllSites()
		return nil
	})
	// Clean up attachments in target Sites when their source namespace loses control.
	c.namespaces.watch(p, namespace, func() {
		c.eventProcessor.Enqueue(&c.pods, "")
		c.enqueueAllSites()
	})
	c.labellingWatcher = p.WatchConfigMaps(func(o *metav1.ListOptions) { o.LabelSelector = "skupper.io/label-template" }, namespace, func(key string, cm *corev1.ConfigMap) error {
		if err := c.labelling.Update(key, cm); err != nil {
			return err
		}
		c.enqueueAllSites()
		return nil
	})

	c.certificateWatcher = p.WatchCertificates(namespace, c.certificateChanged)
	secrets := p.WatchAllSecrets(namespace, c.secretChanged)
	s.Certificates, s.Secrets = c.certificateWatcher, secrets
	c.certMgr.BindCaches(c.certificateWatcher, secrets)

	// Unfiltered inventories preserve foreign same-name blockers.
	w := &securedaccess.ResourceCaches{Certificates: c.certificateWatcher}
	c.accessCaches = w
	w.Services = p.WatchServices(nil, namespace, c.accessServiceChanged)
	w.Ingresses = p.WatchIngresses(nil, namespace, c.accessIngressChanged)
	w.Routes = p.WatchRoutes(nil, namespace, c.accessRouteChanged)
	w.HTTPProxies = p.WatchContourHttpProxies(nil, namespace, c.accessDynamicResourceChanged)
	w.TLSRoutes = p.WatchTlsRoutes(nil, namespace, c.accessDynamicResourceChanged)
	w.Accesses = p.WatchSecuredAccesses(namespace, c.accessChanged)
	s.Services, s.Accesses = w.Services, w.Accesses
	// Queue the Gateway handler at startup to create a missing Gateway; its watch handles later changes.
	c.enqueueGateway()
	w.Gateways = p.WatchGateways(skupperGateway, config.Namespace, c.gatewayChanged)
	c.accessMgr.BindCaches(w)

	c.startGrantServer = grants.Initialise(p, config.Namespace, namespace, config.GrantConfig, c.generateLinkConfig, c.namespaces.observedIsControlled, secrets)
	p.WatchConfigMaps(skupperLogConfig(), config.Namespace, c.logConfigUpdate, 0)
}

func skupperGateway(options *metav1.ListOptions) {
	options.FieldSelector = "metadata.name=skupper"
}

func (c *Controller) enqueueGateway() {
	if c.accessMgr.IsValidAccessType(securedaccess.ACCESS_TYPE_GATEWAY) {
		c.eventProcessor.Enqueue(c.accessMgr.GatewayHandler(), c.Namespace()+"/skupper")
	}
}

func (c *Controller) gatewayChanged(_ string, _ *unstructured.Unstructured) error {
	c.enqueueGateway()
	return c.enqueueAccessNamespace("")
}

func (c *Controller) certificateChanged(key string, _ *skupperv2alpha1.Certificate) error {
	c.eventProcessor.Enqueue(c.certMgr, key)
	if err := c.siteResourceChanged(key); err != nil {
		return err
	}
	return c.accessResourceChanged(key)
}

func (c *Controller) secretChanged(key string, _ *corev1.Secret) error {
	if err := c.siteResourceChanged(key); err != nil {
		return err
	}
	namespace, _, err := cache.SplitMetaNamespaceKey(key)
	if err != nil || !c.IsControlled(namespace) {
		return err
	}
	c.eventProcessor.Enqueue(c.certMgr, key)
	certificates, err := c.certificateWatcher.ListNamespace(namespace)
	if err != nil {
		return err
	}
	for _, cert := range certificates {
		if !cert.Spec.Signing && cert.Namespace+"/"+cert.Spec.Ca == key {
			c.eventProcessor.Enqueue(c.certMgr, cert.Key())
		}
	}
	return nil
}

func (c *Controller) accessChanged(key string, current *skupperv2alpha1.SecuredAccess) error {
	namespace, _, err := cache.SplitMetaNamespaceKey(key)
	if err != nil || !c.IsControlled(namespace) {
		return err
	}
	c.eventProcessor.Enqueue(c.accessMgr, key)
	return errors.Join(c.enqueueAccessNamespace(namespace), c.siteResourceChanged(key))
}

func (c *Controller) accessServiceChanged(key string, _ *corev1.Service) error {
	if err := c.siteResourceChanged(key); err != nil {
		return err
	}
	return c.accessResourceChanged(key)
}

func routeSite[T any](c *Controller) func(string, T) error {
	return func(key string, object T) error {
		switch any(object).(type) {
		case *skupperv2alpha1.Site, *skupperv2alpha1.Connector, *skupperv2alpha1.AttachedConnectorBinding:
			c.eventProcessor.Enqueue(&c.pods, "")
		}
		return c.siteResourceChanged(key)
	}
}

func (c *Controller) siteResourceChanged(key string) error {
	namespace, _, err := cache.SplitMetaNamespaceKey(key)
	if err == nil {
		c.enqueueSite(namespace)
	}
	return err
}

func (c *Controller) enqueueSite(namespace string) {
	if namespace != "" && c.namespaces.observedIsControlled(namespace) {
		c.eventProcessor.Enqueue(c.siteScope, namespace)
	}
}

// Include namespaces with surviving outputs so deleted or retargeted attachments get cleaned up.
func (c *Controller) enqueueAllSites() {
	s := c.siteCaches
	namespaces := map[string]bool{}
	for _, o := range s.Sites.List() {
		namespaces[o.Namespace] = true
	}
	for _, o := range s.Listeners.List() {
		namespaces[o.Namespace] = true
	}
	if s.MultiKeyListeners != nil {
		for _, o := range s.MultiKeyListeners.List() {
			namespaces[o.Namespace] = true
		}
	}
	for _, o := range s.Connectors.List() {
		namespaces[o.Namespace] = true
	}
	for _, o := range s.Links.List() {
		namespaces[o.Namespace] = true
	}
	for _, o := range s.RouterAccesses.List() {
		namespaces[o.Namespace] = true
	}
	for _, o := range s.Bindings.List() {
		namespaces[o.Namespace] = true
	}
	for _, o := range s.Tokens.List() {
		namespaces[o.Namespace] = true
	}
	for _, o := range s.Attached.List() {
		namespaces[o.Spec.SiteNamespace] = true
	}
	for _, o := range s.ConfigMaps.List() {
		namespaces[o.Namespace] = true
	}
	for _, o := range s.Services.List() {
		namespaces[o.Namespace] = true
	}
	for _, inventory := range s.Native {
		for _, o := range inventory.List() {
			namespaces[o.GetNamespace()] = true
		}
	}
	for namespace := range namespaces {
		c.enqueueSite(namespace)
	}
}

func (c *Controller) accessIngressChanged(key string, _ *networkingv1.Ingress) error {
	return c.accessResourceChanged(key)
}

func (c *Controller) accessRouteChanged(key string, _ *routev1.Route) error {
	return c.accessResourceChanged(key)
}

func (c *Controller) accessDynamicResourceChanged(key string, _ *unstructured.Unstructured) error {
	return c.accessResourceChanged(key)
}

func (c *Controller) accessResourceChanged(key string) error {
	namespace, _, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return err
	}
	return c.enqueueAccessNamespace(namespace)
}

// enqueueAccessNamespace targets every Access and Certificate scope in a
// controlled namespace, or all namespaces for "", including scopes known only
// from surviving outputs of a deleted SecuredAccess.
func (c *Controller) enqueueAccessNamespace(namespace string) error {
	if namespace != "" && !c.IsControlled(namespace) {
		return nil
	}
	accesses, err := c.accessCaches.Accesses.ListNamespace(namespace)
	for _, sa := range accesses {
		if c.IsControlled(sa.Namespace) {
			c.eventProcessor.Enqueue(c.accessMgr, sa.Key())
			if target := securedaccess.CertificateTarget(sa); target != "" {
				c.eventProcessor.Enqueue(c.accessMgr.CertificateHandler(), sa.Namespace+"/"+target)
			}
		}
	}
	inventory, inventoryErr := c.accessInventory(namespace)
	for _, obj := range inventory {
		if c.IsControlled(obj.GetNamespace()) {
			for _, ref := range obj.GetOwnerReferences() {
				if ref.APIVersion == "skupper.io/v2alpha1" && ref.Kind == "SecuredAccess" {
					c.eventProcessor.Enqueue(c.accessMgr, obj.GetNamespace()+"/"+ref.Name)
					if _, ok := obj.(*skupperv2alpha1.Certificate); ok {
						// Old targets survive retargeting, issuer removal and deletion.
						c.eventProcessor.Enqueue(c.accessMgr.CertificateHandler(), obj.GetNamespace()+"/"+obj.GetName())
					}
				}
			}
		}
	}
	return errors.Join(err, inventoryErr)
}

func (c *Controller) accessInventory(namespace string) ([]metav1.Object, error) {
	w := c.accessCaches
	var result []metav1.Object
	var err error
	if w.Services != nil {
		list, e := w.Services.ListNamespace(namespace)
		err = errors.Join(err, e)
		for _, o := range list {
			result = append(result, o)
		}
	}
	if w.Ingresses != nil {
		list, e := w.Ingresses.ListNamespace(namespace)
		err = errors.Join(err, e)
		for _, o := range list {
			result = append(result, o)
		}
	}
	if w.Routes != nil {
		list, e := w.Routes.ListNamespace(namespace)
		err = errors.Join(err, e)
		for _, o := range list {
			result = append(result, o)
		}
	}
	if w.HTTPProxies != nil {
		list, e := w.HTTPProxies.ListNamespace(namespace)
		err = errors.Join(err, e)
		for _, o := range list {
			result = append(result, o)
		}
	}
	if w.TLSRoutes != nil {
		list, e := w.TLSRoutes.ListNamespace(namespace)
		err = errors.Join(err, e)
		for _, o := range list {
			result = append(result, o)
		}
	}
	certificates, e := w.Certificates.ListNamespace(namespace)
	for _, o := range certificates {
		result = append(result, o)
	}
	return result, errors.Join(err, e)
}
